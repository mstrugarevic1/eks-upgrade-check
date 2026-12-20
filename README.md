# eks-upgrade-check

[![test](https://github.com/mstrugarevic1/eks-upgrade-check/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/mstrugarevic1/eks-upgrade-check/actions/workflows/ci.yml)
![powered by Go](docs/powered-by-go.svg)
![AI assisted](docs/ai-assisted.svg)

A read-only CLI that checks whether an EKS cluster is ready for a Kubernetes minor version upgrade.

It looks for things that stall an upgrade, such as a PodDisruptionBudget that blocks a node drain, a subnet without enough free IPs, or a Karpenter version that does not support the target. The report lists the problems with fixes, the upgrade steps with the `aws eks` commands, and the single-replica workloads that go down while nodes rotate.

It prints the commands but never runs them, and changes nothing in the cluster or AWS.

![Sample report](docs/screenshot.png)

The screenshot shows sample data. This is a personal project, tested with unit tests, on a local kind cluster and on one EKS 1.34 test cluster.

## Install

```bash
go install github.com/mstrugarevic1/eks-upgrade-check@latest
```

Or download a macOS binary from [Releases](https://github.com/mstrugarevic1/eks-upgrade-check/releases).

## Usage

```bash
# current context, next minor version
eks-upgrade-check scan

# explicit context and target
eks-upgrade-check scan --context prod --target-version 1.35

# JSON for CI
eks-upgrade-check scan -o json > report.json
```

The cluster name and region come from the kubeconfig. If they cannot be read from it, pass `--cluster` and `--region`. `--timeout` (default `5m`) limits the whole scan, and `-v` logs every API call to stderr.

Exit codes:

- `0` ready, everything was checked
- `1` warnings only
- `2` at least one blocker
- `3` no blockers, but a check could not run; also a failed scan or invalid input

## Checks

It checks version support, cluster and node group status, EKS Upgrade Insights, node health, node AMIs, Karpenter, Fargate, add-ons, PodDisruptionBudgets, pinned and unhealthy workloads, webhooks, free subnet IPs and the ENI quota.

[docs/checks.md](docs/checks.md) lists what each check reports as a blocker or a warning.

In the report, `?` means the data could not be read and the reason is on the same line. `–` means the feature is not used.

## Permissions

The tool uses your kubeconfig identity and the default AWS credential chain. Without valid AWS credentials for the cluster's account, the AWS checks are reported as not checked and the Kubernetes checks still run.

The AWS actions it needs are in [deploy/iam-policy.json](deploy/iam-policy.json). The Kubernetes role is in [deploy/clusterrole.yaml](deploy/clusterrole.yaml), with get and list only and no access to Secrets. For CI, map the CI role to the group in that file:

```bash
kubectl apply -f deploy/clusterrole.yaml
aws eks create-access-entry --cluster-name <cluster> --principal-arn <role-arn> --kubernetes-groups eks-upgrade-check
```

## Limits

- EKS refreshes Upgrade Insights once a day. To refresh them before a scan, run `aws eks start-insights-refresh --cluster-name <name>`.
- The Karpenter compatibility matrix is maintained by hand and covers Kubernetes versions up to 1.37.
- EKS Auto Mode NodePool limits are not checked.
- It does not run inside a pod; it needs a kubeconfig context.

## Development

```bash
make test
make lint
```
