# Checks

BLOCK means it will break the upgrade or the node rotation. WARN means look at it before the upgrade.

Checks marked (AWS) need AWS access. Without it they are reported as not checked and the rest still run.

## Cluster

Version and support (AWS)
- WARN: in extended support (extra cost)
- WARN: standard support ends within 90 days
- WARN: extended support already ended, EKS upgrades the cluster automatically

EKS status (AWS)
- BLOCK: cluster not ACTIVE
- WARN: managed node group not ACTIVE

Upgrade Insights (AWS)
- BLOCK: an insight for the target version has status ERROR
- WARN: status WARNING or UNKNOWN, or EKS returned no insights for the target

Deprecated APIs, kubelet version skew and managed add-on compatibility come from Upgrade Insights.

## Nodes

Node health
- WARN: node NotReady or cordoned

Node AMIs (AWS)
- WARN: no AMI release published for the node group's AMI type and the target

Karpenter
- BLOCK: Karpenter older than the minimum for the target
- BLOCK: EC2NodeClass with an AL2 alias and target 1.33 or newer
- WARN: no compatibility data for the target, or version not parseable
- WARN: EC2NodeClass with a pinned AMI
- WARN: NodePool at 90% of a limit or more

Fargate (AWS)
- WARN: Fargate profile not ACTIVE

## Workloads

Drain blockers
- BLOCK: PDB with expected pods and 0 disruptions allowed
- BLOCK: pod covered by more than one PDB (one entry per set of PDBs)
- WARN: pod with no owner
- When EKS Auto Mode manages all nodes, the PDB problems are WARN instead of BLOCK

Pinned workloads
- WARN: Deployment or StatefulSet pinned to a hostname (`nodeName`, `nodeSelector` or a single required affinity term)

Workload health
- WARN: Deployment with 0 replicas available
- WARN: pod in CrashLoopBackOff
- WARN: pod Pending for more than 5 minutes
- WARN: pod or namespace Terminating for more than 30 minutes

Webhooks
- WARN: fail-closed webhook whose service has 0 ready endpoints

## Add-ons

Add-ons (AWS)
- WARN: managed add-on not ACTIVE
- WARN: self-managed coredns, kube-proxy or aws-node version not compatible with the target, or image tag not parseable

## Capacity

Subnets (AWS)
- BLOCK: every cluster subnet has fewer than 5 free IPs
- WARN: one cluster subnet has fewer than 5 free IPs
- WARN: node group subnets have fewer free IPs than a rolling update needs

The estimate per managed node group is `max(2 × AZs, maxUnavailable)` new nodes, each needing the node's pod capacity plus one IP, following the [managed node update behavior](https://docs.aws.amazon.com/eks/latest/userguide/managed-node-update-behavior.html). It assumes the VPC CNI without prefix delegation and overestimates with prefix delegation.

ENI quota (AWS)
- WARN: network interfaces in the region at 80% of the quota or more
