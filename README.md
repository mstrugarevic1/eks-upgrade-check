# eks-upgrade-check

[![Tests](https://github.com/mstrugarevic1/eks-upgrade-check/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/mstrugarevic1/eks-upgrade-check/actions/workflows/ci.yml) ![powered by Python](docs/powered-by-python.svg) ![AI assisted](docs/ai-assisted.svg)

A CLI that finds what can stall a Kubernetes minor version upgrade of an EKS cluster, such as a PodDisruptionBudget that blocks a node drain, and suggests a fix for each problem. It is read-only and changes nothing in the cluster or AWS. It works only with Amazon EKS.

![Sample report](docs/screenshot.png)

The screenshot shows sample data. This is a personal project.

## Install

```bash
pipx install git+https://github.com/mstrugarevic1/eks-upgrade-check  # Python 3.11 or newer
```

## Usage

```bash
eks-upgrade-check scan                                       # current context, next minor version
eks-upgrade-check scan --context prod --target-version 1.36
```

Pass `--cluster` and `--region` when they cannot be read from the kubeconfig. `-o json` prints JSON for CI, `-v` logs every API call to stderr.

Exit codes: `0` ready, `1` warnings only, `2` at least one blocker, `3` a check could not run, the scan failed or the input is invalid.

## Checks

It checks the cluster, nodes, workloads, add-ons and capacity; [docs/checks.md](docs/checks.md) lists every check and what it reports.

## Tested on

| Tool | EKS | Target | Nodes | Result |
|---|---|---|---|---|
| 1.6.0 | 1.36 | 1.37 | 2 managed AL2023 nodes | [no problems found](docs/scan-clean.png) |
| 1.6.0 | 1.35 | 1.36 | 2 managed AL2023 nodes | [test problems reported](docs/scan-problems.png) |

Tested on 2026-12-28 in `eu-west-1`. On the 1.35 cluster, `kubectl drain` confirmed both PodDisruptionBudget blockers. Not tested on a real cluster: Karpenter, Fargate, self-managed nodes and EKS Hybrid Nodes.

## Permissions

It uses your kubeconfig identity and the default AWS credential chain. The minimum access is in the [IAM policy](deploy/iam-policy.json) and the [ClusterRole](deploy/clusterrole.yaml), see [setup for CI](docs/checks.md#permissions).

## Limits

- Manifests in Git and Helm charts are not scanned; use [Pluto](https://github.com/FairwindsOps/pluto) for that.
- Deprecated CRD versions are not detected.
- The Karpenter compatibility matrix is maintained by hand, up to Kubernetes 1.37.

## Development

```bash
pip install -e ".[dev]"
pytest && ruff check .
```

## License

[MIT](LICENSE)
