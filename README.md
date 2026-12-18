# eks-upgrade-check

Run it once before an EKS minor version upgrade. It shows what will break the upgrade, what to look at, and the upgrade steps in order with the exact `aws eks` commands. It only reads from the cluster and AWS and never changes anything.

This is a personal project. I defined what it checks, the upgrade logic and the report. The Go code was written with an AI coding assistant.

![Sample report](docs/screenshot.png)

*Sample data, not a scan of a real cluster.*

## Status

Tested with unit tests and on a local kind cluster. Not yet run against a real EKS cluster. Use at your own risk.

## Install

```bash
go install github.com/mstrugarevic1/eks-upgrade-check@latest
```

Or download a binary from [Releases](https://github.com/mstrugarevic1/eks-upgrade-check/releases).

## Usage

```bash
eks-upgrade-check scan                                       # current context, next version
eks-upgrade-check scan --context prod --target-version 1.35
eks-upgrade-check scan -o json > report.json                 # for CI
```

Exit codes: `0` ready, `1` warnings, `2` blockers, `3` something could not be checked.

## Permissions

- AWS: [deploy/iam-policy.json](deploy/iam-policy.json)
- Kubernetes: [deploy/clusterrole.yaml](deploy/clusterrole.yaml)

For CI:

```bash
kubectl apply -f deploy/clusterrole.yaml
aws eks create-access-entry --cluster-name <cluster> --principal-arn <role-arn> --kubernetes-groups eks-upgrade-check
```
