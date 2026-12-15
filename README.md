# eks-upgrade-check

Read-only CLI that checks whether a Kubernetes cluster is ready for a minor version upgrade. With `--provider=eks` it adds EKS-specific checks through the AWS API.

It only performs Get and List requests. It does not change anything in the cluster or the AWS account.

## Disclaimer

**This tool has not been tested against a real EKS cluster or a real AWS account yet.**

- Version 1.0.0 is verified only with unit tests that use fake Kubernetes clients and mocked AWS APIs.
- Results on a real cluster may be incomplete or wrong. Do not base upgrade decisions on this report alone; cross-check with the official [EKS upgrade documentation](https://docs.aws.amazon.com/eks/latest/userguide/update-cluster.html) and EKS Upgrade Insights in the AWS console.
- Version support dates, the deprecated API list and the Karpenter compatibility matrix in `catalog/deprecations.yaml` are maintained by hand and may be outdated.
- This is a learning and lab project, not production-tested software. It is provided as is, without warranty of any kind. Use at your own risk.

The tool is designed to be read-only, but run it first with a least-privilege identity (see [Required permissions](#required-permissions)) on a non-production cluster.

## Example

![Terminal output mockup](docs/screenshot.png)

*Mockup of the terminal output. Not a scan of a real cluster.*

## Install

Download a binary from the [releases page](https://github.com/mstrugarevic1/eks-upgrade-check/releases), or build from source (Go 1.27+):

```bash
make build        # ./bin/eks-upgrade-check
```

## Usage

```bash
eks-upgrade-check scan                                    # current kubeconfig context, target = current+1
eks-upgrade-check scan --context=prod-cluster
eks-upgrade-check scan --contexts=prod,staging,dev
eks-upgrade-check scan --all-contexts
eks-upgrade-check scan --provider=eks                     # enable EKS checks
eks-upgrade-check scan --target-version=1.31
eks-upgrade-check scan --output=json > report.json
eks-upgrade-check scan --output=html > report.html
eks-upgrade-check scan --timeout=10m --check-timeout=60s --workers=4
eks-upgrade-check scan --no-color
eks-upgrade-check version
```

With `--provider=eks` the cluster name and region are read from the kubeconfig cluster entry (aws-cli ARN or eksctl name). Otherwise pass `--eks-cluster` and `--region`. AWS credentials come from the default credential chain.

## Checks

| Check | What it does | Weight |
|-------|--------------|--------|
| version | Support status of the current version (upstream EOL, or EKS standard/extended support) | 15 |
| target | Target must be exactly current+1 minor | 5 |
| apis | Deprecated/removed APIs: `apiserver_requested_deprecated_apis` metric and `last-applied-configuration` annotations | 20 |
| nodes | Kubelet skew against the target, NotReady and cordoned nodes | 15 |
| pdb | PDBs that currently allow 0 disruptions (block drains) | 10 |
| workloads | Deployments with 0 available replicas, CrashLoopBackOff pods, pods Pending > 5m | 10 |
| webhooks | Fail-closed validating webhooks whose service has no ready endpoints | 5 |
| insights | EKS Upgrade Insights for the target version (EKS) | 10 |
| addons | Managed add-on versions compatible with the target (EKS) | 10 |
| subnets | Free IPs in cluster and node group subnets, ENI quota usage (EKS) | 5 |
| karpenter | Karpenter version against the minimum for the target (EKS) | 5 |
| fargate | Fargate profile status, pods that need a restart (EKS) | 5 |

The score is the weighted share of checks: PASS counts fully, WARN half, BLOCK and ERROR zero. SKIP checks are excluded.

Version support dates, the deprecated API list and the Karpenter compatibility matrix are in [catalog/deprecations.yaml](catalog/deprecations.yaml) and are embedded at build time. Update the file when new versions are released.

## Exit codes

| Code | Meaning |
|------|---------|
| 0 | All checks PASS or SKIP |
| 1 | At least one WARN, no BLOCK |
| 2 | At least one BLOCK |
| 3 | Scan error: invalid flags, cluster unreachable, or a check failed to run |

## Required permissions

Kubernetes (read-only ClusterRole):

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: eks-upgrade-check
rules:
  - apiGroups: [""]
    resources: [nodes, pods, events]
    verbs: [get, list]
  - apiGroups: [apps]
    resources: [deployments]
    verbs: [get, list]
  - apiGroups: [policy]
    resources: [poddisruptionbudgets, podsecuritypolicies]
    verbs: [get, list]
  - apiGroups: [admissionregistration.k8s.io]
    resources: [validatingwebhookconfigurations]
    verbs: [get, list]
  - apiGroups: [discovery.k8s.io]
    resources: [endpointslices]
    verbs: [get, list]
  - apiGroups: [batch, autoscaling, events.k8s.io, node.k8s.io, flowcontrol.apiserver.k8s.io, storage.k8s.io]
    resources: [cronjobs, horizontalpodautoscalers, events, runtimeclasses, flowschemas, prioritylevelconfigurations, csistoragecapacities]
    verbs: [get, list]
  - nonResourceURLs: [/metrics]
    verbs: [get]
```

AWS IAM actions for `--provider=eks`:

```
eks:DescribeCluster, eks:ListInsights, eks:DescribeInsight,
eks:ListAddons, eks:DescribeAddon, eks:DescribeAddonVersions,
eks:ListNodegroups, eks:DescribeNodegroup,
eks:ListFargateProfiles, eks:DescribeFargateProfile,
ec2:DescribeSubnets, ec2:DescribeNetworkInterfaces,
servicequotas:GetServiceQuota
```

## Limitations

- The deprecated API metric resets when the apiserver restarts and only covers the apiserver instance that answers the request.
- The annotation scan only sees objects created with `kubectl apply`. Helm release manifests are not inspected.
- The node subnet threshold (32 free IPs) is fixed.

## Scheduled scan in GitHub Actions

```yaml
name: EKS Upgrade Readiness
on:
  schedule:
    - cron: '0 8 * * 1'
  workflow_dispatch:

jobs:
  scan:
    runs-on: ubuntu-latest
    steps:
      - name: Install eks-upgrade-check
        run: |
          curl -sL https://github.com/mstrugarevic1/eks-upgrade-check/releases/latest/download/eks-upgrade-check_linux_amd64.tar.gz | tar xz
          sudo mv eks-upgrade-check /usr/local/bin/
      - name: Configure kubeconfig
        run: aws eks update-kubeconfig --name ${{ vars.CLUSTER_NAME }} --region ${{ vars.AWS_REGION }}
      - name: Run preflight scan
        run: eks-upgrade-check scan --provider=eks --output=json > report.json
      - name: Upload report
        if: always()
        uses: actions/upload-artifact@v4
        with:
          name: preflight-report
          path: report.json
```

AWS credentials for this workflow (for example `aws-actions/configure-aws-credentials` with OIDC) are not shown.

## Development

```bash
make test
make lint               # requires golangci-lint
make release-snapshot   # requires goreleaser
```
