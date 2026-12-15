# eks-upgrade-check

eks-upgrade-check is a single binary that checks whether an Amazon EKS cluster is ready for a Kubernetes minor version upgrade. It covers the whole upgrade, not only the control plane: worker nodes, add-ons, and the workloads that move when nodes are replaced. It only reads from the cluster and the AWS account and never changes anything.

This is a pet project. I wrote it to learn Go and to replace a list of manual pre-upgrade checks with one command.

## Disclaimer

The tool has not been tested against a real EKS cluster. It is covered only by unit tests that use mocked Kubernetes and AWS clients. Do not use it on production clusters, and do not base upgrade decisions on its report alone.

The software is provided as is, without warranty of any kind. You use it at your own risk. I am not responsible for any problem, outage or data loss caused by or related to its use.

## Example

![Example report](docs/screenshot.png)

*Rendered by the tool's terminal renderer from sample data. Not a scan of a real cluster.*

## What it checks

Control plane:

- Support status of the current version, including EKS standard and extended support dates
- Target version is exactly one minor version ahead
- EKS Upgrade Insights
- Deprecated and removed APIs that are still in use
- Fail-closed validating and mutating webhooks with no ready endpoints

Worker nodes:

- Kubelet version skew, NotReady and cordoned nodes
- Workloads pinned to a hostname or to a node group
- Recommended AMI release for each managed node group
- Karpenter version, EC2NodeClass AMI selection and NodePool limits
- Fargate profiles

Add-ons:

- Managed add-on versions compatible with the target version
- Self-managed coredns, kube-proxy and aws-node

Workloads and node drains:

- PodDisruptionBudgets that allow no disruptions
- Pods covered by more than one PodDisruptionBudget
- Pods without a controller, which are lost when a node is drained
- Unavailable deployments, crashlooping and long-pending pods
- Namespaces and pods stuck in Terminating

Network capacity:

- Free IP addresses in cluster and node group subnets
- Elastic network interface quota

Checks that call the AWS API run only with `--provider=eks`: Upgrade Insights, support dates, add-ons, AMIs, subnets, Karpenter and Fargate.

The report ends with an upgrade plan: the add-on versions and AMI releases to use on the target version, and workloads that will have downtime or need changes when nodes move. The plan does not affect the score or the exit code.

## Install

Download a binary from [Releases](https://github.com/mstrugarevic1/eks-upgrade-check/releases), or build from source with Go 1.27 or later:

```bash
make build    # ./bin/eks-upgrade-check
```

## Usage

```bash
eks-upgrade-check scan --provider=eks                       # current context, target = current + 1
eks-upgrade-check scan --provider=eks --context=prod --target-version=1.35
eks-upgrade-check scan --provider=eks --contexts=prod,staging
eks-upgrade-check scan --provider=eks --output=json         # or html
eks-upgrade-check scan --help                               # all flags
```

The EKS cluster name and region are read from the kubeconfig. If that fails, pass `--eks-cluster` and `--region`.

Exit codes:

- `0`: all checks passed
- `1`: warnings, no blockers
- `2`: at least one blocker
- `3`: the scan failed

## Permissions

The tool uses your current kubeconfig identity and AWS credentials. For CI, use a dedicated read-only identity. [deploy/clusterrole.yaml](deploy/clusterrole.yaml) creates a ServiceAccount, ClusterRole and ClusterRoleBinding with get and list access to the resources the checks read. It does not grant access to Secrets.

The EKS checks need these IAM actions:

- `eks:Describe*`, `eks:List*`
- `ec2:DescribeSubnets`, `ec2:DescribeNetworkInterfaces`
- `servicequotas:GetServiceQuota`
- `ssm:GetParameter` on `arn:aws:ssm:*::parameter/aws/service/*` (public AMI parameters)

## Data sources

EKS support dates and available versions come from the EKS API. Deprecated APIs and the Karpenter compatibility matrix are maintained by hand in [catalog/deprecations.yaml](catalog/deprecations.yaml).

## Development

```bash
make test
make lint
docker build -t eks-upgrade-check .
```
