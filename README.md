# eks-upgrade-check

A single binary that checks whether an Amazon EKS cluster is ready for a Kubernetes minor version upgrade. It looks at the whole upgrade, not only the control plane: worker nodes, add-ons and the workloads that have to move when nodes are replaced.

It only reads (Get/List) and never changes the cluster or the AWS account. Run it with `--provider=eks` to enable the checks that use the AWS API.

This is a pet project, written to learn Go and to have one tool to run before an upgrade instead of a list of manual checks.

## Disclaimer

**This is a pet project. Use at your own risk.**

It has not been tested against a real EKS cluster yet. It is verified only with unit tests that use fake Kubernetes clients and mocked AWS APIs. Results may be incomplete or wrong, so do not base upgrade decisions on this report alone. Provided as is, without warranty of any kind.

## Example

![Terminal output mockup](docs/screenshot.png)

*Terminal output rendered from sample data. Not a scan of a real cluster.*

## Install

Download a binary from [Releases](https://github.com/mstrugarevic1/eks-upgrade-check/releases), or build from source (Go 1.27+):

```bash
make build    # ./bin/eks-upgrade-check
```

## Usage

```bash
eks-upgrade-check scan                          # current context, target = current+1
eks-upgrade-check scan --provider=eks           # add EKS checks
eks-upgrade-check scan --context=prod --target-version=1.32
eks-upgrade-check scan --all-contexts           # or --contexts=prod,staging
eks-upgrade-check scan --output=json            # or html
eks-upgrade-check scan --help                   # all flags
```

With `--provider=eks`, the cluster name and region are read from the kubeconfig. If that fails, pass `--eks-cluster` and `--region`.

## Checks

| Area | What is checked |
|------|-----------------|
| Control plane | Current version support (EKS standard/extended support dates), target is the next minor version, EKS Upgrade Insights |
| APIs | Deprecated and removed APIs still in use, fail-closed validating and mutating webhooks with no ready endpoints |
| Worker nodes | Kubelet version skew, NotReady and cordoned nodes, workloads pinned to a hostname or node group, recommended AMI release per managed node group, Karpenter version, EC2NodeClass AMI selection and NodePool limits, Fargate profiles |
| Add-ons | Managed add-on compatibility with the target version, self-managed coredns, kube-proxy and aws-node |
| Workloads and drain | PDBs that block node drains, pods covered by several PDBs, pods without a controller, single-replica workloads, unavailable deployments, crashlooping and pending pods, namespaces and pods stuck in Terminating |
| Capacity | Free IPs in cluster and node subnets, ENI quota |

EKS-only checks (Upgrade Insights, add-ons, AMIs, subnets, Karpenter, Fargate) run with `--provider=eks`.

The terminal report ends with an "Upgrade plan" section: the version each managed add-on should run on the target version and the recommended AMI release for each managed node group. These recommendations do not affect the score or exit code.

Deprecated APIs and the Karpenter matrix are in [catalog/deprecations.yaml](catalog/deprecations.yaml), maintained by hand. EKS support dates and available versions come from `eks:DescribeClusterVersions`. Without `--provider=eks`, the latest release is read from `https://dl.k8s.io/release/stable.txt`; if that request fails, the scan continues without it.

## Exit codes

`0` pass · `1` warnings · `2` blockers · `3` scan error

## Permissions

The tool uses your kubeconfig identity and AWS credentials as they are. For CI, use a dedicated read-only identity: [deploy/clusterrole.yaml](deploy/clusterrole.yaml) creates a ServiceAccount, ClusterRole and ClusterRoleBinding.

| API group | Resources | Verbs |
|-----------|-----------|-------|
| core | nodes, pods, namespaces | get, list |
| apps | deployments, daemonsets, statefulsets | get, list |
| policy | poddisruptionbudgets | get, list |
| admissionregistration.k8s.io | validatingwebhookconfigurations, mutatingwebhookconfigurations | get, list |
| discovery.k8s.io | endpointslices | get, list |
| karpenter.k8s.aws | ec2nodeclasses | get, list |
| karpenter.sh | nodepools | get, list |
| catalog API groups | resources from `catalog/deprecations.yaml` | list |
| non-resource | /version, /metrics, /api, /apis | get |

EKS checks need the IAM actions `eks:Describe*`, `eks:List*`, `ec2:DescribeSubnets`, `ec2:DescribeNetworkInterfaces`, `servicequotas:GetServiceQuota` and `ssm:GetParameter` on `arn:aws:ssm:*::parameter/aws/service/*` (public AMI parameters).

A container image can be built with `docker build -t eks-upgrade-check .`

## Development

```bash
make test
make lint
```
