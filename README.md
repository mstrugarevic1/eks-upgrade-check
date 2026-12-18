# eks-upgrade-check

eks-upgrade-check runs once, right before an EKS minor version upgrade, and replaces what is otherwise spread over the EKS console (Upgrade Insights), `aws eks describe-*` and `kubectl get`. It shows what the cluster is (versions, support status, node groups, Karpenter, Fargate, self-managed nodes, add-ons), what will break the upgrade or the node rotation, what it checked and what it could not check, and the upgrade steps in order with exact versions and `aws eks` commands. It is read-only: it prints commands and never runs them, and never calls an API that changes state.

This is a personal project. I defined what it checks, the upgrade logic and the report, to replace my manual pre-upgrade checklist with one command. The Go code was written with an AI coding assistant.

## Sample output

![Sample report](docs/screenshot.png)

*Sample data, not a scan of a real cluster.*

## Status

The tool is tested with unit tests (collectors against fake Kubernetes clients and stubbed AWS APIs, checks and plan against fixed snapshots, golden files for the report) and a smoke test on a local kind cluster, where every AWS-based check is reported as not checked. It has not been run against a real EKS cluster yet. Use it at your own risk.

## Install

- Download a binary from [Releases](https://github.com/mstrugarevic1/eks-upgrade-check/releases).
- `go install github.com/mstrugarevic1/eks-upgrade-check@latest`
- From a clone: `make build` (writes `./bin/eks-upgrade-check`).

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

Exit codes, the first that applies wins:

- `2`: at least one blocker
- `3`: a check could not run, the scan failed, or the input is invalid
- `1`: warnings only
- `0`: ready, and everything was checked

## Reading the report

- **CLUSTER**: facts about the cluster. A fact whose API call failed is left out.
- **CHECKS**: every check, in the same order, with one status:
  - `✓` OK, with what was seen.
  - `!` warnings: problems to look at before the upgrade.
  - `✗` blockers: problems that will break the upgrade or the node rotation.
  - `?` NOT CHECKED: the data could not be read; the reason follows, AWS errors shortened to the error code and the IAM action.
  - `–` NOT USED: the feature is not used, such as Karpenter or Fargate.
- **BLOCKERS** and **WARNINGS**: one entry per resource, with the problem and the fix.
- **UPGRADE STEPS**: what to do, in order: blockers, control plane, managed add-ons, managed node groups, Karpenter, self-managed nodes, Fargate. Only the steps that apply are listed.
- **DOWNTIME WHILE NODES ROTATE**: Deployments and StatefulSets with one replica, except those already reported as blocked by a PodDisruptionBudget.
- **RESULT**: `NOT READY` (blockers), `INCOMPLETE` (no blockers, but something was not checked), `READY WITH WARNINGS` or `READY`, with the counts and the exit code.

When the cluster is already on the latest EKS version and no `--target-version` is given, the report shows CLUSTER and `Already on the latest EKS version`, and exits with 0.

## Checks

| Check | BLOCK when | WARN when |
|---|---|---|
| Version and support | – | in extended support (extra cost); standard support ends within 90 days; extended support already ended (EKS upgrades the cluster automatically) |
| Upgrade Insights | an insight for the target version has status ERROR | status WARNING or UNKNOWN; EKS returned no insights for the target |
| Node health | – | node NotReady; node cordoned |
| Pinned workloads | – | Deployment or StatefulSet pinned to a hostname (`nodeName`, `nodeSelector` or a single required affinity term) |
| Drain blockers | PDB with expected pods and 0 disruptions allowed; pod covered by more than one PDB | pod with no owner |
| Workload health | – | Deployment with 0 replicas available; pod in CrashLoopBackOff; pod Pending > 5m; pod or namespace Terminating > 30m |
| Webhooks | – | fail-closed webhook whose service has 0 ready endpoints |
| Add-ons | – | managed add-on not ACTIVE; self-managed coredns, kube-proxy or aws-node version not compatible with the target, or image tag not parseable |
| Node AMIs | – | no AMI release published for the node group's AMI type and the target |
| Karpenter | Karpenter older than the minimum for the target | no compatibility data for the target; version not parseable; EC2NodeClass with a pinned AMI; NodePool at ≥ 90% of a limit |
| Subnets | every cluster subnet has < 5 free IPs | one cluster subnet has < 5 free IPs; node group subnets have fewer free IPs than a rolling update needs |
| ENI quota | – | network interfaces in the region ≥ 80% of the quota |
| Fargate | – | Fargate profile not ACTIVE |

Version and support, Upgrade Insights, Add-ons, Node AMIs, Subnets, ENI quota and Fargate need AWS access. Without it they are NOT CHECKED and the Kubernetes checks still run. Deprecated APIs, kubelet version skew and managed add-on compatibility come from Upgrade Insights.

## Permissions

The tool uses your kubeconfig identity and the default AWS credential chain.

Before any other AWS call, it calls `sts:GetCallerIdentity`, which needs no IAM permission, and shows the identity in CLUSTER. When the credentials are missing or invalid, or belong to a different account than the cluster's ARN, it shows one message in CLUSTER, makes no other AWS call, and reports every AWS-based check as not checked. The Kubernetes checks still run.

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
- Not supported inside a pod. Run it where a kubeconfig context exists.

## Development

```bash
make test
make lint
go test ./internal/report -update   # rewrite the golden files after a report change
```
