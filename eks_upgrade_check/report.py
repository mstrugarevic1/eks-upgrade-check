"""Builds the upgrade steps, the downtime list and the report, and prints the report.

The report is a plain dict with the same shape as the JSON output. The terminal output
is made from the same dict.
"""

import json
import os
import re
import sys
from datetime import UTC, datetime

from eks_upgrade_check.checks import (
    BLOCK,
    NODEGROUP_LABEL,
    NODEPOOL_LABEL,
    NOT_CHECKED,
    NOT_USED,
    OK,
    WARN,
    Result,
    al2_node_group,
    auto_mode_nodes,
    az_count,
    blocked_by_pdb,
    cluster_active,
    day,
    fargate_pods,
    has_al2_ami,
    hybrid_nodes,
    labels_of,
    no_al2_ami,
    node_pins,
    only_auto_mode,
    pinned_ami,
    plural,
    self_managed,
    version_tag,
    workloads,
)
from eks_upgrade_check.collect import AMI_PARAMETERS, NodeGroup, Snapshot, parse_semver

UP_TO_DATE = "UP_TO_DATE"  # already on the latest EKS version; nothing was checked

WIDTH = 78  # section lines and wrapped text
FACT_WIDTH = 16  # CLUSTER labels
CHECK_WIDTH = 21  # CHECKS names

COLORS = {"bold": "1", "red": "31;1", "yellow": "33", "cyan": "36", "green": "32", "gray": "90"}
# Icon and color per check status, in the order in which the checks are printed.
STATUS_ICONS = {
    BLOCK: ("✗", "red"),
    WARN: ("!", "yellow"),
    NOT_CHECKED: ("!", "yellow"),
    OK: ("✓", "green"),
    NOT_USED: ("–", "gray"),
}
RESULT_ICONS = {
    "NOT_READY": ("✗", "red"),
    "INCOMPLETE": ("!", "cyan"),
    "READY_WITH_WARNINGS": ("!", "yellow"),
    "READY": ("✓", "green"),
    UP_TO_DATE: ("✓", "green"),
}

# Step titles that the rollback line looks for.
CONTROL_PLANE_TITLE = "Upgrade the control plane to"
AUTO_MODE_TITLE = "EKS Auto Mode replaces its"

STEPS_NOTE = (
    "The commands are for reference, this tool does not run them. If you manage the cluster with Terraform, "
    "Ansible or eksctl, make the changes there."
)

# A command at the end of a text: the whole text, or after ": ".
COMMAND = re.compile(r"(?:^|: )((?:aws eks|kubectl) .*)$")


# --- Upgrade steps ---


def make_step(title: str, items: list[dict] | None = None, notes: list[str] | None = None) -> dict:
    """Return a step; empty items and notes are left out of the JSON."""
    return without_empty({"title": title, "items": items, "notes": notes})


def make_item(name: str, current: str, target: str, command: str) -> dict:
    return without_empty({"name": name, "from": current, "to": target, "command": command})


def without_empty(fields: dict) -> dict:
    return {key: value for key, value in fields.items() if value}


def build_steps(snap: Snapshot, results: list[Result]) -> list[dict]:
    """Return the steps that apply, in order.

    Steps that need data that could not be read are left out.
    """
    steps = []
    blockers = 0
    for result in results:
        blockers += len([finding for finding in result.findings if finding.level == BLOCK])
    if blockers:
        steps.append(make_step(f"Fix the {plural(blockers, 'blocker')}"))

    after = "after the control plane upgrade"
    if snap.cluster_name and snap.region:
        steps.append(control_plane_step(snap))
        after = f"after step {len(steps)}"

    for step in (
        addons_step(snap),
        node_groups_step(snap),
        karpenter_step(snap, after),
        auto_mode_step(snap, after),
        self_managed_nodes_step(snap),
        hybrid_nodes_step(snap),
        fargate_step(snap, after),
    ):
        if step:
            steps.append(step)
    return steps


def control_plane_step(snap: Snapshot) -> dict:
    command = (
        f"aws eks update-cluster-version --region {snap.region} --name {snap.cluster_name} "
        f"--kubernetes-version {snap.target}"
    )
    return make_step(f"{CONTROL_PLANE_TITLE} {snap.target}", [{"command": command}])


def addons_step(snap: Snapshot) -> dict | None:
    if snap.failed("addons"):
        return None
    items, notes = [], []
    for addon in snap.addons:
        target = addon.default or addon.latest
        if not needs_update(addon.version, target):
            continue
        items.append(make_item(
            addon.name, addon.version, target,
            f"aws eks update-addon --region {snap.region} --cluster-name {snap.cluster_name} "
            f"--addon-name {addon.name} --addon-version {target}",
        ))
        if addon.configured:
            notes.append(
                f"{addon.name} has custom configuration, check it against the new version: "
                f"aws eks describe-addon-configuration --region {snap.region} --addon-name {addon.name} --addon-version {target}"
            )
    for addon in snap.self_managed_addons:
        if needs_update(addon.tag, addon.default):
            notes.append(f"Self-managed {addon.name}: set the image tag to {addon.default} yourself.")
    if items:
        return make_step("Update the managed add-ons", items, notes)
    if notes:
        return make_step("Update the self-managed add-ons", items, notes)
    return None


def needs_update(current: str, target: str) -> bool:
    """Tell whether to move an add-on to target. It never suggests a downgrade."""
    if not target:
        return False
    current_version, target_version = parse_semver(current), parse_semver(target)
    if not current_version or not target_version:
        return current != target
    return current_version < target_version


def node_groups_step(snap: Snapshot) -> dict | None:
    if snap.failed("nodegroups") or not snap.node_groups:
        return None
    items, notes = [], []
    for group in snap.node_groups:
        if group.ami_type == "CUSTOM":
            notes.append(f"{group.name}: update the AMI in the launch template yourself.")
        elif al2_node_group(group) and not has_al2_ami(snap.target):
            notes.append(f"{group.name}: move to a new node group with AL2023 or Bottlerocket (see CHECKS).")
        elif group.ami_type not in AMI_PARAMETERS:
            notes.append(f"{group.name}: check the {group.ami_type} release for {snap.target} yourself.")
        elif group.target_release_missing:
            notes.append(f"{group.name}: no {group.ami_type} release for {snap.target} yet (see CHECKS).")
        else:
            items.append(node_group_item(snap, group))
            if not group.target_release:
                notes.append(
                    f"{group.name}: AMI release not checked (see CHECKS); "
                    "without --release-version EKS uses the latest one."
                )
    for group in snap.node_groups:
        names = pinned_workloads(snap, NODEGROUP_LABEL, group.name)
        if names:
            notes.append(
                f"Pinned to {group.name} (fine for this in-place update; change them before moving to a new "
                f"node group): {', '.join(names)}"
            )
    return make_step("Update the managed node groups", items, notes)


def node_group_item(snap: Snapshot, group: NodeGroup) -> dict:
    command = (
        f"aws eks update-nodegroup-version --region {snap.region} --cluster-name {snap.cluster_name} "
        f"--nodegroup-name {group.name} --kubernetes-version {snap.target}"
    )
    if not group.target_release:  # the AMI release could not be read
        return make_item(group.name, group.release_version, f"latest AMI for {snap.target}", command)
    command += f" --release-version {group.target_release}"
    return make_item(group.name, group.release_version, group.target_release, command)


def karpenter_step(snap: Snapshot, after: str) -> dict | None:
    if snap.failed("deployments", "karpenter") or not snap.karpenter or not snap.karpenter.node_classes:
        return None
    latest, notes = [], []
    for node_class in snap.karpenter.node_classes:
        if pinned_ami(node_class) or no_al2_ami(node_class, snap.target):
            notes.append(
                f"Update amiSelectorTerms in EC2NodeClass {node_class.name} for {snap.target}; "
                "drift then replaces its nodes."
            )
        else:
            latest.append(f"EC2NodeClass {node_class.name} uses {', '.join(node_class.ami_terms)}")
    title = f"Karpenter nodes are replaced by drift {after}"
    if latest:
        title += f" ({'; '.join(latest)})"
    for pool in snap.karpenter.node_pools:
        names = pinned_workloads(snap, NODEPOOL_LABEL, pool.name)
        if names:
            notes.append(
                f"Pinned to NodePool {pool.name} (fine for drift; change them before moving to a new NodePool): "
                f"{', '.join(names)}"
            )
    return make_step(title, notes=notes)


def auto_mode_step(snap: Snapshot, after: str) -> dict | None:
    count = auto_mode_nodes(snap)
    if not count:
        return None
    return make_step(f"{AUTO_MODE_TITLE} {plural(count, 'node')} {after}")


def self_managed_nodes_step(snap: Snapshot) -> dict | None:
    count = count_self_managed(snap)
    if not count:
        return None
    nodes = plural(count, "self-managed node")
    return make_step(f"Replace the {nodes} yourself (new AMI in their launch template)")


def hybrid_nodes_step(snap: Snapshot) -> dict | None:
    count = hybrid_nodes(snap)
    return make_step(f"Upgrade the {plural(count, 'hybrid node')} yourself") if count else None


def fargate_step(snap: Snapshot, after: str) -> dict | None:
    count = fargate_pods(snap)
    if not count:
        return None
    pods = plural(count, "Fargate pod")
    return make_step(f"Restart the {pods} {after}; they keep their kubelet version until recreated")


def count_self_managed(snap: Snapshot) -> int:
    return len([node for node in snap.nodes if self_managed(node)])


def pinned_workloads(snap: Snapshot, label: str, value: str) -> list[str]:
    """Return the workloads whose pods require the node label label=value."""
    names = []
    for workload in workloads(snap):
        if value in node_pins(workload.pod_spec, label):
            names.append(f"{workload.namespace}/{workload.name}")
    return sorted(names)


# --- Downtime ---


def build_downtime(snap: Snapshot) -> list[dict]:
    """List the single-replica workloads that go down while their node is replaced.

    Workloads that are already down are left out, and so are workloads covered by a
    blocking PDB, unless EKS Auto Mode replaces the nodes: it does so despite PDBs.
    """
    downtime = []
    ignore_pdbs = only_auto_mode(snap)
    for workload in workloads(snap):
        if workload.replicas != 1 or workload.available == 0:
            continue
        if not ignore_pdbs and blocked_by_pdb(snap, workload.namespace, workload.labels):
            continue
        resource = f"{workload.kind} {workload.namespace}/{workload.name}"
        downtime.append({"resource": resource, "reason": "1 replica"})
    return sorted(downtime, key=lambda entry: entry["resource"])


# --- Report ---


def build_report(snap: Snapshot, results: list[Result]) -> dict:
    """Build the report. results is empty when there is nothing to upgrade."""
    checks, findings = [], []
    upgradable = snap.target and cluster_active(snap)  # EKS rejects an update in any other status
    for result in results:
        checks.append({"name": result.check, "status": result.status, "summary": result.summary})
        for finding in result.findings:
            findings.append({
                "check": result.check,
                "level": finding.level,
                "resource": finding.resource,
                "message": finding.message,
                "fix": finding.fix,
                "docs": finding.docs,
                "details": finding.details,
            })
    report = {
        "scanned_at": format_time(snap.scanned_at),
        "context": snap.context,
        "cluster": cluster_facts(snap),
        "checks": checks,
        "findings": findings,
        "steps": build_steps(snap, results) if upgradable else [],
        "downtime": build_downtime(snap) if upgradable else [],
    }
    if snap.target:
        report["result"], report["exit_code"] = outcome(
            count_findings(report, BLOCK), count_not_checked(report), count_findings(report, WARN)
        )
    else:
        report["result"], report["exit_code"] = UP_TO_DATE, 0
    return report


def count_findings(report: dict, level: str) -> int:
    return len([finding for finding in report["findings"] if finding["level"] == level])


def count_not_checked(report: dict) -> int:
    return len([check for check in report["checks"] if check["status"] == NOT_CHECKED])


def outcome(blockers: int, not_checked: int, warnings: int) -> tuple[str, int]:
    """Return the result and the exit code; the first match wins."""
    if blockers:
        return "NOT_READY", 2
    if not_checked:
        return "INCOMPLETE", 3
    if warnings:
        return "READY_WITH_WARNINGS", 1
    return "READY", 0


def format_time(moment: datetime) -> str:
    """Format as 2026-12-15T14:32:00Z, without trailing zeros in the fraction."""
    text = moment.astimezone(UTC).replace(tzinfo=None).isoformat()
    if "." in text:
        text = text.rstrip("0")
    return text + "Z"


def cluster_facts(snap: Snapshot) -> dict:
    """Return the facts about the cluster.

    A fact that could not be read is null, or left out if it is plain text. hybrid_nodes is left
    out when there are none.
    """
    facts = {
        "aws_identity": snap.aws_identity,
        "aws_error": snap.aws_error,
        "name": snap.cluster_name,
        "region": snap.region,
        "current_version": snap.current,
        "target_version": snap.target,
        "latest_version": snap.latest,
        "support": support_facts(snap),
        "upgrade_policy": ((snap.cluster or {}).get("upgradePolicy") or {}).get("supportType"),
        "node_groups": node_group_facts(snap),
        "karpenter": karpenter_facts(snap),
        "self_managed_nodes": None if snap.failed("nodes") else count_self_managed(snap),
        "hybrid_nodes": hybrid_nodes(snap),
        "fargate_pods": None if snap.failed("pods") else fargate_pods(snap),
        "addons": addon_facts(snap),
        "insights_refreshed_at": insights_refreshed_at(snap),
    }
    if snap.failed("eks-cluster"):
        facts["upgrade_policy"] = None
    for key in ("aws_error", "name", "region", "target_version", "latest_version", "upgrade_policy", "hybrid_nodes"):
        if not facts[key]:
            del facts[key]
    return facts


def support_facts(snap: Snapshot) -> dict | None:
    info = snap.versions.get(snap.current, {})
    standard_end = info.get("endOfStandardSupportDate")
    extended_end = info.get("endOfExtendedSupportDate")
    if snap.failed("eks-versions") or not standard_end:
        return None
    status = "STANDARD"
    if extended_end and snap.scanned_at > extended_end:
        status = "UNSUPPORTED"
    elif snap.scanned_at > standard_end:
        status = "EXTENDED"
    facts = {"status": status, "standard_support_end": day(standard_end)}
    if extended_end:
        facts["extended_support_end"] = day(extended_end)
    return facts


def node_group_facts(snap: Snapshot) -> list[dict] | None:
    if snap.failed("nodegroups", "nodes"):
        return None
    groups = []
    for group in snap.node_groups:
        nodes = [node for node in snap.nodes if labels_of(node).get(NODEGROUP_LABEL) == group.name]
        groups.append({
            "name": group.name,
            "nodes": len(nodes),
            "ami_type": group.ami_type,
            "release_version": group.release_version,
            "availability_zones": az_count(snap, group),
        })
    return groups


def karpenter_facts(snap: Snapshot) -> dict | None:
    if snap.failed("deployments", "karpenter"):
        return None
    karpenter = snap.karpenter
    if not karpenter:
        return {"installed": False}
    selectors = {}
    for node_class in sorted(karpenter.node_classes, key=lambda item: item.name):
        selectors[node_class.name] = node_class.ami_terms or None
    return without_empty({
        "installed": True,
        "version": version_tag(karpenter.tag),
        "node_pools": [pool.name for pool in karpenter.node_pools],
        "ec2_node_classes": [node_class.name for node_class in karpenter.node_classes],
        "ami_selectors": selectors,
    })


def addon_facts(snap: Snapshot) -> list[dict] | None:
    if snap.failed("addons") or not snap.target:
        return None
    addons = [{"name": addon.name, "version": addon.version, "managed": True} for addon in snap.addons]
    for addon in snap.self_managed_addons:
        addons.append({"name": addon.name, "version": addon.tag, "managed": False})
    return addons


def insights_refreshed_at(snap: Snapshot) -> str | None:
    times = [insight.last_refresh for insight in snap.insights if insight.last_refresh]
    if snap.failed("insights") or not times:
        return None
    return format_time(max(times))


# --- JSON output ---


def render_json(report: dict) -> str:
    return json.dumps(report, indent=2, ensure_ascii=False) + "\n"


# --- Terminal output ---


def use_color() -> bool:
    return sys.stdout.isatty() and not os.environ.get("NO_COLOR") and os.environ.get("TERM") != "dumb"


def paint(text: str, style: str, color: bool) -> str:
    return f"\033[{COLORS[style]}m{text}\033[0m" if color else text


def render_terminal(report: dict, color: bool = False) -> str:
    cluster = report["cluster"]
    head = ["eks-upgrade-check"]
    if cluster.get("name"):
        head += [cluster["name"], cluster.get("region", "")]
    head += [f"context {report['context']}", minute(report["scanned_at"])]

    lines = [paint(" · ".join(head), "bold", color)]
    lines += section("CLUSTER", color) + cluster_lines(cluster)
    if report["result"] != UP_TO_DATE:
        lines += section("CHECKS", color) + check_lines(report, color)
        lines += step_lines(report, color)
        lines += downtime_lines(report["downtime"], color)
    lines += section("RESULT", color) + [result_line(report, color)]
    return "\n".join(lines) + "\n"


def section(title: str, color: bool) -> list[str]:
    line = "─" * (WIDTH - len(title) - 1)
    return ["", f"{paint(title, 'bold', color)} {paint(line, 'gray', color)}", ""]


def minute(timestamp: str) -> str:
    """Shorten 2026-12-15T14:32:00Z to 2026-12-15 14:32 UTC."""
    return f"{timestamp[:10]} {timestamp[11:16]} UTC"


def fact(label: str, *lines: str) -> list[str]:
    """Return "label  value"; more lines are aligned below the first value."""
    result = []
    for line in lines:
        result.append(f"{label:<{FACT_WIDTH}}{line}")
        label = ""
    return result


def cluster_lines(cluster: dict) -> list[str]:
    lines = []
    if cluster["aws_identity"]:
        lines += fact("AWS identity", cluster["aws_identity"]["arn"])

    version = cluster["current_version"]
    if cluster.get("target_version"):
        version += f" → {cluster['target_version']}"
    if cluster.get("latest_version"):
        version += f" (latest on EKS: {cluster['latest_version']})"
    lines += fact("Version", version)

    if cluster["support"]:
        lines += fact("Support", support_text(cluster["support"]))
    if cluster.get("upgrade_policy"):
        lines += fact("Upgrade policy", cluster["upgrade_policy"])
    if cluster["node_groups"] is not None:
        lines += fact("Node groups", *node_group_lines(cluster["node_groups"]))
    if cluster["karpenter"]:
        lines += fact("Karpenter", karpenter_text(cluster["karpenter"]))
    if cluster["self_managed_nodes"] is not None and cluster["fargate_pods"] is not None:
        nodes = [f"{cluster['self_managed_nodes']} self-managed", f"{cluster['fargate_pods']} on Fargate"]
        if cluster.get("hybrid_nodes"):
            nodes.insert(1, f"{cluster['hybrid_nodes']} hybrid")
        lines += fact("Other nodes", " · ".join(nodes))
    if cluster["addons"] is not None:
        lines += fact("Add-ons", *addon_lines(cluster["addons"]))
    if cluster["insights_refreshed_at"]:
        lines += fact("Insights", f"last refreshed {minute(cluster['insights_refreshed_at'])}")
    return lines


def support_text(support: dict) -> str:
    extended_end = support.get("extended_support_end", "")
    if support["status"] == "EXTENDED":
        return f"extended since {support['standard_support_end']}, ends {extended_end} (extra cost)"
    if support["status"] == "UNSUPPORTED":
        return f"extended support ended {extended_end}"
    return f"standard until {support['standard_support_end']}"


def node_group_lines(groups: list[dict]) -> list[str]:
    if not groups:
        return ["none"]
    width = max(len(group["name"]) for group in groups)
    lines = []
    for group in groups:
        nodes = plural(group["nodes"], "node")
        line = f"{group['name']:<{width}}  {nodes}  {group['ami_type']} {group['release_version']}"
        if group["availability_zones"]:
            line += f"  {group['availability_zones']} AZs"
        lines.append(line)
    return lines


def karpenter_text(karpenter: dict) -> str:
    if not karpenter["installed"]:
        return "not installed"
    parts = [karpenter.get("version", "")]
    if "node_pools" in karpenter:
        parts.append(f"NodePool {', '.join(karpenter['node_pools'])}")
    if "ec2_node_classes" in karpenter:
        classes = []
        for name in karpenter["ec2_node_classes"]:
            classes.append(f"{name} ({', '.join(karpenter['ami_selectors'][name] or [])})")
        parts.append(f"EC2NodeClass {', '.join(classes)}")
    return " · ".join(parts)


def addon_lines(addons: list[dict]) -> list[str]:
    if not addons:
        return ["none"]
    items = []
    for addon in addons:
        suffix = "" if addon["managed"] else " (self-managed)"
        items.append(f"{addon['name']} {addon['version']}{suffix}")
    return wrap(items, " · ", WIDTH - FACT_WIDTH)


def wrap(items: list[str], separator: str, width: int) -> list[str]:
    """Join items into lines of at most width characters; an item is never split."""
    lines = [items[0]]
    for item in items[1:]:
        longer = lines[-1] + separator + item
        if len(longer) <= width:
            lines[-1] = longer
        else:
            lines.append(item)
    return lines


def wrap_text(text: str, indent: int, color: bool) -> list[str]:
    """Wrap text and indent it. A command at the end gets its own lines."""
    width = WIDTH - indent
    lines = []
    match = COMMAND.search(text)
    prose = text[: match.start(1)] if match else text
    if prose.strip():
        lines += wrap(prose.split(), " ", width)
    if match:
        lines += command_lines(match[1], width, color)
    return [" " * indent + line for line in lines]


def command_lines(command: str, width: int, color: bool) -> list[str]:
    """Split a long command before its options, so that it can be copied and run."""
    first, *options = command.split(" --")
    lines = wrap([first, *[f"--{option}" for option in options]], " ", width - 4)  # room for the indent and " \\"
    lines = [lines[0], *[f"  {line}" for line in lines[1:]]]
    lines = [f"{line} \\" for line in lines[:-1]] + lines[-1:]
    if command.startswith("aws "):
        lines = [paint(line, "cyan", color) for line in lines]
    return lines


def with_marker(marker: str, lines: list[str], indent: int) -> list[str]:
    """Put a marker, such as "→", in the indent of the first line."""
    return [f"{' ' * indent}{marker} {lines[0].lstrip(' ')}", *lines[1:]]


def check_lines(report: dict, color: bool) -> list[str]:
    """Print the checks with a problem first, each with its findings, then one line per other check.

    Checks that were not run for the same reason are printed together.
    """
    statuses = list(STATUS_ICONS)
    not_checked = {}  # summary -> check names
    for check in report["checks"]:
        if check["status"] == NOT_CHECKED:
            not_checked.setdefault(check["summary"], []).append(check["name"])
    lines = []
    for check in sorted(report["checks"], key=lambda check: statuses.index(check["status"])):
        status, name = check["status"], check["name"]
        icon, style = STATUS_ICONS[status]
        if status == OK:
            lines.append(f"{paint(f'[{icon}]', style, color)} {name:<{CHECK_WIDTH}}{paint(check['summary'], 'gray', color)}")
            continue
        if status == NOT_USED:
            lines.append(paint(f"[{icon}] {name:<{CHECK_WIDTH}}{check['summary']}", style, color))
            continue
        same_reason = not_checked.get(check["summary"], []) if status == NOT_CHECKED else []
        if len(same_reason) > 1:
            if name == same_reason[0]:
                title = wrap_text("N" + check["summary"].removeprefix("n"), 4, color)
                title = [f"    {paint(line.strip(), 'bold', color)}" for line in title]
                lines += with_marker(paint(f"[{icon}]", style, color), title, 0)
                names = [f"{item}," for item in same_reason[:-1]] + same_reason[-1:]
                lines += [f"    {line}" for line in wrap(names, " ", WIDTH - 4)] + [""]
            continue
        lines.append(f"{paint(f'[{icon}]', style, color)} {paint(name, 'bold', color)}")
        if status == NOT_CHECKED:
            lines += wrap_text("N" + check["summary"].removeprefix("n"), 4, color)
        for finding in report["findings"]:
            if finding["check"] == name:
                lines += finding_lines(finding, color)
        lines.append("")
    return lines if lines[-1] else lines[:-1]


def finding_lines(finding: dict, color: bool) -> list[str]:
    icon, style = STATUS_ICONS[finding["level"]]
    problem = wrap_text(f"{finding['resource']} {finding['message']}", 6, color)
    lines = with_marker(paint(icon, style, color), problem, 4)
    lines += [f"      {detail}" for detail in finding["details"]]
    if finding["fix"].strip():
        lines += with_marker("→", wrap_text(finding["fix"], 8, color), 6)
    return lines


def step_lines(report: dict, color: bool) -> list[str]:
    if not report["steps"]:
        return []
    lines = section("UPGRADE STEPS", color)
    if any("items" in step for step in report["steps"]):  # every item has a command
        lines += [*wrap_text(STEPS_NOTE, 0, color), ""]
    for number, step in enumerate(report["steps"], start=1):
        items, notes = step.get("items", []), step.get("notes", [])
        end = ":" if items or notes else "."
        lines += with_marker(f"{number}.", wrap_text(step["title"] + end, 3, color), 0)
        width = max((len(item.get("name", "")) for item in items), default=0)
        for item in items:
            if "name" in item:
                lines.append(f"     {item['name']:<{width}}  {item.get('from', '')} → {item['to']}")
                lines += wrap_text(item["command"], 7, color)
            else:
                lines += wrap_text(item["command"], 5, color)
        for note in notes:
            lines += wrap_text(note, 3, color)
        lines.append("")
    rollback = rollback_text(report)
    return lines + wrap_text(rollback, 0, color) if rollback else lines[:-1]


def rollback_text(report: dict) -> str:
    """Tell how long the control plane can be rolled back, or "" when it can't or is not upgraded.

    Conditions: https://docs.aws.amazon.com/eks/latest/userguide/rollback-cluster.html
    """
    cluster = report["cluster"]
    titles = [step["title"] for step in report["steps"]]
    support = (cluster["support"] or {}).get("status")
    if not any(title.startswith(CONTROL_PLANE_TITLE) for title in titles) or support == "UNSUPPORTED":
        return ""
    text = f"Rollback to {cluster['current_version']} is possible for 7 days. Roll back the nodes first"
    if any(title.startswith(AUTO_MODE_TITLE) for title in titles):
        text += "; EKS does this itself for Auto Mode nodes"
    text += "."
    if cluster["fargate_pods"]:
        text += " Delete the Fargate pods too and recreate them after the rollback."
    if support == "EXTENDED" and cluster.get("upgrade_policy") == "STANDARD":
        text += " Change the upgrade policy to EXTENDED before the rollback."
    return text


def downtime_lines(downtime: list[dict], color: bool) -> list[str]:
    if not downtime:
        return []
    width = max(len(entry["resource"]) for entry in downtime)
    lines = section("DOWNTIME WHILE NODES ROTATE", color)
    for entry in downtime:
        lines.append(f"{entry['resource']:<{width}}   {entry['reason']}")
    return lines


def result_line(report: dict, color: bool) -> str:
    if report["result"] == UP_TO_DATE:
        text = f"Already on the latest EKS version ({report['cluster']['current_version']}). Nothing to upgrade."
    else:
        counts = [
            plural(count_findings(report, BLOCK), "blocker"),
            plural(count_findings(report, WARN), "warning"),
        ]
        not_checked = count_not_checked(report)
        if not_checked:
            counts.append(f"{not_checked} not checked")
        text = " · ".join(counts)
    icon, style = RESULT_ICONS[report["result"]]
    label = f"{icon} {report['result'].replace('_', ' ')}"
    return f"{paint(label, style, color)}  {text}"
