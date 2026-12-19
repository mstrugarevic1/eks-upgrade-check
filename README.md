# eks-upgrade-check

Run it once before an EKS minor version upgrade. It shows what will break the upgrade, what to look at, and the upgrade steps in order with the exact `aws eks` commands. It only reads from the cluster and AWS and never changes anything.

This is a personal project. I defined what it checks, the upgrade logic and the report. The Go code was written with an AI coding assistant.

## Sample output

![Sample report](docs/screenshot.png)

Sample data from the golden test, not a scan of a real cluster.

<details>
<summary>Sample output as text</summary>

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
  ✓  EKS status            cluster and 1 node group ACTIVE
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
    → Set maxUnavailable to 1 or more. Adding replicas does not help while it is 0. With 1
      replica, the application is unavailable while its pod moves.
      Docs: https://kubernetes.io/docs/tasks/run-application/configure-pdb/

  ✗ Pod shop/api-6d8f9c7b5-x2kqp
    covered by 2 PodDisruptionBudgets (api, api-legacy); the eviction API refuses to evict it
    → Change the PDB selectors so each pod is covered by one PDB, or delete the PDB that is not
      needed.
      Docs: https://kubernetes.io/docs/tasks/run-application/configure-pdb/

WARNINGS (4)
  ! EKS 1.34
    in extended support since 2026-12-02 (extra cost), ends 2027-12-02
    → Upgrade to a version in standard support. If that version is more than one minor away,
      repeat the upgrade one minor version at a time.
      Docs: https://docs.aws.amazon.com/eks/latest/userguide/kubernetes-versions.html

  ! Deployment batch/report-worker
    pinned to node ip-10-0-2-17; replacement nodes get new names, so its pods stay Pending
    → Remove the hostname constraint (nodeName, nodeSelector or required node affinity) before
      the upgrade. If the pods need certain nodes, use a label that replacement nodes also get.
      Docs: https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/

  ! Self-managed add-on coredns v1.11.3-eksbuild.2
    version is not listed as compatible with Kubernetes 1.35
    → EKS does not update self-managed add-ons. Update the image (default for 1.35:
      v1.12.4-eksbuild.1).
      Docs: https://docs.aws.amazon.com/eks/latest/userguide/eks-add-ons.html

  ! NodePool default
    cpu in use 950 of limit 1000 (95%); drift replacement may stall
    → Karpenter starts replacement nodes before it removes the old ones, and both count toward
      the limit. Raise spec.limits.cpu before the upgrade.
      Docs: https://karpenter.sh/docs/concepts/nodepools/#speclimits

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

</details>

## Status

Tested with unit tests and on a local kind cluster. Not yet run against a real EKS cluster. Use at your own risk.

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

- **CLUSTER**: facts about the cluster. The first line is `AWS identity` with the ARN of the AWS credentials, or `AWS not available` with the reason no AWS call was made. A fact whose API call failed is left out.
- **CHECKS**: every check, in the same order, with one status:
  - `✓` OK, with what was seen.
  - `!` warnings: problems to look at before the upgrade.
  - `✗` blockers: problems that will break the upgrade or the node rotation.
  - `?` NOT CHECKED: the data could not be read. The reason follows on one line: AWS errors as the error code and the IAM action, Kubernetes errors as the status reason and the call, such as `Forbidden (list pods)`. When AWS is not available, the reason is `no AWS access (see CLUSTER)`.
  - `–` NOT USED: the feature is not used, such as Karpenter or Fargate.
- **BLOCKERS** and **WARNINGS**: one entry per resource, with the problem, the fix and a documentation link.
- **UPGRADE STEPS**: what to do, in order: blockers, control plane, managed add-ons, managed node groups, Karpenter, EKS Auto Mode, self-managed nodes, Fargate. Only the steps that apply are listed.
- **DOWNTIME WHILE NODES ROTATE**: Deployments and StatefulSets with one replica, except those already reported as blocked by a PodDisruptionBudget. When EKS Auto Mode manages all nodes, those are listed too.
- **RESULT**: `NOT READY` (blockers), `INCOMPLETE` (no blockers, but something was not checked), `READY WITH WARNINGS` or `READY`, with the counts and the exit code.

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
