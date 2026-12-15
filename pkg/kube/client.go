// Package kube wraps the Kubernetes clients used by eks-upgrade-check.
// Checks only call Get and List operations.
package kube

import (
	"context"
	"fmt"
	"sort"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/clientcmd"
)

// Client holds read-only access to one cluster.
type Client struct {
	Clientset kubernetes.Interface
	Metadata  metadata.Interface
	Dynamic   dynamic.Interface
	// RawGet fetches a non-resource path such as /metrics.
	RawGet func(ctx context.Context, path string) ([]byte, error)

	Context string // kubeconfig context name
	Cluster string // kubeconfig cluster name (an ARN for aws-cli generated kubeconfigs)
}

// New builds a client for a kubeconfig context. An empty name uses the current context.
func New(contextName string) (*Client, error) {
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
		return nil, fmt.Errorf("no current context in kubeconfig; pass --context")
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
	md, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	rest := cs.Discovery().RESTClient()
	return &Client{
		Clientset: cs,
		Metadata:  md,
		Dynamic:   dyn,
		RawGet: func(ctx context.Context, path string) ([]byte, error) {
			return rest.Get().AbsPath(path).DoRaw(ctx)
		},
		Context: name,
		Cluster: kctx.Cluster,
	}, nil
}

// Contexts returns all context names from the kubeconfig, sorted.
func Contexts() ([]string, error) {
	raw, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	names := make([]string, 0, len(raw.Contexts))
	for n := range raw.Contexts {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}
