// Package cluster reads everything the checks need from the Kubernetes and AWS APIs
// into one Snapshot. All calls are read-only: Get, List and Describe.
package cluster

import (
	"time"

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
)

// Source names a group of API calls. When one of its calls fails, the error is
// recorded in Snapshot.Errors and the checks that need the source are not run.
type Source string

const (
	// Kubernetes
	SourceNodes        Source = "nodes"
	SourcePods         Source = "pods"
	SourceDeployments  Source = "deployments"
	SourceStatefulSets Source = "statefulsets"
	SourcePDBs         Source = "pdbs"
	SourceNamespaces   Source = "namespaces"
	SourceWebhooks     Source = "webhooks"
	SourceKarpenter    Source = "karpenter"

	// AWS
	SourceAWSIdentity Source = "aws-identity" // sts:GetCallerIdentity; checked before any other AWS call
	SourceEKSCluster  Source = "eks-cluster"
	SourceEKSVersions Source = "eks-versions"
	SourceInsights    Source = "insights"
	SourceAddons      Source = "addons"
	SourceNodeGroups  Source = "nodegroups"
	SourceAMIs        Source = "amis"
	SourceFargate     Source = "fargate"
	SourceSubnets     Source = "subnets"
	SourceENIQuota    Source = "eni-quota"
)

// AWSSources are the sources that need AWS access.
var AWSSources = []Source{
	SourceEKSCluster, SourceEKSVersions, SourceInsights, SourceAddons, SourceNodeGroups,
	SourceAMIs, SourceFargate, SourceSubnets, SourceENIQuota,
}

// Snapshot is the state of one cluster at ScannedAt.
type Snapshot struct {
	Context, ClusterName, Region string
	ScannedAt                    time.Time
	Current, Target, Latest      string // "1.34"; Target is "" when already on Latest; Latest is "" when unknown

	// AWS
	AWSIdentity       *AWSIdentity         // caller identity; nil when AWS is unavailable
	AWSError          *AWSUnavailableError // why no AWS call was made; nil when AWS is available
	Cluster           *ekstypes.Cluster
	Versions          map[string]ekstypes.ClusterVersionInformation
	Insights          []Insight
	Addons            []Addon
	SelfManagedAddons []SelfManagedAddon
	NodeGroups        []NodeGroup
	FargateProfiles   []ekstypes.FargateProfile
	Subnets           map[string]Subnet
	ENIs              int
	ENIQuota          float64

	// Kubernetes
	Nodes        []corev1.Node
	Pods         []corev1.Pod
	Deployments  []appsv1.Deployment
	StatefulSets []appsv1.StatefulSet
	PDBs         []policyv1.PodDisruptionBudget
	Namespaces   []corev1.Namespace
	Webhooks     []Webhook
	Karpenter    *Karpenter // nil when no Karpenter deployment exists

	Errors map[Source]error
}

// Failed returns the error of the first source in srcs that failed to collect.
func (s *Snapshot) Failed(srcs ...Source) error {
	for _, src := range srcs {
		if err := s.Errors[src]; err != nil {
			return err
		}
	}
	return nil
}

// AWSIdentity is the identity of the AWS credentials.
type AWSIdentity struct {
	Account, ARN string
}

// Insight is an EKS upgrade insight for the target version.
// Recommendation, Resources and Deprecations are set only for non-passing insights.
type Insight struct {
	ID, Name, Status, Reason string // Status: PASSING, WARNING, ERROR or UNKNOWN
	Recommendation           string
	LastRefresh              time.Time
	Resources                []string // non-passing Kubernetes resource URIs
	Deprecations             []Deprecation
}

// Deprecation is a deprecated API reported by a deprecated-API insight.
type Deprecation struct {
	Usage, ReplacedWith string
	Clients             []Client
}

// Client is a user agent that called a deprecated API.
type Client struct {
	UserAgent string
	Requests  int32 // in the last 30 days
}

// Addon is an EKS managed add-on.
type Addon struct {
	Name, Version, Status string
	Configured            bool   // configurationValues are set
	Default, Latest       string // default and newest compatible version for the target
}

// SelfManagedAddon is a core add-on installed without EKS managed add-ons.
type SelfManagedAddon struct {
	Name       string // EKS add-on name: coredns, kube-proxy, vpc-cni
	Workload   string // "Deployment kube-system/coredns"
	Tag        string // image tag
	Compatible []string
	Default    string // default version for the target
}

// NodeGroup is an EKS managed node group.
type NodeGroup struct {
	Name, AMIType, ReleaseVersion string
	Status                        string   // ACTIVE, UPDATING, DEGRADED, ...
	HealthIssues                  []string // "code: message"
	Subnets                       []string
	DesiredSize                   int32
	MaxUnavailable                int32  // 0 when not set
	MaxUnavailablePercentage      int32  // 0 when not set
	TargetRelease                 string // recommended AMI release for the target; "" when unknown
	TargetReleaseMissing          bool   // SSM has no release for this AMI type and the target
}

// Subnet is an EC2 subnet.
type Subnet struct {
	AZ   string
	Free int32
}

// Webhook is one fail-closed validating or mutating webhook.
type Webhook struct {
	Kind           string // ValidatingWebhookConfiguration or MutatingWebhookConfiguration
	Config, Name   string
	Service        string // "namespace/name"; "" for webhooks with a URL
	ReadyEndpoints int
}

// Karpenter is the installed Karpenter controller and its resources.
type Karpenter struct {
	Namespace, Name, Tag string // controller Deployment and its image tag
	NodePools            []NodePool
	NodeClasses          []EC2NodeClass
}

// NodePool is a Karpenter NodePool with its limits and current usage.
type NodePool struct {
	Name   string
	Limits map[string]string
	Used   map[string]string
}

// EC2NodeClass is a Karpenter EC2NodeClass. AMITerms holds one entry per
// amiSelectorTerm: the alias, the AMI ID, or "selector" for other terms.
type EC2NodeClass struct {
	Name     string
	AMITerms []string
}
