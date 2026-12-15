# eks-upgrade-check

Read-only CLI that checks whether a Kubernetes cluster is ready for a minor version upgrade. With `--provider=eks` it adds EKS-specific checks through the AWS API. It only reads (Get/List) and never changes the cluster or the AWS account.

## Disclaimer

**Not tested against a real EKS cluster yet.** Version 1.0.0 is verified only with unit tests that use fake Kubernetes clients and mocked AWS APIs. Results may be incomplete or wrong, so do not base upgrade decisions on this report alone. This is a learning project, provided as is, without warranty. Use at your own risk.

## Example

![Terminal output mockup](docs/screenshot.png)

*Mockup of the terminal output. Not a scan of a real cluster.*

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

Kubernetes: version support, target version, deprecated APIs, node kubelet skew and health, PDB drain blockers, workload health, fail-closed webhooks.

EKS (`--provider=eks`): Upgrade Insights, add-on compatibility, subnet IPs and ENI quota, Karpenter version, Fargate profiles.

Version dates, deprecated APIs and the Karpenter matrix are in [catalog/deprecations.yaml](catalog/deprecations.yaml), maintained by hand.

## Exit codes

`0` pass · `1` warnings · `2` blockers · `3` scan error

## Permissions

The tool uses your kubeconfig identity and AWS credentials as they are. For CI, a dedicated read-only identity is recommended: get/list on the scanned resources plus `get` on `/metrics`. For EKS checks it needs the IAM actions `eks:Describe*`, `eks:List*`, `ec2:DescribeSubnets`, `ec2:DescribeNetworkInterfaces` and `servicequotas:GetServiceQuota`.

## Development

```bash
make test
make lint
```
