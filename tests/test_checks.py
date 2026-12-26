from datetime import UTC, datetime, timedelta

import pytest
from botocore.exceptions import ClientError
from kubernetes.client.exceptions import ApiException

from eks_upgrade_check import checks
from eks_upgrade_check.checks import BLOCK, NOT_CHECKED, NOT_USED, OK, WARN, Finding, Result
from eks_upgrade_check.collect import (
    Addon,
    AWSUnavailable,
    CallError,
    Insight,
    Karpenter,
    NodeClass,
    NodeGroup,
    NodePool,
    SelfManagedAddon,
    Snapshot,
    Subnet,
    Webhook,
)

NOW = datetime(2026, 12, 15, 12, 0, tzinfo=UTC)
APP = {"app": "web"}
REPLICA_SET = [{"kind": "ReplicaSet", "name": "web-1"}]


def make_snapshot(**fields) -> Snapshot:
    """A Snapshot for 1.29 -> 1.30 without errors."""
    values = {"cluster_name": "prod", "region": "eu-west-1", "current": "1.29", "target": "1.30", "scanned_at": NOW}
    return Snapshot(**(values | fields))


def run(check, snap: Snapshot, status: str) -> Result:
    """Run one check like run_checks does, and compare the status."""
    result = check(snap)
    checks.finish(result)
    assert result.status == status, result
    for finding in result.findings:
        assert finding.docs.startswith("https://")
    return result


def resources(result: Result) -> list[str]:
    return [finding.resource for finding in result.findings]


def timestamp(ago: timedelta) -> str:
    return (NOW - ago).strftime("%Y-%m-%dT%H:%M:%SZ")


def make_node(name, ready=True, labels=None, pods="0") -> dict:
    return {
        "metadata": {"name": name, "labels": labels or {}},
        "status": {
            "conditions": [{"type": "Ready", "status": "True" if ready else "False"}],
            "allocatable": {"pods": pods},
        },
    }


def make_pod(name, labels=None, owners=None, phase="Running", **meta) -> dict:
    return {
        "metadata": {"name": name, "namespace": "app", "labels": labels or {}, "ownerReferences": owners or [], **meta},
        "status": {"phase": phase},
    }


def make_deployment(name, pod_spec=None, replicas=2, available=2) -> dict:
    return {
        "metadata": {"name": name, "namespace": "app"},
        "spec": {"replicas": replicas, "template": {"spec": pod_spec or {}}},
        "status": {"availableReplicas": available},
    }


def make_pdb(namespace, name, allowed, labels, healthy=1, expected=1, **spec) -> dict:
    return {
        "metadata": {"name": name, "namespace": namespace},
        "spec": {"selector": {"matchLabels": labels}, **(spec or {"maxUnavailable": 0})},
        "status": {"expectedPods": expected, "currentHealthy": healthy, "disruptionsAllowed": allowed},
    }


def required_affinity(*terms) -> dict:
    node_selector = {"nodeSelectorTerms": [{"matchExpressions": [term]} for term in terms]}
    return {"nodeAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": node_selector}}


def label_in(key, *values) -> dict:
    return {"key": key, "operator": "In", "values": list(values)}


# --- Runner ---


def test_failed_sources_are_not_checked():
    snap = make_snapshot()
    denied = ClientError({"Error": {"Code": "AccessDeniedException", "Message": "no"}}, "GetServiceQuota")
    snap.errors["eni-quota"] = CallError("servicequotas:GetServiceQuota", denied)
    snap.errors["fargate"] = ValueError("cannot read the EKS cluster name; pass --cluster and --region")
    snap.errors["insights"] = AWSUnavailable("no valid AWS credentials (ExpiredTokenException)")
    results = {result.check: result for result in checks.run_checks(snap)}

    assert len(results) == 14
    quota = results["ENI quota"]
    assert (quota.status, quota.summary) == (
        NOT_CHECKED, "not checked: AccessDeniedException (servicequotas:GetServiceQuota)"
    )
    assert results["Fargate"].status == NOT_CHECKED
    assert "--cluster and --region" in results["Fargate"].summary
    assert results["Upgrade Insights"].summary == "not checked: no AWS access (see CLUSTER)"
    assert results["Node health"].status == OK


def test_reason():
    long = ValueError("dial tcp 10.0.0.1:443: i/o timeout " * 10 + "\nsecond line\nthird line")
    text = checks.reason(CallError("list pods", long))
    assert "\n" not in text and len(text) == 100 and text.endswith("…")

    forbidden = ApiException(status=403, reason="Forbidden")
    forbidden.body = '{"kind": "Status", "reason": "Forbidden", "message": "pods is forbidden"}'
    assert checks.reason(CallError("list pods", forbidden)) == "Forbidden (list pods)"
    assert checks.reason(ValueError("short")) == "short"


def test_finish_sorts_and_counts():
    def finding(level, namespace, name):
        return Finding(level, "Pod", name, "", "", "", namespace=namespace)

    result = Result("", [finding(WARN, "b", "x"), finding(BLOCK, "a", "y"), finding(BLOCK, "a", "b")])
    checks.finish(result)
    assert (result.status, result.summary) == (BLOCK, "2 blockers, 1 warning")
    assert resources(result) == ["Pod a/b", "Pod a/y", "Pod b/x"]
    assert Finding(BLOCK, "Cluster subnets", "", "", "", "").resource == "Cluster subnets"


# --- Version and support ---


@pytest.mark.parametrize(("standard", "extended", "message"), [
    ("2025-03-23", "2026-03-23", "extended support ended 2026-03-23"),
    ("2026-03-23", "2027-03-23", "in extended support since 2026-03-23 (extra cost), ends 2027-03-23"),
    ("2027-01-10", "2028-01-10", "standard support ends 2027-01-10"),
])
def test_version_warnings(standard, extended, message):
    snap = make_snapshot(versions={"1.29": support_dates(standard, extended)})
    result = run(checks.check_version, snap, WARN)
    assert result.findings[0].message == message
    assert resources(result) == ["EKS 1.29"]


def support_dates(standard, extended) -> dict:
    return {
        "endOfStandardSupportDate": datetime.fromisoformat(standard).replace(tzinfo=UTC),
        "endOfExtendedSupportDate": datetime.fromisoformat(extended).replace(tzinfo=UTC),
    }


def test_version_ok():
    snap = make_snapshot(versions={"1.29": support_dates("2027-07-29", "2028-07-29")})
    assert run(checks.check_version, snap, OK).summary == "1.29, standard support until 2027-07-29"
    # The check needs only the version list, not the cluster.
    snap.errors["eks-cluster"] = ValueError("describe cluster failed")
    assert checks.run_checks(snap)[0].summary == "1.29, standard support until 2027-07-29"

    assert run(checks.check_version, make_snapshot(), OK).summary == "1.29, EKS returned no support dates"


def test_day_is_in_utc():
    west = datetime.fromisoformat("2026-12-01T19:00:00-05:00")  # midnight UTC on December 2
    assert checks.day(west) == "2026-12-02"


def test_format_age():
    assert checks.format_age(timedelta(hours=2)) == "2h0m0s"
    assert checks.format_age(timedelta(minutes=9, seconds=31)) == "10m0s"
    assert checks.format_age(timedelta(days=2, minutes=5)) == "48h5m0s"


# --- EKS status ---


def test_status():
    snap = make_snapshot(cluster={"status": "ACTIVE"}, node_groups=[NodeGroup("ng1")])
    assert run(checks.check_status, snap, OK).summary == "cluster and 1 node group ACTIVE"

    snap.node_groups[0].status = "DEGRADED"
    snap.node_groups[0].health_issues = ["AccessDenied: denied"]
    result = run(checks.check_status, snap, WARN)
    assert resources(result) == ["Node group ng1"]
    assert result.findings[0].details == ["AccessDenied: denied"]

    snap.cluster["status"] = "UPDATING"
    run(checks.check_status, snap, BLOCK)


# --- Upgrade Insights ---


def test_insights():
    deprecation = {
        "usage": "/apis/a/v1beta1/x",
        "replacedWith": "/apis/a/v1/x",
        "clientStats": [{"userAgent": "helm/3.14", "numberOfRequestsLast30Days": 12}],
    }
    snap = make_snapshot(insights=[
        Insight("ok", "PASSING"),
        Insight(
            "Deprecated APIs", "ERROR", "removed API in use", recommendation="do the thing",
            resources=["r1", "r2", "r3", "r4", "r5", "r6", "r7"], deprecations=[deprecation],
        ),
        Insight("Kubelet skew", "WARNING", "skew"),
        Insight("Addons", "UNKNOWN"),
    ])
    result = run(checks.check_insights, snap, BLOCK)
    assert result.summary == "1 blocker, 2 warnings"
    findings = {finding.resource: finding for finding in result.findings}
    assert findings['Insight "Addons"'].message == "EKS could not evaluate this insight"
    blocker = findings['Insight "Deprecated APIs"']
    assert (blocker.level, blocker.fix) == (BLOCK, "do the thing")
    assert blocker.details == [
        "r1", "r2", "r3", "r4", "r5", "+2 more",
        "/apis/a/v1beta1/x → /apis/a/v1/x", "  helm/3.14: 12 requests in the last 30 days",
    ]

    snap.insights = snap.insights[:1]
    assert run(checks.check_insights, snap, OK).summary == "1 of 1 passing for 1.30"
    snap.insights = []
    run(checks.check_insights, snap, WARN)


# --- Node health ---


def test_nodes():
    snap = make_snapshot(nodes=[make_node("a")])
    assert run(checks.check_nodes, snap, OK).summary == "1 node, all Ready and schedulable"
    snap.nodes = [make_node("a", ready=False)]
    run(checks.check_nodes, snap, WARN)
    snap.nodes = [make_node("a") | {"spec": {"unschedulable": True}}]
    assert run(checks.check_nodes, snap, WARN).findings[0].message == "node is cordoned"

    assert not checks.self_managed(make_node("a", labels={checks.NODEGROUP_LABEL: "ng1"}))
    assert checks.self_managed(make_node("b"))


# --- Pinned workloads ---


def test_pinned_workloads():
    host, group = checks.HOSTNAME_LABEL, checks.NODEGROUP_LABEL
    preferred = {"nodeAffinity": {"preferredDuringSchedulingIgnoredDuringExecution": [
        {"weight": 1, "preference": {"matchExpressions": [label_in(host, "ip-1")]}}
    ]}}
    both = {"nodeSelector": {group: "ng1"}, "affinity": required_affinity(label_in(group, "ng1"))}
    snap = make_snapshot(deployments=[
        make_deployment("by-selector", {"nodeSelector": {host: "ip-1"}}),
        make_deployment("by-affinity", {"affinity": required_affinity(label_in(host, "ip-2"))}),
        make_deployment("by-nodename", {"nodeName": "ip-3"}),
        make_deployment("ng-a", {"nodeSelector": {group: "ng1"}}),
        make_deployment("ng-b", both),
        make_deployment("preferred", {"affinity": preferred}),
        make_deployment("two-terms", {"affinity": required_affinity(label_in(host, "ip-1"), label_in("zone", "a"))}),
    ])
    result = run(checks.check_pinning, snap, WARN)
    assert resources(result) == [
        "Deployment app/by-affinity", "Deployment app/by-nodename", "Deployment app/by-selector"
    ]
    assert checks.node_pins(both, group) == ["ng1"]


# --- Workload health ---


def test_stuck_terminating():
    old, recent = timestamp(timedelta(hours=2)), timestamp(timedelta(minutes=1))
    remaining = "Some content in the namespace has finalizers remaining: example.com/cleanup in 1 resource instances"
    stuck = make_pod("stuck", deletionTimestamp=old, finalizers=["example.com/cleanup"])
    stuck["spec"] = {"nodeName": "ip-1"}
    snap = make_snapshot(
        namespaces=[{
            "metadata": {"name": "old-app", "deletionTimestamp": old},
            "status": {"conditions": [{"type": "NamespaceFinalizersRemaining", "status": "True", "message": remaining}]},
        }],
        pods=[stuck, make_pod("fresh", phase="Pending", deletionTimestamp=recent, finalizers=["x"])],
    )
    result = run(checks.check_workloads, snap, WARN)
    assert {finding.resource: finding.message for finding in result.findings} == {
        "Pod app/stuck": "Terminating for 2h0m0s on node ip-1; finalizers: example.com/cleanup",
        "Namespace old-app": f"Terminating for 2h0m0s; {remaining}",
    }


def test_workloads():
    snap = make_snapshot(pods=[make_pod("new", phase="Pending", creationTimestamp=timestamp(timedelta(minutes=1)))])
    run(checks.check_workloads, snap, OK)

    crash = make_pod("crash", creationTimestamp=timestamp(timedelta()))
    crash["status"]["containerStatuses"] = [{"state": {"waiting": {"reason": "CrashLoopBackOff"}}}]
    snap.pods = [crash, make_pod("stuck", phase="Pending", creationTimestamp=timestamp(timedelta(minutes=10)))]
    snap.deployments = [make_deployment("web", available=0)]
    result = run(checks.check_workloads, snap, WARN)
    assert [finding.message for finding in result.findings] == [
        "container in CrashLoopBackOff", "pod Pending for 10m0s", "0 of 2 replicas available"
    ]


# --- Drain blockers ---


def test_blocking_pdb():
    snap = make_snapshot(pdbs=[make_pdb("cache", "redis", 1, {"app": "redis"})])
    assert run(checks.check_drain, snap, OK).summary == "1 PDB, all allow disruptions"

    snap.pdbs = [make_pdb("cache", "redis", 0, {"app": "redis"})]
    result = run(checks.check_drain, snap, BLOCK)
    assert resources(result) == ["PodDisruptionBudget cache/redis"]
    assert result.findings[0].message == "maxUnavailable=0 with 1 healthy of 1 expected pods allows 0 disruptions"


def test_overlapping_pdbs():
    snap = make_snapshot(
        pdbs=[make_pdb("app", "a", 1, APP), make_pdb("app", "b", 1, APP)],
        pods=[make_pod("web-x", APP, REPLICA_SET)],
    )
    result = run(checks.check_drain, snap, BLOCK)
    assert [finding.message for finding in result.findings] == [
        "covered by 2 PodDisruptionBudgets (a, b); the eviction API refuses to evict it"
    ]

    # One finding per set of PDBs.
    snap.pods += [make_pod("web-y", APP, REPLICA_SET), make_pod("web-z", APP, REPLICA_SET)]
    result = run(checks.check_drain, snap, BLOCK)
    assert resources(result) == ["Pod app/web-x"]
    assert result.findings[0].message == (
        "this and 2 other pods are covered by 2 PodDisruptionBudgets (a, b); the eviction API refuses to evict them"
    )

    # The healthy count of an overlapping PDB can be out of date: only the overlap is
    # reported, unless the PDB never allows disruptions.
    snap.pdbs[0] = make_pdb("app", "a", 0, APP, healthy=0, expected=2, minAvailable=1)
    assert resources(run(checks.check_drain, snap, BLOCK)) == ["Pod app/web-x"]
    snap.pdbs[0] = make_pdb("app", "a", 0, APP, healthy=0, expected=2, maxUnavailable=0)
    assert len(run(checks.check_drain, snap, BLOCK).findings) == 2


def test_drain_with_auto_mode():
    snap = make_snapshot(
        pdbs=[make_pdb("app", "a", 1, APP), make_pdb("app", "b", 1, APP), make_pdb("cache", "redis", 0, {"app": "redis"})],
        pods=[make_pod("web-x", APP, REPLICA_SET)],
        nodes=[
            make_node("auto", labels={checks.COMPUTE_TYPE_LABEL: "auto"}),
            make_node("fg", labels={checks.COMPUTE_TYPE_LABEL: "fargate"}),
        ],
    )
    assert len(run(checks.check_drain, snap, WARN).findings) == 2
    snap.nodes.append(make_node("managed", labels={checks.NODEGROUP_LABEL: "ng"}))
    run(checks.check_drain, snap, BLOCK)


def test_bare_pods():
    snap = make_snapshot(pods=[
        make_pod("debug"),
        make_pod("node-agent", owners=[{"kind": "DaemonSet", "name": "agent"}]),
        make_pod("kube-proxy-x", annotations={checks.MIRROR_POD_ANNOTATION: "x"}),
        make_pod("done", phase="Succeeded"),
    ])
    assert resources(run(checks.check_drain, snap, WARN)) == ["Pod app/debug"]


def test_blocked_by_pdb():
    snap = make_snapshot(pdbs=[make_pdb("app", "web", 0, APP)])
    assert checks.blocked_by_pdb(snap, "app", APP)
    assert not checks.blocked_by_pdb(snap, "app", {"app": "solo"})
    assert not checks.blocked_by_pdb(snap, "other", APP)


@pytest.mark.parametrize(("selector", "labels", "expected"), [
    (None, APP, False),  # a missing selector matches nothing
    ({}, APP, True),  # an empty selector matches everything
    ({}, {}, True),
    ({"matchLabels": {"app": "web"}}, {"app": "web", "tier": "front"}, True),
    ({"matchLabels": {"app": "web", "tier": "back"}}, {"app": "web"}, False),
    ({"matchExpressions": [{"key": "app", "operator": "In", "values": ["web", "api"]}]}, APP, True),
    ({"matchExpressions": [{"key": "app", "operator": "In", "values": ["api"]}]}, APP, False),
    ({"matchExpressions": [{"key": "app", "operator": "NotIn", "values": ["web"]}]}, APP, False),
    ({"matchExpressions": [{"key": "tier", "operator": "NotIn", "values": ["back"]}]}, APP, True),
    ({"matchExpressions": [{"key": "app", "operator": "Exists"}]}, APP, True),
    ({"matchExpressions": [{"key": "tier", "operator": "Exists"}]}, APP, False),
    ({"matchExpressions": [{"key": "tier", "operator": "DoesNotExist"}]}, APP, True),
    ({"matchLabels": APP, "matchExpressions": [{"key": "app", "operator": "DoesNotExist"}]}, APP, False),
])
def test_selector_matches(selector, labels, expected):
    assert checks.selector_matches(selector, labels) is expected


@pytest.mark.parametrize(("spec", "healthy", "expected", "fix"), [
    ({"maxUnavailable": 0}, 3, 3, "Set maxUnavailable to 1 or more. Adding replicas does not help while it is 0."),
    ({"maxUnavailable": "0%"}, 1, 1,
     "Set maxUnavailable to 1 or more. Adding replicas does not help while it is 0%. "
     "With 1 replica, the application is unavailable while its pod moves."),
    ({"minAvailable": "100%"}, 3, 3,
     "Lower minAvailable, or use maxUnavailable: 1 instead. Adding replicas does not help while it is 100%."),
    ({"minAvailable": 1}, 1, 1,
     "Lower minAvailable, or add replicas so that more pods run than it requires. "
     "With 1 replica, the application is unavailable while its pod moves."),
    ({"minAvailable": 2}, 2, 3,
     "Fix the pods that are not healthy first. If the PDB still allows 0 disruptions, relax it or add replicas."),
])
def test_pdb_fix(spec, healthy, expected, fix):
    assert checks.pdb_fix(make_pdb("app", "web", 0, APP, healthy, expected, **spec)) == fix


# --- Webhooks ---

VALIDATING = "ValidatingWebhookConfiguration"
MUTATING = "MutatingWebhookConfiguration"


def make_webhooks(ready: int) -> list[Webhook]:
    return [
        Webhook(VALIDATING, "policy", "validate.example.com", "policy/webhook", ready),
        Webhook(MUTATING, "inject", "mutate.example.com", "policy/webhook", ready),
    ]


def test_webhooks_without_endpoints():
    validating, mutating = make_webhooks(ready=0)
    result = run(checks.check_webhooks, make_snapshot(webhooks=[validating]), WARN)
    assert resources(result) == [f"{VALIDATING} policy"]
    assert result.findings[0].message == (
        "fail-closed validating webhook validate.example.com, service policy/webhook has no ready endpoints"
    )
    result = run(checks.check_webhooks, make_snapshot(webhooks=[mutating]), WARN)
    assert resources(result) == [f"{MUTATING} inject"]
    result = run(checks.check_webhooks, make_snapshot(webhooks=[validating, mutating]), WARN)
    assert resources(result) == [f"{MUTATING} inject", f"{VALIDATING} policy"]


def test_webhooks_ok():
    ready = make_webhooks(ready=1)
    url = Webhook(VALIDATING, "ext", "ext.example.com")
    for webhooks, summary in [
        (ready, "2 fail-closed, all with ready endpoints"),
        ([], "no fail-closed webhooks"),
        ([ready[0], url], "1 fail-closed, all with ready endpoints; 1 with an external URL (not checked)"),
        ([url], "1 fail-closed with an external URL (not checked)"),
    ]:
        assert run(checks.check_webhooks, make_snapshot(webhooks=webhooks), OK).summary == summary


# --- Add-ons ---


def test_managed_addons():
    snap = make_snapshot(addons=[Addon("vpc-cni", "v1.15.0-eksbuild.1", default="v1.18.0-eksbuild.1")])
    assert run(checks.check_addons, snap, OK).summary == "1 managed, 0 self-managed, all compatible"
    snap.addons[0].status = "DEGRADED"
    run(checks.check_addons, snap, WARN)


@pytest.mark.parametrize(("tag", "message"), [
    ("v1.10.1-eksbuild.1", "version is not listed as compatible with Kubernetes 1.30"),
    ("latest", "cannot parse version from image tag"),
])
def test_self_managed_addons(tag, message):
    snap = make_snapshot(self_managed_addons=[
        SelfManagedAddon("coredns", tag, ["v1.11.1-eksbuild.4"], "v1.11.1-eksbuild.4"),
        # kube-proxy matches on the base version.
        SelfManagedAddon("kube-proxy", "v1.30.0-minimal-eksbuild.2", ["v1.30.0-eksbuild.3"]),
    ])
    result = run(checks.check_addons, snap, WARN)
    assert resources(result) == [f"Self-managed add-on coredns {tag}"]
    assert result.findings[0].message == message


# --- Node AMIs ---


def test_amis():
    snap = make_snapshot(node_groups=[
        NodeGroup("ng1", "AL2023_x86_64_STANDARD", target_release="1.30.8-20261205"),
        NodeGroup("br", "BOTTLEROCKET_ARM_64", target_release="1.30.0-abc123"),
    ])
    assert run(checks.check_amis, snap, OK).summary == "AMI published for 1.30 for every node group"

    snap.node_groups.append(NodeGroup("custom", "CUSTOM"))
    assert run(checks.check_amis, snap, OK).summary == (
        "AMI published for 1.30 for 2 node groups; 1 with a custom or other AMI type (see upgrade steps)"
    )

    snap.node_groups.append(NodeGroup("al2", "AL2_x86_64", target_release_missing=True))
    result = run(checks.check_amis, snap, WARN)
    assert resources(result) == ["Node group al2"]
    assert result.findings[0].message == "no AL2_x86_64 release published for Kubernetes 1.30"


# --- Karpenter ---


def test_karpenter_version():
    snap = make_snapshot()
    run(checks.check_karpenter, snap, NOT_USED)

    snap.karpenter = Karpenter("kube-system", "karpenter", "0.36.2")
    result = run(checks.check_karpenter, snap, BLOCK)
    assert result.findings[0].message == "Karpenter v0.36.2; Kubernetes 1.30 requires Karpenter 0.37.0 or newer"

    snap.karpenter.tag = "1.0.5"
    assert run(checks.check_karpenter, snap, OK).summary == "v1.0.5, compatible with 1.30"
    snap.karpenter.tag = "latest"
    run(checks.check_karpenter, snap, WARN)
    snap.karpenter.tag = "1.0.5"
    snap.target = "1.99"  # not in the compatibility matrix
    run(checks.check_karpenter, snap, WARN)

    # 1.10 is newer than the minimum 1.9.0, although it sorts before it as text.
    snap.karpenter.tag, snap.target = "1.10.0", "1.35"
    run(checks.check_karpenter, snap, OK)


def test_karpenter_node_classes():
    snap = make_snapshot(karpenter=Karpenter("kube-system", "karpenter", "1.0.5", node_classes=[
        NodeClass("latest", ["al2023@latest"]),
        NodeClass("pinned", ["al2023@v20261101"]),
        NodeClass("by-id", ["ami-0123"]),
    ]))
    assert resources(run(checks.check_karpenter, snap, WARN)) == ["EC2NodeClass by-id", "EC2NodeClass pinned"]


def test_karpenter_al2_node_class():
    snap = make_snapshot(target="1.32", karpenter=Karpenter("kube-system", "karpenter", "1.9.0", node_classes=[
        NodeClass("al2", ["al2@latest"]), NodeClass("al2023", ["al2023@latest"]),
    ]))
    run(checks.check_karpenter, snap, OK)
    snap.target = "1.33"
    assert resources(run(checks.check_karpenter, snap, BLOCK)) == ["EC2NodeClass al2"]


def test_node_pool_limits():
    pools = [
        NodePool("full", {"cpu": "1000", "memory": "1000Gi"}, {"cpu": "950", "memory": "100Gi"}),
        NodePool("half", {"cpu": "1000"}, {"cpu": "500"}),
        NodePool("unlimited", {}, {"cpu": "5000"}),
        NodePool("units", {"cpu": "2", "memory": "1Ti"}, {"cpu": "1900m", "memory": "500Gi"}),
        NodePool("zero", {"cpu": "0"}, {"cpu": "1"}),
        NodePool("unused", {"cpu": "10"}, {}),
    ]
    snap = make_snapshot(karpenter=Karpenter("kube-system", "karpenter", "1.0.5", node_pools=pools))
    result = run(checks.check_karpenter, snap, WARN)
    assert [(finding.resource, finding.message) for finding in result.findings] == [
        ("NodePool full", "cpu in use 950 of limit 1000 (95%); drift replacement may stall"),
        ("NodePool units", "cpu in use 1900m of limit 2 (95%); drift replacement may stall"),
    ]


# --- Subnets ---


def subnet_snapshot() -> Snapshot:
    group = {checks.NODEGROUP_LABEL: "ng1"}
    return make_snapshot(
        cluster={"resourcesVpcConfig": {"subnetIds": ["subnet-a", "subnet-b"]}},
        node_groups=[NodeGroup("ng1", subnets=["subnet-c", "subnet-d", "subnet-e"], desired_size=6)],
        subnets={
            "subnet-a": Subnet("a", 100), "subnet-b": Subnet("b", 100),
            "subnet-c": Subnet("a", 100), "subnet-d": Subnet("b", 60), "subnet-e": Subnet("c", 52),
        },
        nodes=[make_node("n1", labels=group, pods="29"), make_node("n2", labels=group, pods="17")],
    )


def test_node_group_subnets():
    snap = subnet_snapshot()  # 3 AZs: 6 new nodes × 30 IPs
    assert run(checks.check_subnets, snap, OK).summary == "ng1 needs ~180 free IPs, has 212"

    snap.subnets["subnet-e"].free = 0
    assert run(checks.check_subnets, snap, WARN).findings[0].message == (
        "rolling update can start up to 6 nodes × 30 IPs = 180; the subnets of ng1 have 160 free"
    )

    snap = subnet_snapshot()
    snap.node_groups[0].desired_size, snap.node_groups[0].max_unavailable_percentage = 30, 33  # 9.9, rounded up
    assert run(checks.check_subnets, snap, WARN).findings[0].message == (
        "rolling update can start up to 10 nodes × 30 IPs = 300; the subnets of ng1 have 212 free"
    )

    snap = subnet_snapshot()
    snap.nodes = []
    assert run(checks.check_subnets, snap, OK).summary == "ng1 has no nodes, estimate skipped"


def test_cluster_subnets():
    snap = subnet_snapshot()
    snap.subnets["subnet-a"].free = 2
    assert resources(run(checks.check_subnets, snap, WARN)) == ["Subnet subnet-a"]
    snap.subnets["subnet-b"].free = 0
    assert resources(run(checks.check_subnets, snap, BLOCK)) == ["Cluster subnets"]


# --- ENI quota and Fargate ---


def test_eni_quota():
    snap = make_snapshot(enis=412, eni_quota=5000.0)
    assert run(checks.check_eni_quota, snap, OK).summary == "412 of 5000 network interfaces used"
    snap.enis = 4500
    run(checks.check_eni_quota, snap, WARN)


def test_fargate():
    snap = make_snapshot()
    run(checks.check_fargate, snap, NOT_USED)
    snap.fargate_profiles = [{"fargateProfileName": "default", "status": "ACTIVE"}]
    assert run(checks.check_fargate, snap, OK).summary == "1 profile active"
    snap.fargate_profiles[0]["status"] = "CREATE_FAILED"
    run(checks.check_fargate, snap, WARN)

    snap.pods = [make_pod("fg", {checks.FARGATE_PROFILE_LABEL: "default"}), make_pod("other")]
    assert checks.fargate_pods(snap) == 1
