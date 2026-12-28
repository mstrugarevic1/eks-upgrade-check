from datetime import UTC, datetime, timedelta

import pytest
from botocore.exceptions import ClientError, EndpointConnectionError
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
    ScanTimeout,
    SelfManagedAddon,
    Snapshot,
    Subnet,
    Webhook,
)

NOW = datetime(2026, 12, 15, 12, 0, tzinfo=UTC)
APP = {"app": "web"}
REPLICA_SET = [{"kind": "ReplicaSet", "name": "web-1", "controller": True}]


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


def make_deployment(name, pod_spec=None, replicas=2, available=2, labels=None) -> dict:
    return {
        "metadata": {"name": name, "namespace": "app"},
        "spec": {
            "replicas": replicas, "selector": {"matchLabels": labels or {"app": name}},
            "template": {"spec": pod_spec or {}},
        },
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
    snap.errors["fargate"] = ValueError("no profiles")
    snap.errors["insights"] = AWSUnavailable("AWS credentials expired")
    results = {result.check: result for result in checks.run_checks(snap)}

    assert len(results) == 15
    quota = results["ENI quota"]
    assert (quota.status, quota.summary) == (
        NOT_CHECKED, "not checked: AccessDeniedException (servicequotas:GetServiceQuota)"
    )
    assert results["Fargate"].status == NOT_CHECKED
    assert results["Fargate"].summary == "not checked: no profiles"
    assert results["Upgrade Insights"].summary == "not checked: AWS credentials expired"
    assert results["Node health"].status == OK


def test_reason():
    long = ValueError("dial tcp 10.0.0.1:443: i/o timeout " * 10 + "\nsecond line\nthird line")
    text = checks.reason(CallError("list pods", long))
    assert "\n" not in text and len(text) == 100 and text.endswith("…")

    forbidden = ApiException(status=403, reason="Forbidden")
    forbidden.body = '{"kind": "Status", "reason": "Forbidden", "message": "pods is forbidden"}'
    assert checks.reason(CallError("list pods", forbidden)) == "Forbidden (list pods)"
    assert checks.reason(ValueError("short")) == "short"

    # These fail every call, so the call is left out and the report prints them once.
    expired = ClientError({"Error": {"Code": "ExpiredTokenException", "Message": "expired"}}, "ListAddons")
    assert checks.reason(CallError("eks:ListAddons", expired)) == "AWS credentials expired"
    offline = EndpointConnectionError(endpoint_url="https://eks.eu-west-1.amazonaws.com")
    assert checks.reason(CallError("eks:ListAddons", offline)) == "cannot reach AWS"
    assert checks.reason(CallError("list pods", ScanTimeout())) == "scan timeout exceeded"
    refused = CallError("list pods", ConnectionRefusedError(61, "Connection refused"))
    assert checks.reason(refused) == "cannot reach the cluster: connection refused"


def test_finish_sorts_and_counts():
    def finding(level, namespace, name):
        return Finding(level, "Pod", name, "", "", "", namespace=namespace)

    result = Result("", [finding(WARN, "b", "x"), finding(BLOCK, "a", "y"), finding(BLOCK, "a", "b")])
    checks.finish(result)
    assert (result.status, result.summary) == (BLOCK, "2 blockers, 1 warning")
    assert resources(result) == ["Pod a/b", "Pod a/y", "Pod b/x"]
    result = Result("", [finding(WARN, "a", "a"), finding(BLOCK, "b", "x")])
    checks.finish(result)
    assert resources(result) == ["Pod b/x", "Pod a/a"]  # blockers first
    assert Finding(BLOCK, "Cluster subnets", "", "", "", "").resource == "Cluster subnets"


# --- Version and support ---


@pytest.mark.parametrize(("standard", "extended", "message"), [
    ("2025-03-23", "2026-03-23", "is out of extended support since 2026-03-23"),
    ("2026-03-23", "2027-03-23", "is in extended support until 2027-03-23 (extra cost)"),
    ("2027-01-10", "2028-01-10", "leaves standard support on 2027-01-10"),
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
    assert checks.format_age(timedelta(hours=2)) == "2h"
    assert checks.format_age(timedelta(minutes=9, seconds=31)) == "10m"
    assert checks.format_age(timedelta(days=2, minutes=5)) == "48h5m"
    assert checks.format_age(timedelta(hours=2, minutes=5)) == "2h5m"
    assert checks.format_age(timedelta(minutes=59, seconds=40)) == "1h"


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
        Insight("Addons", "UNKNOWN", recommendation="upgrade it", resources=["add-on coredns: DEGRADED"]),
    ])
    result = run(checks.check_insights, snap, BLOCK)
    assert result.summary == "1 blocker, 2 warnings"
    findings = {finding.resource: finding for finding in result.findings}
    assert findings['Insight "Addons"'].message == "could not be evaluated by EKS"
    assert findings['Insight "Addons"'].details == ["add-on coredns: DEGRADED"]
    assert findings['Insight "Addons"'].fix == ""  # the problem is not confirmed
    blocker = findings['Insight "Deprecated APIs"']
    assert (blocker.level, blocker.fix) == (BLOCK, "do the thing")
    assert blocker.message == "has status ERROR: removed API in use"
    assert blocker.details == [
        "r1", "r2", "r3", "r4", "r5", "+2 more",
        "/apis/a/v1beta1/x → /apis/a/v1/x", "  helm/3.14: 12 requests in the last 30 days",
    ]

    snap.insights = snap.insights[:1]
    assert run(checks.check_insights, snap, OK).summary == "1 of 1 passing for 1.30"
    snap.insights = []
    run(checks.check_insights, snap, WARN)


# --- Changes in the target version ---

GIT_REPO = {"volumes": [{"name": "config", "emptyDir": {}}, {"name": "code", "gitRepo": {"repository": "x"}}]}
INGRESS_NGINX = {"containers": [{"image": "registry.k8s.io/ingress-nginx/controller:v1.15.1@sha256:594c"}]}


def runtime_node(name, version, labels=None) -> dict:
    node = make_node(name, labels=labels)
    node["status"]["nodeInfo"] = {"containerRuntimeVersion": version}
    return node


def affected_snapshot(target) -> Snapshot:
    return make_snapshot(
        target=target,
        nodes=[runtime_node("a", "containerd://1.7.27")],
        deployments=[make_deployment("git", GIT_REPO), make_deployment("ingress", INGRESS_NGINX)],
    )


def test_changes_run_only_the_rules_for_the_target():
    assert run(checks.check_changes, affected_snapshot("1.32"), OK).summary == "no rules for 1.32"
    for target in ("1.33", "1.34"):
        result = run(checks.check_changes, affected_snapshot(target), BLOCK)
        assert resources(result) == ["Deployment app/git"]
        assert result.findings[0].message == "uses a gitRepo volume, which is disabled since Kubernetes 1.33"
    result = run(checks.check_changes, affected_snapshot("1.35"), BLOCK)
    assert resources(result) == ["Deployment app/git", "Deployment app/ingress"]
    for target in ("1.36", "1.37"):
        result = run(checks.check_changes, affected_snapshot(target), BLOCK)
        assert [(finding.level, finding.resource) for finding in result.findings] == [
            (BLOCK, "Deployment app/git"), (WARN, "Self-managed nodes"), (WARN, "Deployment app/ingress")
        ]
    result = run(checks.check_changes, make_snapshot(target="1.36"), OK)
    assert result.summary == "no affected nodes or workloads found"


def test_changes_check_is_named_after_the_target():
    names = [result.check for result in checks.run_checks(make_snapshot(target="1.36"))]
    assert names[2:4] == ["Upgrade Insights", "Changes in 1.36"]


def test_containerd_is_grouped_by_node_owner():
    old = "containerd://1.7.27"
    group, pool, compute = checks.NODEGROUP_LABEL, checks.NODEPOOL_LABEL, checks.COMPUTE_TYPE_LABEL
    snap = make_snapshot(target="1.36", nodes=[
        runtime_node("a", old, {group: "ng"}), runtime_node("b", old, {group: "ng"}),
        runtime_node("c", "containerd://2.1.4", {group: "ng"}), runtime_node("d", old, {pool: "default"}),
        runtime_node("e", old), runtime_node("f", "containerd://2.1.4"), make_node("no-info"),
        runtime_node("auto", old, {pool: "general", compute: "auto"}), runtime_node("fg", old, {compute: "fargate"}),
        runtime_node("hybrid", old, {compute: "hybrid"}),
    ])
    result = run(checks.check_changes, snap, WARN)
    assert [f"{finding.resource} {finding.message}" for finding in result.findings] == [
        "Self-managed nodes run containerd 1.x (1 node)",
        "Hybrid nodes run containerd 1.x (1 node)",
        "NodePool default runs containerd 1.x (1 node)",
        "Node group ng runs containerd 1.x (2 nodes)",
    ]


def test_git_repo_is_grouped_by_workload():
    def pod(name, kind, owner, phase="Running"):
        owners = [{"kind": kind, "name": owner, "controller": True}]
        return make_pod(name, APP, owners, phase) | {"spec": GIT_REPO}

    snap = make_snapshot(
        target="1.36",
        deployments=[make_deployment("web", GIT_REPO), make_deployment("clean")],
        stateful_sets=[make_deployment("db", GIT_REPO, replicas=0)],
        pods=[
            pod("web-1-a", "ReplicaSet", "web-1"), pod("web-1-b", "ReplicaSet", "web-1"),
            pod("agent-a", "DaemonSet", "agent"), pod("agent-b", "DaemonSet", "agent"),
            pod("job-a", "Job", "job", phase="Succeeded"), make_pod("bare") | {"spec": GIT_REPO},
        ],
    )
    result = run(checks.check_changes, snap, BLOCK)
    assert resources(result) == ["DaemonSet app/agent", "Pod app/bare", "StatefulSet app/db", "Deployment app/web"]


@pytest.mark.parametrize(("image", "expected"), [
    ("registry.k8s.io/ingress-nginx/controller:v1.15.1@sha256:594c", True),
    ("registry.k8s.io/ingress-nginx/controller-chroot:v1.15.1", True),
    ("mirror.example.com:5000/k8s/ingress-nginx/controller", True),
    ("quay.io/kubernetes-ingress-controller/nginx-ingress-controller:0.33.0", True),
    ("nginx/nginx-ingress:5.3.0", False),  # F5 NGINX
    ("registry.k8s.io/ingress-nginx/kube-webhook-certgen:v1.6.9", False),
    ("nginx:1.29", False),
])
def test_ingress_nginx_image(image, expected):
    assert checks.runs_ingress_nginx({"containers": [{"image": "envoy:1"}, {"image": image}]}) is expected


# --- Node health ---


def test_nodes():
    snap = make_snapshot(nodes=[make_node("a")])
    assert run(checks.check_nodes, snap, OK).summary == "1 node, all Ready and schedulable"
    snap.nodes = [make_node("a", ready=False)]
    run(checks.check_nodes, snap, WARN)
    snap.nodes = [make_node("a") | {"spec": {"unschedulable": True}}]
    assert run(checks.check_nodes, snap, WARN).findings[0].message == "is cordoned, so drained pods have less room"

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
    assert {finding.resource: (finding.message, finding.details) for finding in result.findings} == {
        "Pod app/stuck": ("is Terminating for 2h", ["stuck, on node ip-1, finalizers: example.com/cleanup"]),
        "Namespace old-app": ("is Terminating for 2h", [remaining]),
    }


def test_workloads():
    snap = make_snapshot(pods=[make_pod("new", phase="Pending", creationTimestamp=timestamp(timedelta(minutes=1)))])
    run(checks.check_workloads, snap, OK)

    crash = make_pod("crash", creationTimestamp=timestamp(timedelta()))
    crash["status"]["containerStatuses"] = [CRASHING]
    snap.pods = [crash, make_pod("stuck", phase="Pending", creationTimestamp=timestamp(timedelta(minutes=10)))]
    snap.deployments = [make_deployment("web", available=0)]
    result = run(checks.check_workloads, snap, WARN)
    assert [finding.message for finding in result.findings] == [
        "is in CrashLoopBackOff", "is Pending for 10m", "has 0 of 2 replicas available"
    ]


CRASHING = {"name": "app", "state": {"waiting": {"reason": "CrashLoopBackOff"}}}


def crashing_pod(name, labels=None, owners=None) -> dict:
    pod = make_pod(name, labels, owners, creationTimestamp=timestamp(timedelta()))
    pod["status"]["containerStatuses"] = [CRASHING]
    return pod


@pytest.mark.parametrize(("state", "restarts", "phase", "expected"), [
    ({"waiting": {"reason": "CrashLoopBackOff"}}, 3, "Running", "app"),
    ({"terminated": {"reason": "Error", "exitCode": 1}}, 3, "Running", "app"),  # seen on Kubernetes 1.35
    ({"terminated": {"reason": "Error", "exitCode": 1}}, 0, "Running", ""),
    ({"terminated": {"reason": "Completed", "exitCode": 0}}, 1, "Running", ""),
    ({"terminated": {"reason": "Error", "exitCode": 1}}, 3, "Failed", ""),  # a Job that gave up
    ({"waiting": {"reason": "ContainerCreating"}}, 0, "Pending", ""),
    ({"running": {}}, 5, "Running", ""),
])
def test_crash_looping(state, restarts, phase, expected):
    pod = make_pod("web", phase=phase)
    pod["status"]["containerStatuses"] = [{"name": "app", "state": state, "restartCount": restarts}]
    assert checks.crash_looping(pod) == expected


def test_crashing_pods_are_grouped_by_deployment():
    snap = make_snapshot(
        deployments=[make_deployment("web", replicas=20, available=0)],
        pods=[crashing_pod(f"web-1-{number}", APP, REPLICA_SET) for number in range(20)],
    )
    result = run(checks.check_workloads, snap, WARN)
    assert [(finding.resource, finding.message, finding.fix) for finding in result.findings] == [(
        "Deployment app/web", "has 0 of 20 replicas available, CrashLoopBackOff",
        "kubectl logs -n app deploy/web --previous",
    )]

    # Some replicas are available: the command names a pod that crashes, and its container.
    snap.deployments[0]["status"]["availableReplicas"] = 5
    snap.pods[0]["status"]["containerStatuses"] = [{"name": "proxy", "state": {"running": {}}}, CRASHING]
    result = run(checks.check_workloads, snap, WARN)
    assert [(finding.resource, finding.message, finding.fix) for finding in result.findings] == [(
        "Deployment app/web", "has 20 pods in CrashLoopBackOff", "kubectl logs -n app web-1-0 --previous -c app",
    )]


def test_pending_pods_of_an_unavailable_deployment_are_one_finding():
    pods = [
        make_pod(f"web-1-{age}", APP, REPLICA_SET, "Pending", creationTimestamp=timestamp(timedelta(minutes=age)))
        for age in (6, 7)
    ]
    describe = "Check for missing CPU or memory, taints and unbound volumes: kubectl describe pod -n app web-1-"
    crashing = crashing_pod("web-1-x", APP, REPLICA_SET)
    for pods_seen, message, fix in [
        (pods[:1], "1 pod Pending for 6m", describe + "6"),
        (pods, "2 pods, the oldest Pending for 7m", describe + "7"),
        ([crashing, pods[0]], "CrashLoopBackOff, 1 pod Pending for 6m", "kubectl logs -n app deploy/web --previous"),
    ]:
        snap = make_snapshot(deployments=[make_deployment("web", replicas=2, available=0)], pods=pods_seen)
        result = run(checks.check_workloads, snap, WARN)
        assert [(finding.resource, finding.message, finding.fix) for finding in result.findings] == [
            ("Deployment app/web", f"has 0 of 2 replicas available, {message}", fix)
        ]


def test_logs_command_of_a_terminated_container():
    pod = crashing_pod("web-1-a", APP, REPLICA_SET)
    pod["status"]["containerStatuses"] = [{"name": "app", "state": {"terminated": {"exitCode": 1}}, "restartCount": 3}]
    result = run(checks.check_workloads, make_snapshot(pods=[pod]), WARN)
    assert result.findings[0].fix == "kubectl logs -n app web-1-a"


def test_problems_are_grouped_separately():
    old = {"creationTimestamp": timestamp(timedelta(hours=1))}
    snap = make_snapshot(deployments=[make_deployment("web", available=1)], pods=[
        crashing_pod("web-1-a", APP, REPLICA_SET),
        make_pod("web-1-b", APP, REPLICA_SET, "Pending", **old),
        make_pod("web-1-c", APP, REPLICA_SET, "Pending", creationTimestamp=timestamp(timedelta(minutes=10))),
        make_pod("web-1-d", APP, REPLICA_SET, deletionTimestamp=timestamp(timedelta(hours=2)), **old),
        crashing_pod("bare-1"),
        crashing_pod("bare-2"),
    ])
    result = run(checks.check_workloads, snap, WARN)
    assert [(finding.resource, finding.message) for finding in result.findings] == [
        ("Pod app/bare-1", "is in CrashLoopBackOff"),
        ("Pod app/bare-2", "is in CrashLoopBackOff"),
        ("Deployment app/web", "has 1 pod in CrashLoopBackOff"),
        ("Deployment app/web", "has 2 pods, the oldest Pending for 1h"),
        ("Deployment app/web", "has 1 pod Terminating for 2h"),
    ]


def test_pod_workload():
    def owner(kind, name):
        return [{"kind": kind, "name": name, "controller": True}]

    snap = make_snapshot(deployments=[make_deployment("all", labels=APP), make_deployment("web")])
    cases = [
        (make_pod("x", APP, owner("ReplicaSet", "web-1")), ("Deployment", "web")),  # both match, the name decides
        (make_pod("x", APP, owner("ReplicaSet", "other-1")), ("Deployment", "all")),
        (make_pod("x", {"app": "rollout"}, owner("ReplicaSet", "rollout-1")), ("ReplicaSet", "rollout-1")),
        (make_pod("x", APP, owner("StatefulSet", "db")), ("StatefulSet", "db")),
        (make_pod("x", APP, [{"kind": "Custom", "name": "not-a-controller"}]), ("Pod", "x")),
        (make_pod("x", APP), ("Pod", "x")),
    ]
    for pod, (kind, name) in cases:
        assert checks.pod_workload(snap, pod) == (kind, "app", name)
    pod = make_pod("x", APP, REPLICA_SET)
    pod["metadata"]["namespace"] = "other"
    assert checks.pod_workload(snap, pod) == ("ReplicaSet", "other", "web-1")


# --- Drain blockers ---


def test_blocking_pdb():
    snap = make_snapshot(pdbs=[make_pdb("cache", "redis", 1, {"app": "redis"})])
    assert run(checks.check_drain, snap, OK).summary == "1 PDB, none blocks a drain"

    snap.pdbs = [make_pdb("cache", "redis", 0, {"app": "redis"})]
    result = run(checks.check_drain, snap, BLOCK)
    assert resources(result) == ["PodDisruptionBudget cache/redis"]
    assert result.findings[0].message == "allows 0 disruptions"


def test_overlapping_pdbs():
    snap = make_snapshot(
        pdbs=[make_pdb("app", "a", 1, APP), make_pdb("app", "b", 1, APP)],
        pods=[make_pod("web-x", APP, REPLICA_SET)],
    )
    result = run(checks.check_drain, snap, BLOCK)
    assert result.findings[0].message == "is covered by 2 PDBs (1 pod)"
    assert result.findings[0].details == ["PDBs: a, b"]

    # One finding per set of PDBs.
    snap.pods += [make_pod("web-y", APP, REPLICA_SET), make_pod("web-z", APP, REPLICA_SET)]
    result = run(checks.check_drain, snap, BLOCK)
    assert resources(result) == ["ReplicaSet app/web-1"]
    assert result.findings[0].message == "is covered by 2 PDBs (3 pods)"
    snap.deployments = [make_deployment("web")]
    assert resources(run(checks.check_drain, snap, BLOCK)) == ["Deployment app/web"]

    # Pods of several workloads: the first pod is shown.
    result = run(checks.check_drain, make_snapshot(pdbs=snap.pdbs, pods=[*snap.pods, make_pod("bare", APP)]), BLOCK)
    overlap = result.findings[0]
    assert (overlap.resource, overlap.message) == ("Pod app/web-x", "and 3 other pods are covered by 2 PDBs")

    # The healthy count of an overlapping PDB can be out of date: only the overlap is
    # reported, unless the PDB never allows disruptions.
    snap.pdbs[0] = make_pdb("app", "a", 0, APP, healthy=0, expected=2, minAvailable=1)
    assert resources(run(checks.check_drain, snap, BLOCK)) == ["Deployment app/web"]
    snap.pdbs[0] = make_pdb("app", "a", 0, APP, healthy=0, expected=2, maxUnavailable=0)
    assert len(run(checks.check_drain, snap, BLOCK).findings) == 2


def test_drain_blockers_without_deployments():
    snap = make_snapshot(
        pdbs=[make_pdb("app", "a", 1, APP), make_pdb("app", "b", 1, APP)],
        pods=[make_pod("web-x", APP, REPLICA_SET)],
        errors={"deployments": ValueError("denied"), "statefulsets": ValueError("denied")},
    )
    results = {result.check: result for result in checks.run_checks(snap)}
    assert resources(results["Drain blockers"]) == ["ReplicaSet app/web-1"]
    assert results["Workload health"].status == NOT_CHECKED

    snap.pdbs = []
    result = run(checks.check_drain, snap, OK)
    assert result.summary == "no PodDisruptionBudgets; tolerations not checked"


@pytest.mark.parametrize(("policy", "healthy", "status"), [
    ("AlwaysAllow", 0, OK),
    ("AlwaysAllow", 1, BLOCK),
    ("IfHealthyBudget", 0, BLOCK),
    ("IfHealthyBudget", 1, BLOCK),
    (None, 0, BLOCK),
    (None, 1, BLOCK),
])
def test_unhealthy_pod_eviction_policy(policy, healthy, status):
    pdb = make_pdb("app", "web", 0, APP, healthy=healthy, expected=2)
    if policy:
        pdb["spec"]["unhealthyPodEvictionPolicy"] = policy
    snap = make_snapshot(pdbs=[pdb])
    run(checks.check_drain, snap, status)


@pytest.mark.parametrize(("toleration", "status"), [
    ({"operator": "Exists"}, WARN),
    ({"operator": "Exists", "effect": ""}, WARN),
    ({"operator": "Exists", "effect": "NoSchedule"}, WARN),
    ({"operator": "Exists", "effect": "NoExecute"}, OK),
    ({"operator": "Exists", "effect": "PreferNoSchedule"}, OK),
    ({"operator": "Exists", "key": "dedicated"}, OK),
    ({"operator": "Equal", "key": "dedicated", "value": "web"}, OK),
])
def test_tolerating_all_taints(toleration, status):
    spec = {"tolerations": [toleration]}
    expected = [] if status == OK else ["StatefulSet app/db", "Deployment app/web"]
    snap = make_snapshot(
        deployments=[make_deployment("web", spec)], stateful_sets=[make_deployment("db", spec)],
        # DaemonSets are not read; their pods are not reported either.
        pods=[make_pod("agent", owners=[{"kind": "DaemonSet", "name": "agent", "controller": True}]) | {"spec": spec}],
    )
    assert resources(run(checks.check_drain, snap, status)) == expected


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
    ({"maxUnavailable": 0}, 3, 3, "Set maxUnavailable to 1 or more. Adding replicas does not help."),
    ({"maxUnavailable": "0%"}, 1, 1,
     "Set maxUnavailable to 1 or more. Adding replicas does not help. "
     "With 1 replica, the app is down while its pod moves."),
    ({"minAvailable": "100%"}, 3, 3,
     "Lower minAvailable from 100%, or use maxUnavailable: 1. Adding replicas does not help."),
    ({"minAvailable": 1}, 1, 1,
     "Lower minAvailable (now 1), or add replicas. With 1 replica, the app is down while its pod moves."),
    ({"minAvailable": 2}, 2, 3,
     "Fix the unhealthy pods first. If it still allows 0 disruptions, relax the PDB or add replicas."),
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
    assert result.findings[0].message == "rejects every request it matches, its service has no ready endpoints"
    assert result.findings[0].details == ["webhook validate.example.com, service policy/webhook"]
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
    snap = make_snapshot(addons=[Addon("vpc-cni", "v1.15.0-eksbuild.1")])
    assert run(checks.check_addons, snap, OK).summary == "1 managed, all ACTIVE"
    snap.self_managed_addons = [SelfManagedAddon("coredns", "v1.11.1", ["v1.11.1-eksbuild.4"])]
    assert run(checks.check_addons, snap, OK).summary == "1 managed, all ACTIVE; 1 self-managed, compatible with 1.30"
    snap.addons = []
    assert run(checks.check_addons, snap, OK).summary == "1 self-managed, compatible with 1.30"
    assert run(checks.check_addons, make_snapshot(), OK).summary == "no add-ons"
    snap.addons = [Addon("vpc-cni", "v1.15.0-eksbuild.1")]
    snap.addons[0].status = "DEGRADED"
    run(checks.check_addons, snap, WARN)


@pytest.mark.parametrize(("tag", "message"), [
    ("v1.10.1-eksbuild.1", "is not listed as compatible with 1.30"),
    ("latest", "has an image tag that is not a version"),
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
        NodeGroup("ng1", "AL2023_x86_64_STANDARD"),
        NodeGroup("br", "BOTTLEROCKET_ARM_64"),
    ])
    assert run(checks.check_amis, snap, OK).summary == "AMI published for 1.30 for every node group"

    snap.node_groups.append(NodeGroup("custom", "CUSTOM"))
    assert run(checks.check_amis, snap, OK).summary == (
        "AMI published for 1.30 for 2 node groups; 1 with a custom or other AMI type (not checked)"
    )

    snap.node_groups.append(NodeGroup("al2", "AL2_x86_64", target_release_missing=True))
    result = run(checks.check_amis, snap, WARN)
    assert resources(result) == ["Node group al2"]
    assert result.findings[0].message == "has no AL2_x86_64 release for 1.30"


def test_al2_node_groups():
    snap = make_snapshot(target="1.33", node_groups=[
        NodeGroup("al2", "AL2_x86_64", target_release_missing=True),
        NodeGroup("al2-gpu", "AL2_x86_64_GPU"),
        NodeGroup("al2023", "AL2023_x86_64_STANDARD", target_release_missing=True),
    ])
    result = run(checks.check_amis, snap, BLOCK)
    assert [(finding.level, finding.name) for finding in result.findings] == [
        (BLOCK, "al2"), (BLOCK, "al2-gpu"), (WARN, "al2023")
    ]
    snap.target = "1.32"
    assert {finding.level for finding in run(checks.check_amis, snap, WARN).findings} == {WARN}


# --- Karpenter ---


def test_karpenter_version():
    snap = make_snapshot()
    run(checks.check_karpenter, snap, NOT_USED)

    snap.karpenter = Karpenter("kube-system", "karpenter", "0.36.2")
    result = run(checks.check_karpenter, snap, BLOCK)
    assert result.findings[0].message == "runs v0.36.2, but 1.30 needs Karpenter 0.37.0 or newer"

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
        ("NodePool full", "uses 950 of its cpu limit of 1000 (95%)"),
        ("NodePool units", "uses 1900m of its cpu limit of 2 (95%)"),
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
        "needs ~180 free IPs for a rolling update, has 160"
    )

    snap = subnet_snapshot()
    snap.node_groups[0].desired_size, snap.node_groups[0].max_unavailable_percentage = 30, 33  # 9.9, rounded up
    assert run(checks.check_subnets, snap, WARN).findings[0].details == [
        "up to 10 new nodes × 30 IPs"
    ]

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
