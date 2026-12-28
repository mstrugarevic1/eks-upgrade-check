import json
import subprocess
from datetime import UTC, datetime
from pathlib import Path

import pytest
from botocore.exceptions import ClientError

from eks_upgrade_check import checks, cli, report
from eks_upgrade_check.checks import BLOCK, WARN, Finding, Result
from eks_upgrade_check.collect import (
    AWS_SOURCES,
    Addon,
    AWSUnavailable,
    CallError,
    Insight,
    Karpenter,
    NodeClass,
    NodeGroup,
    NodePool,
    ScanError,
    SelfManagedAddon,
    Snapshot,
    Subnet,
    Webhook,
)

TESTDATA = Path(__file__).parent / "testdata"
GROUP = checks.NODEGROUP_LABEL


def make_snapshot(**fields) -> Snapshot:
    """A Snapshot for 1.34 -> 1.35 without errors."""
    values = {
        "cluster_name": "prod", "region": "eu-west-1", "current": "1.34", "target": "1.35",
        "scanned_at": datetime(2026, 12, 15, 14, 32, tzinfo=UTC),
    }
    return Snapshot(**(values | fields))


def make_node(name, labels=None) -> dict:
    return {
        "metadata": {"name": name, "labels": labels or {}},
        "status": {"conditions": [{"type": "Ready", "status": "True"}], "allocatable": {"pods": "29"}},
    }


def make_pod(namespace, name, owner, labels) -> dict:
    return {
        "metadata": {
            "name": name, "namespace": namespace, "labels": labels, "ownerReferences": [{"kind": owner, "name": name.rpartition("-")[0], "controller": True}],
            "creationTimestamp": "2026-12-01T00:00:00Z",
        },
        "status": {"phase": "Running"},
    }


def make_deployment(namespace, name, replicas, labels=None, selector=None, available=1) -> dict:
    spec = {
        "selector": {"matchLabels": labels or {"app": name}},
        "template": {"metadata": {"labels": labels or {}}, "spec": {"nodeSelector": selector or {}}},
    }
    if replicas is not None:
        spec["replicas"] = replicas
    return {
        "metadata": {"name": name, "namespace": namespace},
        "spec": spec,
        "status": {"availableReplicas": available},
    }


def make_pdb(namespace, name, allowed, expected, max_unavailable, labels) -> dict:
    return {
        "metadata": {"name": name, "namespace": namespace},
        "spec": {"maxUnavailable": max_unavailable, "selector": {"matchLabels": labels}},
        "status": {"expectedPods": expected, "currentHealthy": expected, "disruptionsAllowed": allowed},
    }


def sample_snapshot() -> Snapshot:
    """The sample cluster of the golden files.

    EKS 1.34 in extended support, two drain blockers, four warnings and an ENI quota that
    cannot be read.
    """
    api, redis = {"app": "api"}, {"app": "redis"}
    refreshed = datetime(2026, 12, 15, 3, 10, tzinfo=UTC)
    denied = ClientError({"Error": {"Code": "AccessDeniedException", "Message": "not authorized"}}, "GetServiceQuota")
    webhooks = []
    for kind, config, name in [
        ("ValidatingWebhookConfiguration", "kyverno", "validate.kyverno.svc"),
        ("MutatingWebhookConfiguration", "kyverno", "mutate.kyverno.svc"),
        ("MutatingWebhookConfiguration", "aws-load-balancer-webhook", "mpod.elbv2.k8s.aws"),
    ]:
        webhooks.append(Webhook(kind, config, name, f"{config}/{config}", 2))
    insight_names = [
        "Deprecated APIs removed in Kubernetes v1.35", "Kubelet version skew", "EKS add-on version compatibility",
        "Cluster health issues", "kube-proxy version skew",
    ]
    return make_snapshot(
        context="prod",
        latest="1.36",
        aws_identity={"account": "123456789012", "arn": "arn:aws:sts::123456789012:assumed-role/admin/miro"},
        cluster={
            "status": "ACTIVE",
            "upgradePolicy": {"supportType": "EXTENDED"},
            "resourcesVpcConfig": {"subnetIds": ["subnet-0c1", "subnet-0c2"]},
        },
        versions={"1.34": {
            "endOfStandardSupportDate": datetime(2026, 12, 2, tzinfo=UTC),
            "endOfExtendedSupportDate": datetime(2027, 12, 2, tzinfo=UTC),
        }},
        insights=[Insight(name, "PASSING", last_refresh=refreshed) for name in insight_names],
        addons=[
            Addon("vpc-cni", "v1.19.2-eksbuild.1", default="v1.20.1-eksbuild.1", latest="v1.20.1-eksbuild.1"),
            Addon("kube-proxy", "v1.34.1-eksbuild.2", default="v1.35.0-eksbuild.1", latest="v1.35.0-eksbuild.1"),
        ],
        self_managed_addons=[SelfManagedAddon(
            "coredns", "v1.11.3-eksbuild.2", ["v1.12.4-eksbuild.1", "v1.12.3-eksbuild.1"], "v1.12.4-eksbuild.1"
        )],
        node_groups=[NodeGroup(
            "ng-default", "AL2023_x86_64_STANDARD", "1.34.2-20261101",
            subnets=["subnet-0a", "subnet-0b", "subnet-0c"], desired_size=6, target_release="1.35.0-20261205",
        )],
        subnets={
            "subnet-0c1": Subnet("eu-west-1a", 250), "subnet-0c2": Subnet("eu-west-1b", 250),
            "subnet-0a": Subnet("eu-west-1a", 80), "subnet-0b": Subnet("eu-west-1b", 70),
            "subnet-0c": Subnet("eu-west-1c", 62),
        },
        nodes=[make_node(f"ip-10-0-1-{number}", {GROUP: "ng-default"}) for number in range(1, 7)]
        + [make_node("ip-10-0-9-1"), make_node("ip-10-0-9-2")],
        pods=[
            make_pod("shop", "api-6d8f9c7b5-x2kqp", "ReplicaSet", api),
            make_pod("cache", "redis-0", "StatefulSet", redis),
        ],
        deployments=[
            make_deployment("shop", "api", 3, api, {GROUP: "ng-default"}),
            make_deployment("shop", "admin-ui", 1, {"app": "admin-ui"}),
            make_deployment(
                "batch", "report-worker", 2, {"app": "report-worker"},
                {checks.HOSTNAME_LABEL: "ip-10-0-2-17", GROUP: "ng-default"},
            ),
        ],
        stateful_sets=[make_deployment("cache", "redis", 1, redis, available=0)],
        pdbs=[
            make_pdb("cache", "redis", 0, 1, 0, redis),
            make_pdb("shop", "api", 1, 3, 1, api),
            make_pdb("shop", "api-legacy", 1, 3, 1, api),
        ],
        webhooks=webhooks,
        karpenter=Karpenter(
            "kube-system", "karpenter", "1.9.0",
            node_pools=[NodePool("default", {"cpu": "1000"}, {"cpu": "950"})],
            node_classes=[NodeClass("default", ["al2023@latest"])],
        ),
        errors={"eni-quota": CallError("servicequotas:GetServiceQuota", denied)},
    )


def no_aws_snapshot() -> Snapshot:
    """The sample cluster scanned with expired AWS credentials."""
    snap = sample_snapshot()
    snap.aws_identity, snap.cluster, snap.versions, snap.latest = None, None, {}, ""
    snap.insights, snap.addons, snap.self_managed_addons, snap.node_groups, snap.subnets = [], [], [], [], {}
    snap.aws_error = "AWS credentials expired"
    snap.errors = {source: AWSUnavailable(snap.aws_error) for source in AWS_SOURCES}
    return snap


def build(snap: Snapshot) -> dict:
    return report.build_report(snap, checks.run_checks(snap))


# --- Golden files ---


@pytest.mark.parametrize(("snapshot", "render", "golden"), [
    (sample_snapshot, report.render_terminal, "terminal.golden"),
    (no_aws_snapshot, report.render_terminal, "terminal_noaws.golden"),
    (sample_snapshot, report.render_json, "report.json.golden"),
])
def test_golden(snapshot, render, golden):
    assert render(build(snapshot())) == (TESTDATA / golden).read_text(encoding="utf-8")


# --- Report ---


def test_json_without_aws():
    text = report.render_json(build(no_aws_snapshot()))
    cluster = json.loads(text)["cluster"]
    assert cluster["aws_identity"] is None
    assert cluster["aws_error"] == "AWS credentials expired"
    for key in ("support", "node_groups", "addons", "insights_refreshed_at"):
        assert cluster[key] is None
    assert "latest_version" not in cluster and "upgrade_policy" not in cluster


def test_json_keeps_special_characters():
    assert report.render_json({"message": "a → b & <c>"}) == '{\n  "message": "a → b & <c>"\n}\n'


@pytest.mark.parametrize(("counts", "expected"), [
    ((1, 1, 1), ("NOT_READY", 2)),
    ((0, 1, 1), ("INCOMPLETE", 3)),
    ((0, 0, 1), ("READY_WITH_WARNINGS", 1)),
    ((0, 0, 0), ("READY", 0)),
])
def test_outcome_precedence(counts, expected):
    assert report.outcome(*counts) == expected


def test_up_to_date():
    snap = sample_snapshot()
    snap.current, snap.target, snap.latest, snap.versions = "1.36", "", "1.36", {}
    result = report.build_report(snap, [])
    assert (result["result"], result["exit_code"]) == ("UP_TO_DATE", 0)
    assert result["checks"] == result["findings"] == result["steps"] == result["downtime"] == []
    text = report.render_terminal(result)
    assert text.endswith("\n✓ UP TO DATE  Already on the latest EKS version (1.36). Nothing to upgrade.\n")
    assert "CHECKS" not in text


def test_failed_sources_leave_facts_out():
    snap = sample_snapshot()
    snap.cluster_name, snap.region = "", ""
    for source in AWS_SOURCES:
        snap.errors[source] = CallError("setup", FileNotFoundError("file does not exist"))
    text = report.render_terminal(build(snap))
    for label in ("Support", "Upgrade policy", "Node groups", "Add-ons", "Insights"):
        assert f"\n{label} " not in text
    assert text.startswith("eks-upgrade-check · context prod · ")
    assert text.splitlines()[-1].startswith("✗ NOT READY  ")


def test_format_time():
    assert report.format_time(datetime(2026, 12, 15, 14, 32, tzinfo=UTC)) == "2026-12-15T14:32:00Z"
    assert report.format_time(datetime(2026, 12, 15, 14, 32, 5, 120000, tzinfo=UTC)) == "2026-12-15T14:32:05.12Z"
    assert report.format_time(datetime.fromisoformat("2026-12-15T09:32:00-05:00")) == "2026-12-15T14:32:00Z"


def test_color(monkeypatch):
    assert "\033[" in report.render_terminal(build(sample_snapshot()), color=True)
    monkeypatch.setattr("sys.stdout.isatty", lambda: True)
    monkeypatch.setenv("TERM", "xterm")
    monkeypatch.delenv("NO_COLOR", raising=False)
    assert report.use_color()
    monkeypatch.setenv("NO_COLOR", "1")
    assert not report.use_color()
    monkeypatch.delenv("NO_COLOR")
    monkeypatch.setattr("sys.stdout.isatty", lambda: False)
    assert not report.use_color()


def finding(level, name, fix="fix it") -> Finding:
    return Finding(level, "Pod", name, "is broken", fix, "https://example.com", namespace="app")


def terminal(snap: Snapshot, results: list[Result]) -> str:
    return report.render_terminal(report.build_report(snap, results))


def test_checks_are_ordered_and_findings_are_below_them():
    results = [
        Result("fine", status=checks.OK, check="A"),
        Result("not used", status=checks.NOT_USED, check="B"),
        Result("not checked: Forbidden (list pods)", status=checks.NOT_CHECKED, check="C"),
        Result("1 warning", [finding(WARN, "d")], WARN, "D"),
        Result("", [finding(WARN, "a"), finding(BLOCK, "z")], check="E"),
        Result("fine too", status=checks.OK, check="F"),
    ]
    checks.finish(results[4])
    text = terminal(make_snapshot(), results)
    assert text.split("CHECKS ")[1].split("UPGRADE STEPS")[0].split("\n", 2)[2] == """\
[✗] E
    ✗ Pod app/z is broken
      → fix it
    ! Pod app/a is broken
      → fix it

[!] D
    ! Pod app/d is broken
      → fix it

[!] C
    Not checked: Forbidden (list pods)

[✓] A                    fine
[✓] F                    fine too
[–] B                    not used

"""
    assert text.endswith("\n✗ NOT READY  1 blocker · 2 warnings · 1 not checked\n")
    assert "https://" not in text


def test_checks_with_the_same_reason_are_grouped():
    text = report.render_terminal(build(no_aws_snapshot()))
    assert """
[!] Not checked: AWS credentials expired
    Version and support, EKS status, Upgrade Insights, Add-ons, Node AMIs,
    Subnets, ENI quota, Fargate

""" in text
    assert text.count("Not checked") == 1
    assert "\nAWS " not in text
    assert text.splitlines()[-1].endswith(" · 8 not checked")


def test_cluster_that_is_not_active():
    snap = sample_snapshot()
    snap.cluster["status"] = "UPDATING"
    result = build(snap)
    assert (result["exit_code"], result["steps"], result["downtime"]) == (2, [], [])
    text = report.render_terminal(result)
    assert "EKS cluster prod has status UPDATING" in text
    for left_out in ("UPGRADE STEPS", "Rollback", "DOWNTIME"):
        assert left_out not in text


def test_hybrid_nodes():
    hybrid = {checks.COMPUTE_TYPE_LABEL: "hybrid"}
    snap = make_snapshot(nodes=[make_node("self")] + [make_node(f"mi-{number}", hybrid) for number in range(3)])
    text = report.render_terminal(build(snap))
    assert "\nOther nodes     1 self-managed · 3 hybrid · 0 on Fargate\n" in text
    assert "Upgrade the 3 hybrid nodes yourself." in text
    assert "Replace the 1 self-managed node yourself" in text
    assert "hybrid_nodes" not in build(sample_snapshot())["cluster"]


def test_section_lines_have_the_same_width():
    text = report.render_terminal(build(sample_snapshot()))
    lines = [line for line in text.splitlines() if line.endswith("─")]
    assert len(lines) == 5
    assert {len(line) for line in lines} == {78}


def test_wrapped_command_can_be_copied():
    command = (
        "aws eks update-nodegroup-version --region eu-west-1 --cluster-name prod --nodegroup-name ng-default "
        "--kubernetes-version 1.35 --release-version 1.35.0-20261205"
    )
    lines = report.wrap_text(f"Run this: {command}", 7, False)
    assert lines[0] == "       Run this:"
    assert all(line.endswith(" \\") for line in lines[1:-1]) and len(lines) > 2
    assert max(len(line) for line in lines) <= 78
    script = "\n".join(lines[1:]).replace("aws eks", "echo aws eks", 1)
    assert subprocess.check_output(["sh", "-c", script], text=True) == command + "\n"
    assert report.wrap_text("kubectl get pods", 2, True) == ["  kubectl get pods"]
    assert report.wrap_text("aws eks list-clusters", 2, True) == ["  \033[36maws eks list-clusters\033[0m"]


def test_steps_note_only_with_commands():
    note = "The commands are for reference, this tool does not run them."
    assert report.render_terminal(build(make_snapshot())).count(note) == 1
    without_aws = make_snapshot(cluster_name="", region="", nodes=[make_node("self")])
    text = report.render_terminal(build(without_aws))
    assert "UPGRADE STEPS" in text and note not in text
    assert note not in report.render_json(report.build_report(make_snapshot(), []))


def test_rollback_text():
    def rollback(snap):
        return report.rollback_text(report.build_report(snap, []))

    start = "Rollback to 1.34 is possible for 7 days. Roll back the nodes first"
    snap = make_snapshot()
    assert rollback(snap) == f"{start}."

    snap.nodes = [make_node("auto", {checks.COMPUTE_TYPE_LABEL: "auto"})]
    assert rollback(snap) == f"{start}; EKS does this itself for Auto Mode nodes."

    snap.nodes, snap.pods = [], [make_pod("app", "fg-1", "ReplicaSet", {checks.FARGATE_PROFILE_LABEL: "x"})]
    assert "Delete the Fargate pods too" in rollback(snap)

    snap.pods, snap.cluster = [], {"status": "ACTIVE", "upgradePolicy": {"supportType": "STANDARD"}}
    snap.versions = {"1.34": {
        "endOfStandardSupportDate": datetime(2026, 12, 2, tzinfo=UTC),
        "endOfExtendedSupportDate": datetime(2027, 12, 2, tzinfo=UTC),
    }}
    assert "upgrade policy to EXTENDED" in rollback(snap)

    snap.versions["1.34"]["endOfExtendedSupportDate"] = datetime(2026, 12, 10, tzinfo=UTC)
    assert rollback(snap) == ""  # EKS supports no rollback to this version

    snap = make_snapshot(cluster_name="", region="", nodes=[make_node("self")])
    assert rollback(snap) == ""  # no control plane step


# --- Upgrade steps ---


def titles(steps: list[dict]) -> list[str]:
    return [step["title"] for step in steps]


def test_steps():
    snap = make_snapshot(
        addons=[
            Addon("vpc-cni", "v1.19.2-eksbuild.1", default="v1.20.1-eksbuild.1", configured=True),
            Addon("kube-proxy", "v1.35.0-eksbuild.1", default="v1.35.0-eksbuild.1"),  # already on the default
            Addon("aws-ebs-csi-driver", "v1.30.0-eksbuild.1", latest="v1.31.0-eksbuild.1"),  # no default
        ],
        self_managed_addons=[SelfManagedAddon("coredns", "v1.11.3-eksbuild.2", default="v1.12.4-eksbuild.1")],
        node_groups=[
            NodeGroup("ng-default", "AL2023_x86_64_STANDARD", "1.34.2-20261101", target_release="1.35.0-20261205"),
            NodeGroup("ng-custom", "CUSTOM"),
            NodeGroup("ng-win", "WINDOWS_CORE_2022_x86_64"),
        ],
        karpenter=Karpenter(
            "kube-system", "karpenter", "1.9.0", [NodePool("gpu")],
            [NodeClass("default", ["al2023@latest"]), NodeClass("gpu", ["ami-0123"])],
        ),
        deployments=[
            make_deployment("shop", "api", 3, selector={GROUP: "ng-default"}),
            make_deployment("batch", "report-worker", 2, selector={GROUP: "ng-default"}),
            make_deployment("ml", "trainer", 2, selector={checks.NODEPOOL_LABEL: "gpu"}),
        ],
        nodes=[make_node("self-1"), make_node("self-2"), make_node("managed", {GROUP: "ng-default"})],
        pods=[make_pod("app", "fg", "ReplicaSet", {checks.FARGATE_PROFILE_LABEL: "default"})],
    )
    findings = [Finding(level, "", "", "", "", "") for level in (BLOCK, BLOCK, WARN)]
    steps = report.build_steps(snap, [Result("", findings)])
    assert titles(steps) == [
        "Fix the 2 blockers",
        "Upgrade the control plane to 1.35",
        "Update the managed add-ons",
        "Update the managed node groups",
        "Karpenter nodes are replaced by drift after step 2 (EC2NodeClass default uses al2023@latest)",
        "Replace the 2 self-managed nodes yourself (new AMI in their launch template)",
        "Restart the 1 Fargate pod after step 2; they keep their kubelet version until recreated",
    ]
    assert steps[1]["items"] == [
        {"command": "aws eks update-cluster-version --region eu-west-1 --name prod --kubernetes-version 1.35"}
    ]
    vpc_cni, ebs = steps[2]["items"]
    assert vpc_cni == {
        "name": "vpc-cni", "from": "v1.19.2-eksbuild.1", "to": "v1.20.1-eksbuild.1",
        "command": "aws eks update-addon --region eu-west-1 --cluster-name prod --addon-name vpc-cni "
        "--addon-version v1.20.1-eksbuild.1",
    }
    assert ebs["to"] == "v1.31.0-eksbuild.1"
    assert steps[2]["notes"] == [
        "vpc-cni has custom configuration, check it against the new version: "
        "aws eks describe-addon-configuration --region eu-west-1 --addon-name vpc-cni --addon-version v1.20.1-eksbuild.1",
        "Self-managed coredns: set the image tag to v1.12.4-eksbuild.1 yourself.",
    ]
    assert [item["command"] for item in steps[3]["items"]] == [
        "aws eks update-nodegroup-version --region eu-west-1 --cluster-name prod --nodegroup-name ng-default "
        "--kubernetes-version 1.35 --release-version 1.35.0-20261205"
    ]
    assert steps[3]["notes"] == [
        "ng-custom: update the AMI in the launch template yourself.",
        "ng-win: check the WINDOWS_CORE_2022_x86_64 release for 1.35 yourself.",
        "Pinned to ng-default (fine for this in-place update; change them before moving to a new node group): "
        "batch/report-worker, shop/api",
    ]
    assert steps[4]["notes"] == [
        "Update amiSelectorTerms in EC2NodeClass gpu for 1.35; drift then replaces its nodes.",
        "Pinned to NodePool gpu (fine for drift; change them before moving to a new NodePool): ml/trainer",
    ]


def test_steps_without_aws():
    snap = make_snapshot(
        cluster_name="", region="",
        addons=[Addon("vpc-cni", "v1", default="v2")],  # ignored: the source failed
        nodes=[make_node("self")],
        pods=[make_pod("app", "fg", "ReplicaSet", {checks.FARGATE_PROFILE_LABEL: "x"})],
        errors={source: AWSUnavailable("no AWS") for source in AWS_SOURCES},
    )
    assert titles(report.build_steps(snap, [])) == [
        "Replace the 1 self-managed node yourself (new AMI in their launch template)",
        "Restart the 1 Fargate pod after the control plane upgrade; they keep their kubelet version until recreated",
    ]


def test_no_step_for_current_addons():
    snap = make_snapshot(addons=[Addon("vpc-cni", "v2", default="v2")])
    assert titles(report.build_steps(snap, [])) == ["Upgrade the control plane to 1.35"]


@pytest.mark.parametrize(("current", "target", "expected"), [
    ("v1.19.2-eksbuild.1", "v1.20.1-eksbuild.1", True),
    ("v1.20.1-eksbuild.1", "v1.20.1-eksbuild.3", True),
    ("v1.20.1-eksbuild.1", "v1.20.1-eksbuild.1", False),
    ("v1.20.4-eksbuild.1", "v1.20.1-eksbuild.1", False),  # newer than the default
    ("v1.20.1", "v1.20.1-eksbuild.1", False),
    ("latest", "v1.20.1-eksbuild.1", True),
    ("v1.20.1-eksbuild.1", "", False),
    ("v1.9.0-eksbuild.9", "v1.10.0-eksbuild.10", True),
    ("v1.10.0-eksbuild.9", "v1.10.0-eksbuild.10", True),
])
def test_needs_update(current, target, expected):
    assert report.needs_update(current, target) is expected


def test_node_group_step_without_ami_release():
    snap = make_snapshot(
        node_groups=[NodeGroup("ng", "AL2023_x86_64_STANDARD", "1.34.2-20261101")],
        errors={"amis": ValueError("denied")},
    )
    steps = report.build_steps(snap, [])
    assert titles(steps) == ["Upgrade the control plane to 1.35", "Update the managed node groups"]
    assert len(steps[1]["notes"]) == 1
    assert steps[1]["items"] == [{
        "name": "ng", "from": "1.34.2-20261101", "to": "latest AMI for 1.35",
        "command": "aws eks update-nodegroup-version --region eu-west-1 --cluster-name prod --nodegroup-name ng "
        "--kubernetes-version 1.35",
    }]


def test_auto_mode():
    web = {"app": "web"}
    snap = make_snapshot(
        nodes=[make_node("auto", {checks.COMPUTE_TYPE_LABEL: "auto"})],
        deployments=[make_deployment("app", "web", 1, web)],
        pdbs=[make_pdb("app", "web", 0, 1, 0, web)],
    )
    assert titles(report.build_steps(snap, [])) == [
        "Upgrade the control plane to 1.35", "EKS Auto Mode replaces its 1 node after step 1"
    ]
    assert len(report.build_downtime(snap)) == 1  # the PDB does not prevent the replacement


def test_al2_node_group_gets_no_update_command():
    snap = make_snapshot(node_groups=[NodeGroup("old", "AL2_x86_64", target_release_missing=True)])
    step = report.node_groups_step(snap)
    assert "items" not in step
    assert step["notes"] == ["old: move to a new node group with AL2023 or Bottlerocket (see CHECKS)."]


def test_karpenter_step_with_al2():
    snap = make_snapshot(karpenter=Karpenter(
        "kube-system", "karpenter", "1.9.0", node_classes=[NodeClass("old", ["al2@latest"])]
    ))
    steps = report.build_steps(snap, [])
    assert len(steps) == 2
    assert steps[1]["notes"] == ["Update amiSelectorTerms in EC2NodeClass old for 1.35; drift then replaces its nodes."]


# --- Downtime ---


def test_downtime():
    web = {"app": "web"}
    snap = make_snapshot(
        deployments=[
            make_deployment("app", "crashing", 1, available=0),  # already down
            make_deployment("app", "solo", 1, {"app": "solo"}),
            make_deployment("app", "default-replicas", None),
            make_deployment("app", "web", 1, web),  # covered by a blocking PDB
            make_deployment("app", "many", 3),
            make_deployment("app", "scaled-down", 0),
        ],
        stateful_sets=[make_deployment("data", "db", 1)],
        pdbs=[make_pdb("app", "web", 0, 1, 0, web)],
    )
    assert report.build_downtime(snap) == [
        {"resource": "Deployment app/default-replicas", "reason": "1 replica"},
        {"resource": "Deployment app/solo", "reason": "1 replica"},
        {"resource": "StatefulSet data/db", "reason": "1 replica"},
    ]


def test_downtime_with_always_allow():
    web = {"app": "web"}
    snap = make_snapshot(
        deployments=[make_deployment("app", "web", 1, web)], pdbs=[make_pdb("app", "web", 0, 1, 0, web)]
    )
    snap.pdbs[0]["spec"]["unhealthyPodEvictionPolicy"] = "AlwaysAllow"
    assert report.build_downtime(snap) == []  # the healthy pod is still protected
    snap.pdbs[0]["status"]["currentHealthy"] = 0
    assert report.build_downtime(snap) == [{"resource": "Deployment app/web", "reason": "1 replica"}]


# --- Command line ---


def run_main(monkeypatch, *args) -> int:
    """Run main() and return the exit code, also when argparse exits by itself."""
    monkeypatch.setattr("sys.argv", ["eks-upgrade-check", *args])
    try:
        return cli.main()
    except SystemExit as err:
        return err.code


@pytest.mark.parametrize("args", [
    ["scan", "--no-such-flag"],
    ["scan", "extra"],
    ["scan", "--context"],
    ["scan", "--timeout", "soon"],
    ["scan", "--timeout", "300"],
    ["scan", "--timeout", "0"],
    ["scan", "--timeout", "0s"],
    ["scan", "--timeout=-5s"],
    ["scan", "-o", "yaml"],
    ["scan", "--target-version", "1.3x"],
    ["scan", "--target-version", "1.30.0"],
    ["no-such-command"],
])
def test_invalid_input_exits_with_3(monkeypatch, capsys, args):
    assert run_main(monkeypatch, *args) == 3
    output = capsys.readouterr()
    assert output.out == ""
    assert output.err.startswith("error: ") and output.err.count("\n") == 1


def test_unknown_context(monkeypatch, capsys, tmp_path):
    monkeypatch.setenv("KUBECONFIG", str(tmp_path / "missing"))
    assert run_main(monkeypatch, "scan", "--context", "nope") == 3
    assert capsys.readouterr().err == 'error: context "nope" not found in kubeconfig\n'
    assert run_main(monkeypatch, "scan") == 3
    assert capsys.readouterr().err == "error: no current context in the kubeconfig\n"


@pytest.mark.parametrize("output", ["terminal", "json"])
def test_scan_returns_the_exit_code_of_the_report(monkeypatch, capsys, output):
    seen = []

    def fake_collect(*args):
        seen.append(args)
        return sample_snapshot()

    monkeypatch.setattr(cli, "collect", fake_collect)
    args = ["scan", "--context", "prod", "--target-version", "1.35", "--timeout", "30s", "-o", output]
    assert run_main(monkeypatch, *args) == 2
    assert seen == [("prod", "1.35", "", "", 30)]
    golden = "terminal.golden" if output == "terminal" else "report.json.golden"
    assert capsys.readouterr().out == (TESTDATA / golden).read_text(encoding="utf-8")


@pytest.mark.parametrize("error", [ScanError("cannot reach the cluster"), KeyError("bug")])
def test_failed_scan_exits_with_3(monkeypatch, capsys, error):
    def failing_collect(*args):
        raise error

    monkeypatch.setattr(cli, "collect", failing_collect)
    assert run_main(monkeypatch, "scan") == 3
    output = capsys.readouterr()
    assert output.out == ""
    assert output.err in ("error: cannot reach the cluster\n", "error: unexpected error\n")


def test_version_and_help(monkeypatch, capsys):
    assert run_main(monkeypatch, "version") == 0
    assert capsys.readouterr().out.startswith("eks-upgrade-check ")
    assert run_main(monkeypatch) == 0
    assert "scan" in capsys.readouterr().out


def test_parse_duration():
    assert cli.parse_duration("5m") == 300
    assert cli.parse_duration("30s") == 30
    assert cli.parse_duration("1h30m") == 5400
    assert cli.parse_duration("1.5m") == 90
    assert cli.parse_duration("500ms") == 0.5
