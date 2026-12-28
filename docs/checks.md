# Checks

BLOCK means it will break the upgrade or the node rotation. WARN means look at it before the upgrade.

Icons in the report:
- `[✗]` at least one blocker
- `[!]` a warning, or `Not checked` with the reason when the data could not be read
- `[✓]` passed
- `[–]` the feature is not used

Checks marked (AWS) need AWS access. Without it they are reported as not checked and the rest still run. Checks that could not run for the same reason are listed together.

## Before the checks

The scan stops with an error when:
- the server version is not an Amazon EKS version, such as `v1.32.5-eks-5d4a308`
- the API server in the kubeconfig and the endpoint of the EKS cluster are different EKS hostnames
- the kubeconfig points to a tunnel or a proxy, and the ACTIVE EKS cluster has another Kubernetes minor version
- the EKS cluster does not exist in the account and region
- `--cluster` or `--region` names another cluster than the kubeconfig, and `eks:DescribeCluster` fails

A failed scan or invalid input prints one `error:` line on stderr and no report. `--timeout` (default `5m`) limits the whole scan. `-v` also logs the full errors.

Docs: [cluster endpoint](https://docs.aws.amazon.com/eks/latest/userguide/cluster-endpoint.html)

## Cluster

Version and support (AWS)
- WARN: in extended support (extra cost)
- WARN: standard support ends within 90 days
- WARN: extended support already ended, EKS upgrades the cluster automatically

Docs: [Kubernetes versions on EKS](https://docs.aws.amazon.com/eks/latest/userguide/kubernetes-versions.html)

EKS status (AWS)
- BLOCK: cluster not ACTIVE
- WARN: managed node group not ACTIVE

Docs: [update a cluster](https://docs.aws.amazon.com/eks/latest/userguide/update-cluster.html), [node group errors](https://docs.aws.amazon.com/eks/latest/userguide/troubleshooting.html#troubleshoot-managed-node-groups)

Upgrade Insights (AWS)
- BLOCK: an insight for the target version has status ERROR
- WARN: status WARNING or UNKNOWN, or EKS returned no insights for the target

Deprecated APIs, kubelet version skew and managed add-on compatibility come from Upgrade Insights. Resources that are not passing are listed with the reason from AWS. For the status UNKNOWN the recommendation from AWS is left out, because the problem is not confirmed.

Docs: [cluster insights](https://docs.aws.amazon.com/eks/latest/userguide/cluster-insights.html)

Changes in the target version
- BLOCK: workload with a `gitRepo` volume, target 1.33 or newer
- WARN: nodes that run containerd 1.x, target 1.36 or newer
- WARN: workload that runs the ingress-nginx controller, target 1.35 or newer

The check is named after the target, such as `Changes in 1.36`, and runs only the rules for that target.

- `gitRepo` is a blocker because the [volume plugin](https://kubernetes.io/docs/concepts/storage/volumes/) is disabled by default since Kubernetes 1.33, so these pods do not start. From 1.36 it cannot be turned on again.
- containerd 1.x is a warning. AWS and Kubernetes name 1.35 as the last version that supports it, but the [changelog](https://github.com/kubernetes/kubernetes/blob/master/CHANGELOG/CHANGELOG-1.37.md) moves the removal of the kubelet code for containerd 1.7 to 1.38. Nodes are grouped by node group, NodePool, hybrid nodes or self-managed nodes. EKS Auto Mode and Fargate nodes are left out, because AWS manages their containerd version.
- ingress-nginx is a warning because existing installations keep working. It is found by the image name, so a renamed image is missed.

Docs: [Kubernetes versions on EKS](https://docs.aws.amazon.com/eks/latest/userguide/kubernetes-versions-standard.html), [Kubernetes 1.35 release](https://kubernetes.io/blog/2025/12/17/kubernetes-v1-35-release/), [ingress-nginx retirement](https://kubernetes.io/blog/2025/11/11/ingress-nginx-retirement/)

## Nodes

Node health
- WARN: node NotReady or cordoned

Docs: [debug a cluster](https://kubernetes.io/docs/tasks/debug/debug-cluster/), [drain a node](https://kubernetes.io/docs/tasks/administer-cluster/safely-drain-node/)

Node AMIs (AWS)
- BLOCK: node group with an AL2 AMI type and target 1.33 or newer
- WARN: no AMI release published for another AMI type and the target

Docs: [AL2 AMI deprecation](https://docs.aws.amazon.com/eks/latest/userguide/eks-ami-deprecation-faqs.html)

Karpenter
- BLOCK: Karpenter older than the minimum for the target
- BLOCK: EC2NodeClass with an AL2 alias and target 1.33 or newer
- WARN: no compatibility data for the target, or version not parseable
- WARN: EC2NodeClass with a pinned AMI
- WARN: NodePool at 90% of a limit or more

Docs: [compatibility matrix](https://karpenter.sh/docs/upgrading/compatibility/), [amiSelectorTerms](https://karpenter.sh/docs/concepts/nodeclasses/#specamiselectorterms), [NodePool limits](https://karpenter.sh/docs/concepts/nodepools/#speclimits), [AL2 AMI deprecation](https://docs.aws.amazon.com/eks/latest/userguide/eks-ami-deprecation-faqs.html)

Fargate (AWS)
- WARN: Fargate profile not ACTIVE

Docs: [Fargate profiles](https://docs.aws.amazon.com/eks/latest/userguide/fargate-profile.html)

## Workloads

Drain blockers
- BLOCK: PDB with expected pods and 0 disruptions allowed
- BLOCK: pod covered by more than one PDB (one entry per set of PDBs)
- WARN: pod with no owner
- WARN: Deployment or StatefulSet with a toleration that has `operator: Exists`, no `key`, and no effect or `NoSchedule`
- When EKS Auto Mode manages all nodes, the PDB problems are WARN instead of BLOCK

A PDB with `unhealthyPodEvictionPolicy: AlwaysAllow` and no healthy pods is not a blocker, because pods that are not healthy can then be evicted.

A workload that tolerates all taints can be scheduled back onto the node that is being drained, a known cause of `PodEvictionFailure` in managed node group updates. This part is skipped when the Deployments or StatefulSets cannot be read.

An overlap is shown on the workload when all its pods belong to one workload, otherwise on the first pod.

Docs: [PodDisruptionBudgets](https://kubernetes.io/docs/tasks/run-application/configure-pdb/), [unhealthy pod eviction policy](https://kubernetes.io/docs/tasks/run-application/configure-pdb/#unhealthy-pod-eviction-policy), [managed node update behavior](https://docs.aws.amazon.com/eks/latest/userguide/managed-node-update-behavior.html), [workload controllers](https://kubernetes.io/docs/concepts/workloads/controllers/)

Pinned workloads
- WARN: Deployment or StatefulSet pinned to a hostname (`nodeName`, `nodeSelector` or a single required affinity term)

Docs: [assign pods to nodes](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/)

Workload health
- WARN: Deployment with 0 replicas available
- WARN: pod in CrashLoopBackOff
- WARN: pod Pending for more than 5 minutes
- WARN: pod or namespace Terminating for more than 30 minutes

Pods are grouped by workload, with one finding per problem. A pod of a ReplicaSet belongs to the Deployment whose selector matches it; other pods belong to their direct owner. Pods without a controller are listed one by one. A Deployment with 0 available replicas and its crashlooping or pending pods are one finding.

Docs: [debug pods](https://kubernetes.io/docs/tasks/debug/debug-application/debug-pods/), [finalizers](https://kubernetes.io/docs/concepts/overview/working-with-objects/finalizers/)

Webhooks
- WARN: fail-closed webhook whose service has 0 ready endpoints

Docs: [webhook good practices](https://kubernetes.io/docs/concepts/cluster-administration/admission-webhooks-good-practices/)

## Add-ons

Add-ons (AWS)
- WARN: managed add-on not ACTIVE
- WARN: self-managed coredns, kube-proxy or aws-node version not compatible with the target, or image tag not parseable

Docs: [EKS add-ons](https://docs.aws.amazon.com/eks/latest/userguide/eks-add-ons.html), [update an add-on](https://docs.aws.amazon.com/eks/latest/userguide/updating-an-add-on.html)

## Capacity

Subnets (AWS)
- BLOCK: every cluster subnet has fewer than 5 free IPs
- WARN: one cluster subnet has fewer than 5 free IPs
- WARN: node group subnets have fewer free IPs than a rolling update needs

The estimate per managed node group is `max(2 × AZs, maxUnavailable)` new nodes, each needing the node's pod capacity plus one IP, following the [managed node update behavior](https://docs.aws.amazon.com/eks/latest/userguide/managed-node-update-behavior.html). It assumes the VPC CNI without prefix delegation and overestimates with prefix delegation.

Docs: [subnet requirements](https://docs.aws.amazon.com/eks/latest/userguide/network-reqs.html#network-requirements-subnets)

ENI quota (AWS)
- WARN: network interfaces in the region at 80% of the quota or more

Docs: [request a quota increase](https://docs.aws.amazon.com/servicequotas/latest/userguide/request-quota-increase.html)

## Permissions

The Kubernetes role in [clusterrole.yaml](../deploy/clusterrole.yaml) has get and list only, and no access to Secrets. The AWS actions are in [iam-policy.json](../deploy/iam-policy.json). For CI, map the CI role to the group in the role file:

```bash
kubectl apply -f deploy/clusterrole.yaml
aws eks create-access-entry --cluster-name <cluster> --principal-arn <role-arn> --kubernetes-groups eks-upgrade-check
```

## Other limits

- EKS refreshes Upgrade Insights once a day. To refresh them before a scan, run `aws eks start-insights-refresh --cluster-name <name>`.
- Upgrade Insights finds deprecated APIs from the API calls made to the cluster.
- EKS Auto Mode NodePool limits are not checked.
- EKS Anywhere and EKS Distro clusters can report a version in the same format as Amazon EKS, and are then not refused.
- It does not run inside a pod; it needs a kubeconfig context.
- It runs on macOS and Linux, not on Windows.
