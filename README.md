# eks-upgrade-check

eks-upgrade-check runs once, right before an EKS minor version upgrade, and replaces what is otherwise spread over the EKS console (Upgrade Insights), `aws eks describe-*` and `kubectl get`. It shows what the cluster is (versions, support status, node groups, Karpenter, Fargate, self-managed nodes, add-ons), what will break the upgrade or the node rotation, what it checked and what it could not check, and the upgrade steps in order with exact versions and `aws eks` commands. It is read-only: it prints commands and never runs them, and never calls an API that changes state.

This is a personal project. I defined what it checks, the upgrade logic and the report, to replace my manual pre-upgrade checklist with one command. The Go code was written with an AI coding assistant.

## Sample output

Sample data from the report's golden test, not a scan of a real cluster:

```
eks-upgrade-check · prod · eu-west-1 · context prod · 2026-12-15 14:32 UTC

CLUSTER
  AWS identity    arn:aws:sts::123456789012:assumed-role/admin/miro
  Version         1.34 → 1.35 (latest on EKS: 1.36)
  Support         extended since 2026-12-02, ends 2027-12-02 (extra cost)
  Upgrade policy  EXTENDED
  Node groups     ng-default  6 nodes  AL2023_x86_64_STANDARD 1.34.2-20261101  3 AZs
  Karpenter       v1.9.0 · NodePool default · EC2NodeClass default (al2023@latest)
  Other nodes     2 self-managed · 0 on Fargate
  Add-ons         vpc-cni v1.19.2-eksbuild.1 · kube-proxy v1.34.1-eksbuild.2
                  coredns v1.11.3-eksbuild.2 (self-managed)
  Insights        last refreshed 2026-12-15 03:10 UTC

CHECKS
  !  Version and support   1 warning
  ✓  Upgrade Insights      5 of 5 passing for 1.35
  ✓  Node health           8 nodes, all Ready and schedulable
  !  Pinned workloads      1 warning
  ✗  Drain blockers        2 blockers
  ✓  Workload health       no unavailable, crashlooping, pending or stuck workloads
  ✓  Webhooks              3 fail-closed, all with ready endpoints
  !  Add-ons               1 warning
  ✓  Node AMIs             AMI published for 1.35 for every node group
  !  Karpenter             1 warning
  ✓  Subnets               ng-default needs ~180 free IPs, has 212
  ?  ENI quota             not checked: AccessDeniedException (servicequotas:GetServiceQuota)
  –  Fargate               not used

BLOCKERS (2)
  ✗ PodDisruptionBudget cache/redis
    maxUnavailable=0 with 1 healthy of 1 expected pods allows 0 disruptions
    → Relax the PDB or add replicas before the upgrade.

  ✗ Pod shop/api-6d8f9c7b5-x2kqp
    covered by 2 PodDisruptionBudgets (api, api-legacy); the eviction API refuses to evict it
    → Change the PDB selectors so each pod is covered by one PDB.

WARNINGS (4)
  ! EKS 1.34
    in extended support since 2026-12-02 (extra cost), ends 2027-12-02
    → Upgrade to a version in standard support.

  ! Deployment batch/report-worker
    pinned to node ip-10-0-2-17; replacement nodes get new names, so its pods stay Pending
    → Remove the hostname constraint (nodeName, nodeSelector or required node affinity) before the upgrade.

  ! Self-managed add-on coredns v1.11.3-eksbuild.2
    version is not listed as compatible with Kubernetes 1.35
    → EKS does not update self-managed add-ons. Update the image (default for 1.35: v1.12.4-eksbuild.1).

  ! NodePool default
    cpu in use 950 of limit 1000 (95%); drift replacement may stall
    → Raise spec.limits before the upgrade so replacement nodes can launch.

UPGRADE STEPS
  1. Fix the 2 blockers.
  2. Upgrade the control plane to 1.35:
       aws eks update-cluster-version --region eu-west-1 --name prod --kubernetes-version 1.35
  3. Update the managed add-ons:
       vpc-cni     v1.19.2-eksbuild.1 → v1.20.1-eksbuild.1
         aws eks update-addon --region eu-west-1 --cluster-name prod --addon-name vpc-cni --addon-version v1.20.1-eksbuild.1
       kube-proxy  v1.34.1-eksbuild.2 → v1.35.0-eksbuild.1
         aws eks update-addon --region eu-west-1 --cluster-name prod --addon-name kube-proxy --addon-version v1.35.0-eksbuild.1
     Self-managed coredns: set the image tag to v1.12.4-eksbuild.1 yourself.
  4. Update the managed node groups:
       ng-default  1.34.2-20261101 → 1.35.0-20261205
         aws eks update-nodegroup-version --region eu-west-1 --cluster-name prod --nodegroup-name ng-default --kubernetes-version 1.35 --release-version 1.35.0-20261205
     Pinned to ng-default (fine for this in-place update; change them before moving to a new node group): batch/report-worker, shop/api
  5. Karpenter nodes are replaced by drift after step 2 (EC2NodeClass default uses al2023@latest).
  6. Replace the 2 self-managed nodes yourself (new AMI in their launch template).

DOWNTIME WHILE NODES ROTATE
  Deployment shop/admin-ui   1 replica

RESULT  NOT READY · 2 blockers · 4 warnings · 1 not checked    exit code 2
```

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
