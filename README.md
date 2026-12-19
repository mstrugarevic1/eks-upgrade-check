# eks-upgrade-check

A read-only CLI that checks whether an EKS cluster is ready for a Kubernetes minor version upgrade.

An upgrade can stall on things the EKS console does not show in one place: a PodDisruptionBudget that blocks a node drain, a pod pinned to a node that will be replaced, a subnet without enough free IPs, an add-on or Karpenter version that does not support the target. Run one scan before the upgrade and the report shows:

- **Blockers**: what will break the upgrade or the node rotation, with the fix
- **Warnings**: what to look at first
- **Upgrade steps**: what to do, in order, with the exact `aws eks` commands
- **Downtime**: single-replica workloads that go down while nodes rotate

It prints the commands but never runs them, and changes nothing in the cluster or AWS.

![Sample report](docs/screenshot.png)

Sample data, not a scan of a real cluster.

**Status:** personal project, tested with unit tests and on a local kind cluster, not yet run against a real EKS cluster. I defined what it checks, the upgrade logic and the report. The Go code was written with an AI coding assistant.

## Install

```bash
go install github.com/mstrugarevic1/eks-upgrade-check@latest
```

Or download a macOS binary (Apple silicon or Intel) from [Releases](https://github.com/mstrugarevic1/eks-upgrade-check/releases).

## Usage

```bash
# current context, target = current + 1
eks-upgrade-check scan

# explicit context and target
eks-upgrade-check scan --context prod --target-version 1.35

# JSON for CI
eks-upgrade-check scan -o json > report.json
```

The EKS cluster name and region are read from the kubeconfig cluster (an `aws eks update-kubeconfig` ARN or an eksctl name). For other kubeconfigs, pass `--cluster` and `--region`. `-v` logs every API call and its duration to stderr. `--timeout` (default `5m`) limits the whole scan.

Exit codes, the first that applies wins (2 > 3 > 1 > 0):

- `2`: at least one blocker
- `3`: a check could not run, the scan failed, or the input is invalid
- `1`: warnings only
- `0`: ready, and everything was checked

## Reading the report

Each check has one status:

- `✓` OK
- `!` warnings: look at them before the upgrade
- `✗` blockers: they will break the upgrade or the node rotation
- `?` not checked: the data could not be read; the reason is on the same line, such as `Forbidden (list pods)`
- `–` not used: the feature is not used, such as Karpenter or Fargate

The result is `NOT READY` (blockers), `INCOMPLETE` (no blockers, but something was not checked), `READY WITH WARNINGS` or `READY`.

The downtime list leaves out workloads already reported as blocked by a PodDisruptionBudget, except when EKS Auto Mode manages all nodes.

When the cluster is already on the latest EKS version and no `--target-version` is given, the report shows CLUSTER and `Already on the latest EKS version`, and exits with 0.

## Checks

| Check | BLOCK when | WARN when |
|---|---|---|
| Version and support | – | in extended support (extra cost); standard support ends within 90 days; extended support already ended (EKS upgrades the cluster automatically) |
| EKS status | cluster not ACTIVE | managed node group not ACTIVE |
| Upgrade Insights | an insight for the target version has status ERROR | status WARNING or UNKNOWN; EKS returned no insights for the target |
| Node health | – | node NotReady; node cordoned |
| Pinned workloads | – | Deployment or StatefulSet pinned to a hostname (`nodeName`, `nodeSelector` or a single required affinity term) |
| Drain blockers | PDB with expected pods and 0 disruptions allowed; pod covered by more than one PDB (one entry per set of PDBs) | pod with no owner; the PDB problems, when EKS Auto Mode manages all nodes |
| Workload health | – | Deployment with 0 replicas available; pod in CrashLoopBackOff; pod Pending > 5m; pod or namespace Terminating > 30m |
| Webhooks | – | fail-closed webhook whose service has 0 ready endpoints |
| Add-ons | – | managed add-on not ACTIVE; self-managed coredns, kube-proxy or aws-node version not compatible with the target, or image tag not parseable |
| Node AMIs | – | no AMI release published for the node group's AMI type and the target |
| Karpenter | Karpenter older than the minimum for the target; EC2NodeClass with an AL2 alias and target 1.33 or newer | no compatibility data for the target; version not parseable; EC2NodeClass with a pinned AMI; NodePool at ≥ 90% of a limit |
| Subnets | every cluster subnet has < 5 free IPs | one cluster subnet has < 5 free IPs; node group subnets have fewer free IPs than a rolling update needs |
| ENI quota | – | network interfaces in the region ≥ 80% of the quota |
| Fargate | – | Fargate profile not ACTIVE |

Version and support, EKS status, Upgrade Insights, Add-ons, Node AMIs, Subnets, ENI quota and Fargate need AWS access. Without it they are NOT CHECKED and the Kubernetes checks still run. Deprecated APIs, kubelet version skew and managed add-on compatibility come from Upgrade Insights.

## Permissions

The tool uses your kubeconfig identity and the default AWS credential chain.

Before any other AWS call, it calls `sts:GetCallerIdentity`, which needs no IAM permission, and shows the identity in CLUSTER. When the credentials are missing or invalid, or belong to a different account than the cluster's ARN, it shows one message in CLUSTER, makes no other AWS call, and reports every AWS check as not checked.

- IAM: [deploy/iam-policy.json](deploy/iam-policy.json) lists the read-only actions the tool calls. `ssm:GetParameter` is limited to the public parameters under `/aws/service/`.
- Kubernetes: [deploy/clusterrole.yaml](deploy/clusterrole.yaml) grants get and list on exactly the resources the tool reads, bound to the group `eks-upgrade-check`. It does not grant access to Secrets.

For CI, map the CI role to that group with an access entry:

```bash
kubectl apply -f deploy/clusterrole.yaml
aws eks create-access-entry --cluster-name <cluster> --principal-arn <role-arn> --kubernetes-groups eks-upgrade-check
```

## Limits

- EKS refreshes Upgrade Insights once a day. The tool does not start a refresh; `aws eks start-insights-refresh --cluster-name <name>` does.
- The subnet estimate per managed node group is `max(2 × AZs, maxUnavailable)` new nodes, each needing the node's pod capacity plus one IP, following the [managed node update behavior](https://docs.aws.amazon.com/eks/latest/userguide/managed-node-update-behavior.html). It assumes the VPC CNI without prefix delegation and overestimates with prefix delegation.
- The Karpenter compatibility matrix is maintained by hand in `internal/checks/karpenter.go` and covers Kubernetes versions up to 1.37.
- EKS Auto Mode: nodes are recognized by the label `eks.amazonaws.com/compute-type=auto`. Auto Mode NodePool limits are not checked.
- Not supported inside a pod. Run it where a kubeconfig context exists.

## Development

```bash
make test
make lint
go test ./internal/report -update   # rewrite the golden files after a report change
```
