# eks-upgrade-check

[![test](https://github.com/mstrugarevic1/eks-upgrade-check/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/mstrugarevic1/eks-upgrade-check/actions/workflows/ci.yml)
![powered by Python](docs/powered-by-python.svg)
![AI assisted](docs/ai-assisted.svg)

A read-only CLI that checks whether an EKS cluster is ready for a Kubernetes minor version upgrade.

It looks for things that stall an upgrade, such as a PodDisruptionBudget that blocks a node drain, a subnet without enough free IPs, or a Karpenter version that does not support the target. The report lists the problems with fixes, the upgrade steps with the `aws eks` commands, and the single-replica workloads that go down while nodes rotate.

It prints the commands but never runs them, and changes nothing in the cluster or AWS.

It works only with Amazon EKS and stops with an error on other clusters (see [Limits](#limits)).

![Sample report](docs/screenshot.png)

The screenshot shows sample data. This is a personal project.

## Tested on

- Unit tests with fake Kubernetes and AWS data.
- Up to version 1.4.1: local kind clusters with Kubernetes 1.35 and 1.36, Kubernetes checks only, with the permissions from `deploy/clusterrole.yaml`. A node drain confirmed the PodDisruptionBudget and toleration findings, and a pod with a mounted `gitRepo` volume did not start. Since 1.5.0 the tool refuses clusters that are not Amazon EKS.
- An earlier version: an EKS 1.35 test cluster in `eu-west-1` with two managed AL2023 nodes, scanned for 1.36. Test workloads with a blocking PodDisruptionBudget, overlapping PodDisruptionBudgets, a pinned Deployment, a crashing Deployment, a pod without a controller and a webhook without endpoints were all reported.

Karpenter, Fargate, self-managed nodes and EKS Hybrid Nodes were not tested on a real EKS cluster, version 1.5.0 was not run on one, and the printed upgrade commands were not run.

## Install

```bash
pipx install git+https://github.com/mstrugarevic1/eks-upgrade-check
```

It needs Python 3.11 or newer.

## Usage

```bash
# current context, next minor version
eks-upgrade-check scan

# explicit context and target
eks-upgrade-check scan --context prod --target-version 1.35

# JSON for CI
eks-upgrade-check scan -o json > report.json
```

The cluster name and region come from the kubeconfig. If they cannot be read from it, pass `--cluster` and `--region`. The tool stops when the context and the EKS cluster are not the same cluster. `--timeout` (default `5m`) limits the whole scan, and `-v` logs every API call and the full errors to stderr.

Exit codes:

- `0` ready, everything was checked
- `1` warnings only
- `2` at least one blocker
- `3` no blockers, but a check could not run; also a failed scan or invalid input, with one `error:` line on stderr and no report

## Checks

It checks version support, cluster and node group status, EKS Upgrade Insights, changes in the target version (containerd 1.x, `gitRepo` volumes, ingress-nginx), node health, node AMIs, Karpenter, Fargate, add-ons, PodDisruptionBudgets, pinned and unhealthy workloads, webhooks, free subnet IPs and the ENI quota.

[docs/checks.md](docs/checks.md) lists what each check reports as a blocker or a warning.

Icons in the report:

- `[✗]` at least one blocker
- `[!]` a warning, or `Not checked` with the reason when the data could not be read
- `[✓]` passed
- `[–]` the feature is not used

## Permissions

The tool uses your kubeconfig identity and the default AWS credential chain. Without valid AWS credentials for the cluster's account, the AWS checks are reported as not checked and the Kubernetes checks still run.

The AWS actions it needs are in [deploy/iam-policy.json](deploy/iam-policy.json). The Kubernetes role is in [deploy/clusterrole.yaml](deploy/clusterrole.yaml), with get and list only and no access to Secrets. For CI, map the CI role to the group in that file:

```bash
kubectl apply -f deploy/clusterrole.yaml
aws eks create-access-entry --cluster-name <cluster> --principal-arn <role-arn> --kubernetes-groups eks-upgrade-check
```

## Limits

- EKS refreshes Upgrade Insights once a day. To refresh them before a scan, run `aws eks start-insights-refresh --cluster-name <name>`.
- Deprecated APIs come from Upgrade Insights, which sees API calls made to the cluster. The tool does not scan manifests in Git or Helm charts (use [Pluto](https://github.com/FairwindsOps/pluto) for that) and does not detect deprecated CRD versions.
- The Karpenter compatibility matrix is maintained by hand and covers Kubernetes versions up to 1.37.
- EKS Auto Mode NodePool limits are not checked.
- EKS Anywhere and EKS Distro clusters can report a version in the same format as Amazon EKS, and are then not refused.
- It does not run inside a pod; it needs a kubeconfig context.
- It runs on macOS and Linux, not on Windows.

## Development

```bash
pip install -e ".[dev]"
pytest
ruff check .
```

## License

[MIT](LICENSE)
