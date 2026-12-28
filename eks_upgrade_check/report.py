"""Builds the report and prints it.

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
    NOT_CHECKED,
    NOT_USED,
    OK,
    WARN,
    Result,
    az_count,
    day,
    fargate_pods,
    hybrid_nodes,
    labels_of,
    plural,
    self_managed,
    version_tag,
)
from eks_upgrade_check.collect import Snapshot

UP_TO_DATE = "UP_TO_DATE"  # already on the latest EKS version; nothing was checked

WIDTH = 78  # section lines and wrapped text
FACT_WIDTH = 16  # CLUSTER labels
CHECK_WIDTH = 21  # CHECKS names

COLORS = {"bold": "1", "red": "31;1", "yellow": "33", "cyan": "36", "green": "32", "gray": "90"}
# Icon and color per check status, in the order in which the checks are printed.
STATUS_ICONS = {
    OK: ("✓", "green"),
    NOT_USED: ("–", "gray"),
    NOT_CHECKED: ("!", "yellow"),
    WARN: ("!", "yellow"),
    BLOCK: ("✗", "red"),
}
RESULT_ICONS = {
    "NOT_READY": ("✗", "red"),
    "INCOMPLETE": ("!", "yellow"),
    "READY_WITH_WARNINGS": ("!", "yellow"),
    "READY": ("✓", "green"),
    UP_TO_DATE: ("✓", "green"),
}

# A command at the end of a text: the whole text, or after ": ".
COMMAND = re.compile(r"(?:^|: )((?:aws eks|kubectl) .*)$")


# --- Report ---


def build_report(snap: Snapshot, results: list[Result]) -> dict:
    """Build the report. results is empty when there is nothing to upgrade."""
    checks, findings = [], []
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


def count_self_managed(snap: Snapshot) -> int:
    return len([node for node in snap.nodes if self_managed(node)])


def without_empty(fields: dict) -> dict:
    return {key: value for key, value in fields.items() if value}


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
    lines += section("Cluster", color) + cluster_lines(cluster)
    if report["result"] != UP_TO_DATE:
        lines += section("Checks", color) + check_lines(report, color)
    lines += section("Result", color) + result_lines(report, color)
    return "\n".join(lines) + "\n"


def section(title: str, color: bool) -> list[str]:
    line = "─" * (WIDTH - len(title) - 4)
    return ["", f"{paint('──', 'gray', color)} {paint(title, 'bold', color)} {paint(line, 'gray', color)}", ""]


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
    """Print one line per check that passed, then the others with their findings, the worst last.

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
        if lines and lines[-1]:
            lines.append("")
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
    for detail in finding["details"]:
        indent = " " * (6 + len(detail) - len(detail.lstrip()))
        lines += [indent + line for line in wrap(detail.split() or [""], " ", WIDTH - len(indent))]
    if finding["fix"].strip():
        lines += with_marker("→", wrap_text(finding["fix"], 8, color), 6)
    return lines


def result_lines(report: dict, color: bool) -> list[str]:
    """Print the number of problems, blockers and warnings together, and of the checks that did not run."""
    cluster = report["cluster"]
    problems = count_findings(report, BLOCK) + count_findings(report, WARN)
    not_checked = count_not_checked(report)
    not_run = f"{plural(not_checked, 'check')} did not run"
    lines = []
    if report["result"] == UP_TO_DATE:
        text = f"Already on the latest EKS version ({cluster['current_version']})"
    elif problems:
        text = f"{plural(problems, 'problem')} found"
        them = "it" if problems == 1 else "them"
        lines.append(f"If you continue with the upgrade to {cluster['target_version']}, you might run into {them}.")
        if not_checked:
            lines.append(f"{not_run}.")
    elif not_checked:
        text = f"No problems found, but {not_run}"
    else:
        text = "No problems found"
        lines.append(f"The tool found nothing that would stop the upgrade to {cluster['target_version']}.")
    icon, style = RESULT_ICONS[report["result"]]
    return [paint(f"{icon} {text}", style, color)] + [f"  {line}" for line in lines]
