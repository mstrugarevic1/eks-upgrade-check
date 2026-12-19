package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// Kube holds read-only access to one cluster.
type Kube struct {
	Clientset kubernetes.Interface
	Dynamic   dynamic.Interface
	Context   string // kubeconfig context name
	Cluster   string // kubeconfig cluster name (an ARN for aws-cli generated kubeconfigs)
}

var errNoContext = errors.New(`no kubeconfig context; run "aws eks update-kubeconfig" or pass --context`)

// NewKube builds a client for a kubeconfig context. An empty name uses the current context.
// Running inside a pod without a kubeconfig is not supported.
func NewKube(contextName string) (*Kube, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: contextName})
	raw, err := cc.RawConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	name := contextName
	if name == "" {
		name = raw.CurrentContext
	}
	if name == "" {
		return nil, errNoContext
	}
	kctx, ok := raw.Contexts[name]
	if !ok {
		return nil, fmt.Errorf("context %q not found in kubeconfig", name)
	}
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("build client config: %w", err)
	}
	cfg.UserAgent = "eks-upgrade-check"
	cfg.Timeout = 30 * time.Second
	cfg.QPS, cfg.Burst = 20, 40

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Kube{Clientset: cs, Dynamic: dyn, Context: name, Cluster: kctx.Cluster}, nil
}

// serverVersion returns the API server version as "major.minor".
func (k *Kube) serverVersion(ctx context.Context) (string, error) {
	sv, err := discovery.ToServerVersionInterfaceWithContext(k.Clientset.Discovery()).ServerVersionWithContext(ctx)
	if err != nil {
		return "", err
	}
	v, err := version.ParseGeneric(sv.GitVersion)
	if err != nil {
		return "", fmt.Errorf("parse server version %q: %w", sv.GitVersion, err)
	}
	return minorKey(v), nil
}

func minorKey(v *version.Version) string { return fmt.Sprintf("%d.%d", v.Major(), v.Minor()) }

func (c *collector) kubernetes() {
	cs, ctx, s := c.kube.Clientset, c.ctx, c.s
	all := metav1.ListOptions{}
	c.call(SourceNodes, "list nodes", func() (int, error) {
		l, err := cs.CoreV1().Nodes().List(ctx, all)
		if err == nil {
			s.Nodes = l.Items
		}
		return len(s.Nodes), err
	})
	c.call(SourcePods, "list pods", func() (int, error) {
		l, err := cs.CoreV1().Pods("").List(ctx, all)
		if err == nil {
			s.Pods = l.Items
		}
		return len(s.Pods), err
	})
	c.call(SourceDeployments, "list deployments", func() (int, error) {
		l, err := cs.AppsV1().Deployments("").List(ctx, all)
		if err == nil {
			s.Deployments = l.Items
		}
		return len(s.Deployments), err
	})
	c.call(SourceStatefulSets, "list statefulsets", func() (int, error) {
		l, err := cs.AppsV1().StatefulSets("").List(ctx, all)
		if err == nil {
			s.StatefulSets = l.Items
		}
		return len(s.StatefulSets), err
	})
	c.call(SourcePDBs, "list poddisruptionbudgets", func() (int, error) {
		l, err := cs.PolicyV1().PodDisruptionBudgets("").List(ctx, all)
		if err == nil {
			s.PDBs = l.Items
		}
		return len(s.PDBs), err
	})
	c.call(SourceNamespaces, "list namespaces", func() (int, error) {
		l, err := cs.CoreV1().Namespaces().List(ctx, all)
		if err == nil {
			s.Namespaces = l.Items
		}
		return len(s.Namespaces), err
	})
	c.webhooks()
	c.karpenter()
}

// webhooks collects fail-closed webhooks and, for service webhooks, the ready endpoints.
func (c *collector) webhooks() {
	admission := c.kube.Clientset.AdmissionregistrationV1()
	type hook struct {
		kind, config, name string
		policy             *admissionv1.FailurePolicyType
		cc                 admissionv1.WebhookClientConfig
	}
	var hooks []hook
	ok := c.call(SourceWebhooks, "list validatingwebhookconfigurations", func() (int, error) {
		l, err := admission.ValidatingWebhookConfigurations().List(c.ctx, metav1.ListOptions{})
		if err != nil {
			return 0, err
		}
		for _, cfg := range l.Items {
			for _, w := range cfg.Webhooks {
				hooks = append(hooks, hook{"ValidatingWebhookConfiguration", cfg.Name, w.Name, w.FailurePolicy, w.ClientConfig})
			}
		}
		return len(l.Items), nil
	}) && c.call(SourceWebhooks, "list mutatingwebhookconfigurations", func() (int, error) {
		l, err := admission.MutatingWebhookConfigurations().List(c.ctx, metav1.ListOptions{})
		if err != nil {
			return 0, err
		}
		for _, cfg := range l.Items {
			for _, w := range cfg.Webhooks {
				hooks = append(hooks, hook{"MutatingWebhookConfiguration", cfg.Name, w.Name, w.FailurePolicy, w.ClientConfig})
			}
		}
		return len(l.Items), nil
	})
	if !ok {
		return
	}

	ready := map[string]int{} // "namespace/name" -> ready endpoints
	for _, h := range hooks {
		if h.policy != nil && *h.policy != admissionv1.Fail { // nil defaults to Fail
			continue
		}
		w := Webhook{Kind: h.kind, Config: h.config, Name: h.name}
		if svc := h.cc.Service; svc != nil {
			w.Service = svc.Namespace + "/" + svc.Name
			if _, seen := ready[w.Service]; !seen {
				n, err := c.readyEndpoints(svc.Namespace, svc.Name)
				if err != nil {
					return
				}
				ready[w.Service] = n
			}
			w.ReadyEndpoints = ready[w.Service]
		}
		c.s.Webhooks = append(c.s.Webhooks, w)
	}
}

func (c *collector) readyEndpoints(namespace, service string) (int, error) {
	n := 0
	var callErr error
	c.call(SourceWebhooks, "list endpointslices "+namespace+"/"+service, func() (int, error) {
		l, err := c.kube.Clientset.DiscoveryV1().EndpointSlices(namespace).List(c.ctx, metav1.ListOptions{
			LabelSelector: discoveryv1.LabelServiceName + "=" + service,
		})
		if err != nil {
			callErr = err
			return 0, err
		}
		for _, s := range l.Items {
			for _, e := range s.Endpoints {
				if e.Conditions.Ready == nil || *e.Conditions.Ready {
					n++
				}
			}
		}
		return len(l.Items), nil
	})
	return n, callErr
}

var (
	nodePoolGVR     = schema.GroupVersionResource{Group: "karpenter.sh", Version: "v1", Resource: "nodepools"}
	ec2NodeClassGVR = schema.GroupVersionResource{Group: "karpenter.k8s.aws", Version: "v1", Resource: "ec2nodeclasses"}
)

// karpenter finds the Karpenter controller among the listed Deployments and lists
// its NodePools and EC2NodeClasses. Missing CRDs mean an empty list.
func (c *collector) karpenter() {
	if c.s.Errors[SourceDeployments] != nil {
		return
	}
	var k *Karpenter
	for _, d := range c.s.Deployments {
		if d.Labels["app.kubernetes.io/name"] != "karpenter" || len(d.Spec.Template.Spec.Containers) == 0 {
			continue
		}
		k = &Karpenter{Namespace: d.Namespace, Name: d.Name, Tag: ImageTag(d.Spec.Template.Spec.Containers[0].Image)}
		break
	}
	if k == nil {
		return
	}
	c.s.Karpenter = k

	c.call(SourceKarpenter, "list nodepools", func() (int, error) {
		l, err := c.kube.Dynamic.Resource(nodePoolGVR).List(c.ctx, metav1.ListOptions{})
		if apierrors.IsNotFound(err) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		for _, item := range l.Items {
			k.NodePools = append(k.NodePools, NodePool{
				Name:   item.GetName(),
				Limits: stringMap(item.Object, "spec", "limits"),
				Used:   stringMap(item.Object, "status", "resources"),
			})
		}
		return len(l.Items), nil
	})
	c.call(SourceKarpenter, "list ec2nodeclasses", func() (int, error) {
		l, err := c.kube.Dynamic.Resource(ec2NodeClassGVR).List(c.ctx, metav1.ListOptions{})
		if apierrors.IsNotFound(err) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		for _, item := range l.Items {
			nc := EC2NodeClass{Name: item.GetName()}
			terms, _, _ := unstructured.NestedSlice(item.Object, "spec", "amiSelectorTerms")
			for _, t := range terms {
				m, _ := t.(map[string]any)
				alias, _ := m["alias"].(string)
				id, _ := m["id"].(string)
				switch {
				case alias != "":
					nc.AMITerms = append(nc.AMITerms, alias)
				case id != "":
					nc.AMITerms = append(nc.AMITerms, id)
				default:
					nc.AMITerms = append(nc.AMITerms, "selector")
				}
			}
			k.NodeClasses = append(k.NodeClasses, nc)
		}
		return len(l.Items), nil
	})
}

// stringMap reads a map of quantities, such as spec.limits, as strings.
func stringMap(obj map[string]any, fields ...string) map[string]string {
	m, _, _ := unstructured.NestedMap(obj, fields...)
	out := map[string]string{}
	for k, v := range m {
		out[k] = fmt.Sprint(v)
	}
	return out
}

// ImageTag returns the tag of an image reference, ignoring any digest.
func ImageTag(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[i+1:]
	}
	return ""
}
