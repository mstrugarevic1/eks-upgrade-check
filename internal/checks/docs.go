package checks

// Documentation linked from the findings.
const (
	k8sDocs = "https://kubernetes.io/docs/"
	eksDocs = "https://docs.aws.amazon.com/eks/latest/userguide/"

	docsPDB            = k8sDocs + "tasks/run-application/configure-pdb/"
	docsControllers    = k8sDocs + "concepts/workloads/controllers/"
	docsWebhooks       = k8sDocs + "concepts/cluster-administration/admission-webhooks-good-practices/"
	docsDebugPods      = k8sDocs + "tasks/debug/debug-application/debug-pods/"
	docsFinalizers     = k8sDocs + "concepts/overview/working-with-objects/finalizers/"
	docsAssignPods     = k8sDocs + "concepts/scheduling-eviction/assign-pod-node/"
	docsDebugCluster   = k8sDocs + "tasks/debug/debug-cluster/"
	docsDrain          = k8sDocs + "tasks/administer-cluster/safely-drain-node/"
	docsVersions       = eksDocs + "kubernetes-versions.html"
	docsUpdateCluster  = eksDocs + "update-cluster.html"
	docsInsights       = eksDocs + "cluster-insights.html"
	docsNodeGroups     = eksDocs + "troubleshooting.html#troubleshoot-managed-node-groups"
	docsNodeUpdate     = eksDocs + "managed-node-update-behavior.html"
	docsUpdateAddon    = eksDocs + "updating-an-add-on.html"
	docsAddons         = eksDocs + "eks-add-ons.html"
	docsAL2            = eksDocs + "eks-ami-deprecation-faqs.html"
	docsSubnets        = eksDocs + "network-reqs.html#network-requirements-subnets"
	docsFargate        = eksDocs + "fargate-profile.html"
	docsQuota          = "https://docs.aws.amazon.com/servicequotas/latest/userguide/request-quota-increase.html"
	docsKarpenter      = "https://karpenter.sh/docs/upgrading/compatibility/"
	docsKarpenterAMI   = "https://karpenter.sh/docs/concepts/nodeclasses/#specamiselectorterms"
	docsKarpenterLimit = "https://karpenter.sh/docs/concepts/nodepools/#speclimits"
)
