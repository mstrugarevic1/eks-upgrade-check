"""The 15 readiness checks. Each check takes a Snapshot and returns a Result.

Checks make no API calls and read the time only from Snapshot.scanned_at.
"""

import re
from dataclasses import dataclass, field
from datetime import UTC, datetime, timedelta

from kubernetes.utils.quantity import parse_quantity

from eks_upgrade_check.collect import (
    AMI_PARAMETERS,
    NodeClass,
    NodeGroup,
    Snapshot,
    cluster_subnet_ids,
    parse_version,
    reason,
)

# Finding levels
BLOCK = "BLOCK"
WARN = "WARN"

# Check statuses, together with BLOCK and WARN
OK = "OK"
NOT_CHECKED = "NOT_CHECKED"
NOT_USED = "NOT_USED"

K8S_DOCS = "https://kubernetes.io/docs/"
EKS_DOCS = "https://docs.aws.amazon.com/eks/latest/userguide/"
DOCS_PDB = K8S_DOCS + "tasks/run-application/configure-pdb/"
DOCS_CONTROLLERS = K8S_DOCS + "concepts/workloads/controllers/"
DOCS_WEBHOOKS = K8S_DOCS + "concepts/cluster-administration/admission-webhooks-good-practices/"
DOCS_DEBUG_PODS = K8S_DOCS + "tasks/debug/debug-application/debug-pods/"
DOCS_FINALIZERS = K8S_DOCS + "concepts/overview/working-with-objects/finalizers/"
DOCS_ASSIGN_PODS = K8S_DOCS + "concepts/scheduling-eviction/assign-pod-node/"
DOCS_DEBUG_CLUSTER = K8S_DOCS + "tasks/debug/debug-cluster/"
DOCS_DRAIN = K8S_DOCS + "tasks/administer-cluster/safely-drain-node/"
DOCS_VERSIONS = EKS_DOCS + "kubernetes-versions.html"
DOCS_UPDATE_CLUSTER = EKS_DOCS + "update-cluster.html"
DOCS_INSIGHTS = EKS_DOCS + "cluster-insights.html"
DOCS_NODE_GROUPS = EKS_DOCS + "troubleshooting.html#troubleshoot-managed-node-groups"
DOCS_NODE_UPDATE = EKS_DOCS + "managed-node-update-behavior.html"
DOCS_UPDATE_ADDON = EKS_DOCS + "updating-an-add-on.html"
DOCS_ADDONS = EKS_DOCS + "eks-add-ons.html"
DOCS_AL2 = EKS_DOCS + "eks-ami-deprecation-faqs.html"
DOCS_SUBNETS = EKS_DOCS + "network-reqs.html#network-requirements-subnets"
DOCS_FARGATE = EKS_DOCS + "fargate-profile.html"
DOCS_GIT_REPO = K8S_DOCS + "concepts/storage/volumes/"
DOCS_CONTAINERD = "https://kubernetes.io/blog/2025/12/17/kubernetes-v1-35-release/"
DOCS_INGRESS_NGINX = "https://kubernetes.io/blog/2025/11/11/ingress-nginx-retirement/"
DOCS_QUOTA = "https://docs.aws.amazon.com/servicequotas/latest/userguide/request-quota-increase.html"
DOCS_KARPENTER = "https://karpenter.sh/docs/upgrading/compatibility/"
DOCS_KARPENTER_AMI = "https://karpenter.sh/docs/concepts/nodeclasses/#specamiselectorterms"
DOCS_KARPENTER_LIMIT = "https://karpenter.sh/docs/concepts/nodepools/#speclimits"

# Node and pod labels
HOSTNAME_LABEL = "kubernetes.io/hostname"
NODEGROUP_LABEL = "eks.amazonaws.com/nodegroup"
NODEPOOL_LABEL = "karpenter.sh/nodepool"
COMPUTE_TYPE_LABEL = "eks.amazonaws.com/compute-type"
FARGATE_PROFILE_LABEL = "eks.amazonaws.com/fargate-profile"
MIRROR_POD_ANNOTATION = "kubernetes.io/config.mirror"

# The image of the ingress-nginx controller, also from a mirror. The controller of F5 NGINX
# is a different project, its image is nginx/nginx-ingress.
INGRESS_NGINX_IMAGE = re.compile(
    r"(ingress-nginx[/-]controller(-chroot)?|nginx-ingress-controller)(:[^/@]*)?(@.*)?$"
)

SUPPORT_WARN_BEFORE = timedelta(days=90)
MAX_DETAILS = 5
PENDING_GRACE = timedelta(minutes=5)  # pods are often Pending for a short time
STUCK_AFTER = timedelta(minutes=30)  # how long an object may stay Terminating
MIN_CLUSTER_SUBNET_IPS = 5  # EKS needs up to 5 free IPs for a control plane upgrade
ENI_WARN = 0.8  # share of the ENI quota in use
LIMIT_WARN = 0.9  # share of a NodePool limit in use

# Minimum Karpenter version per Kubernetes minor version, maintained by hand.
# Source: https://karpenter.sh/docs/upgrading/compatibility/ (read 2026-12-18; the page
# starts at 1.31, older entries are from earlier versions of the page; it lists 1.37 as 1.15.x).
KARPENTER_MINIMUM = {
    "1.25": "0.21.0",
    "1.26": "0.28.0",
    "1.27": "0.28.0",
    "1.28": "0.31.0",
    "1.29": "0.34.0",
    "1.30": "0.37.0",
    "1.31": "1.0.5",
    "1.32": "1.2.0",
    "1.33": "1.5.0",
    "1.34": "1.6.0",
    "1.35": "1.9.0",
    "1.36": "1.13.0",
    "1.37": "1.15.0",
}


@dataclass
class Finding:
    """One problem with one resource.

    The terminal prints resource and message as one sentence. A command in fix comes last,
    after ": ", so the terminal can print it on its own line.
    """

    level: str  # BLOCK or WARN
    kind: str
    name: str
    message: str
    fix: str
    docs: str
    namespace: str = ""
    details: list[str] = field(default_factory=list)

    @property
    def resource(self) -> str:
        if self.namespace:
            return f"{self.kind} {self.namespace}/{self.name}"
        return f"{self.kind} {self.name}".strip()


@dataclass
class Result:
    """The outcome of one check.

    summary says what was seen when the status is OK, and counts the findings otherwise.
    """

    summary: str
    findings: list[Finding] = field(default_factory=list)
    status: str = OK
    check: str = ""


@dataclass
class Workload:
    """A Deployment or StatefulSet."""

    kind: str
    namespace: str
    name: str
    pod_spec: dict


# --- Helpers ---


def plural(count: int, word: str) -> str:
    return f"1 {word}" if count == 1 else f"{count} {word}s"


def labels_of(obj: dict) -> dict[str, str]:
    return obj.get("metadata", {}).get("labels") or {}


def day(moment: datetime | None) -> str:
    """Format a date in UTC; boto3 returns dates in the local time zone."""
    if moment is None:
        return "0001-01-01"  # what the Go version printed for a missing date
    return moment.astimezone(UTC).strftime("%Y-%m-%d")


def age(snap: Snapshot, timestamp: str) -> timedelta:
    """Return the time between a Kubernetes timestamp and the scan."""
    return snap.scanned_at - datetime.fromisoformat(timestamp)


def format_age(duration: timedelta) -> str:
    """Round to minutes: 10m, 2h, 2h5m."""
    minutes = int(duration.total_seconds() / 60 + 0.5)
    if minutes < 60:
        return f"{minutes}m"
    hours, minutes = divmod(minutes, 60)
    return f"{hours}h{minutes}m" if minutes else f"{hours}h"


def workloads(snap: Snapshot) -> list[Workload]:
    """Return the Deployments and StatefulSets."""
    result = []
    for kind, objects in (("Deployment", snap.deployments), ("StatefulSet", snap.stateful_sets)):
        for obj in objects:
            meta, pod_spec = obj["metadata"], obj["spec"].get("template", {}).get("spec", {})
            result.append(Workload(kind, meta["namespace"], meta["name"], pod_spec))
    return result


def pod_workload(snap: Snapshot, pod: dict) -> tuple[str, str, str]:
    """Return kind, namespace and name of the workload that owns a pod.

    That is the matching Deployment for a pod of a ReplicaSet, the direct owner for other
    pods and when no Deployment matches, and the pod itself when it has no controller.
    """
    meta = pod["metadata"]
    namespace = meta["namespace"]
    owners = [owner for owner in meta.get("ownerReferences") or [] if owner.get("controller")]
    if not owners:
        return "Pod", namespace, meta["name"]
    kind, name = owners[0]["kind"], owners[0]["name"]
    if kind != "ReplicaSet":
        return kind, namespace, name
    matches = []
    for deployment in snap.deployments:
        same_namespace = deployment["metadata"]["namespace"] == namespace
        if same_namespace and selector_matches(deployment["spec"].get("selector"), labels_of(pod)):
            matches.append(deployment["metadata"]["name"])
    if not matches:
        return kind, namespace, name
    # Selectors of Deployments can overlap; a ReplicaSet is named <deployment>-<hash>.
    from_name = name.rpartition("-")[0]
    return "Deployment", namespace, from_name if from_name in matches else matches[0]


def group_by_workload(snap: Snapshot, pods: list[dict]) -> dict[tuple[str, str, str], list[dict]]:
    groups = {}
    for pod in pods:
        groups.setdefault(pod_workload(snap, pod), []).append(pod)
    return groups


# --- Version and support ---


def check_version(snap: Snapshot) -> Result:
    info = snap.versions.get(snap.current, {})
    standard_end = info.get("endOfStandardSupportDate")
    extended_end = info.get("endOfExtendedSupportDate")
    now = snap.scanned_at
    if not standard_end:
        return Result(f"{snap.current}, EKS returned no support dates")
    if extended_end and now > extended_end:
        message = f"is out of extended support since {day(extended_end)}"
        fix = "Upgrade now. EKS upgrades clusters automatically after extended support ends."
    elif now > standard_end:
        message = f"is in extended support until {day(extended_end)} (extra cost)"
        fix = "Upgrade to a version in standard support, one minor version at a time."
    elif standard_end - now < SUPPORT_WARN_BEFORE:
        message = f"leaves standard support on {day(standard_end)}"
        fix = "Upgrade before that date to avoid the extra cost of extended support."
    else:
        return Result(f"{snap.current}, standard support until {day(standard_end)}")
    return Result("", [Finding(WARN, "EKS", snap.current, message, fix, DOCS_VERSIONS)])


# --- EKS status ---


def check_status(snap: Snapshot) -> Result:
    """The cluster and its managed node groups must be ACTIVE."""
    findings = []
    if snap.cluster and snap.cluster.get("status") != "ACTIVE":
        findings.append(Finding(
            BLOCK, "EKS cluster", snap.cluster_name,
            f"has status {snap.cluster.get('status', '')}",
            "EKS rejects a version update in this status. Wait for a running update, or check the health issues "
            "in the EKS console.",
            DOCS_UPDATE_CLUSTER,
        ))
    for group in snap.node_groups:
        if group.status != "ACTIVE":
            findings.append(Finding(
                WARN, "Node group", group.name,
                f"has status {group.status}",
                "Wait for a running update, or fix the health issues first: "
                f"aws eks describe-nodegroup --region {snap.region} --cluster-name {snap.cluster_name} "
                f"--nodegroup-name {group.name}",
                DOCS_NODE_GROUPS,
                details=group.health_issues,
            ))
    if snap.node_groups:
        return Result(f"cluster and {plural(len(snap.node_groups), 'node group')} ACTIVE", findings)
    return Result("cluster ACTIVE, no managed node groups", findings)


# --- Upgrade Insights ---


def check_insights(snap: Snapshot) -> Result:
    if not snap.insights:
        return Result("", [Finding(
            WARN, "Upgrade Insights", f"for {snap.target}",
            "are not available",
            "EKS refreshes them once a day. Scan again later, or refresh them now: "
            f"aws eks start-insights-refresh --region {snap.region} --cluster-name {snap.cluster_name}",
            DOCS_INSIGHTS,
        )])
    findings = []
    for insight in snap.insights:
        if insight.status == "PASSING":
            continue
        message = "could not be evaluated by EKS" if insight.status == "UNKNOWN" else f"has status {insight.status}"
        if insight.reason:
            message += f": {insight.reason}"
        findings.append(Finding(
            BLOCK if insight.status == "ERROR" else WARN,
            "Insight", f'"{insight.name}"', message,
            # The recommendation assumes a problem, and UNKNOWN does not confirm one.
            "" if insight.status == "UNKNOWN" else insight.recommendation,
            DOCS_INSIGHTS,
            details=insight_details(insight.resources, insight.deprecations),
        ))
    passing = len(snap.insights) - len(findings)
    return Result(f"{passing} of {len(snap.insights)} passing for {snap.target}", findings)


def insight_details(resources: list[str], deprecations: list[dict]) -> list[str]:
    """List the affected resources, the deprecated APIs and the clients that call them."""
    details = first_details(resources)
    for deprecation in deprecations:
        usage, replacement = deprecation.get("usage", ""), deprecation.get("replacedWith")
        details.append(f"{usage} → {replacement}" if replacement else f"{usage} (no replacement)")
        for stat in deprecation.get("clientStats", []):
            requests = stat.get("numberOfRequestsLast30Days", 0)
            details.append(f"  {stat.get('userAgent', '')}: {requests} requests in the last 30 days")
    return details


# --- Changes in the target version ---


def check_changes(snap: Snapshot) -> Result:
    """Run the rules for changes that apply to the target version."""
    target = parse_version(snap.target)
    if target < parse_version("1.33"):
        return Result(f"no rules for {snap.target}")
    findings = git_repo_findings(snap)
    if target >= parse_version("1.35"):
        findings += ingress_nginx_findings(snap)
    if target >= parse_version("1.36"):
        findings += containerd_findings(snap)
    return Result("no affected nodes or workloads found", findings)


def ingress_nginx_findings(snap: Snapshot) -> list[Finding]:
    findings = []
    for kind, namespace, name in workloads_with(snap, runs_ingress_nginx):
        findings.append(Finding(
            WARN, kind, name, "runs ingress-nginx, which is retired and gets no security fixes",
            "It keeps working after the upgrade. Plan a move to Gateway API or another ingress controller.",
            DOCS_INGRESS_NGINX, namespace=namespace,
        ))
    return findings


def containerd_findings(snap: Snapshot) -> list[Finding]:
    """Group the nodes with containerd 1.x by node group, NodePool, hybrid or self-managed nodes.

    It is a warning because the kubelet still starts with containerd 1.7, see "containerd v1.7" in
    https://github.com/kubernetes/kubernetes/blob/master/CHANGELOG/CHANGELOG-1.37.md
    AWS chooses the containerd version of Auto Mode and Fargate nodes, so they are left out.
    """
    groups = {}
    for node in snap.nodes:
        labels = labels_of(node)
        runtime = node.get("status", {}).get("nodeInfo", {}).get("containerRuntimeVersion", "")
        if not runtime.startswith("containerd://1.") or labels.get(COMPUTE_TYPE_LABEL, "hybrid") != "hybrid":
            continue
        if COMPUTE_TYPE_LABEL in labels:
            group = ("Hybrid nodes", "")
        elif NODEGROUP_LABEL in labels:
            group = ("Node group", labels[NODEGROUP_LABEL])
        elif NODEPOOL_LABEL in labels:
            group = ("NodePool", labels[NODEPOOL_LABEL])
        else:
            group = ("Self-managed nodes", "")
        groups[group] = groups.get(group, 0) + 1

    findings = []
    for (kind, name), count in groups.items():
        verb = "runs" if name else "run"
        findings.append(Finding(
            WARN, kind, name, f"{verb} containerd 1.x ({plural(count, 'node')})",
            "Upgrade containerd on them to 2.x before the upgrade." if kind == "Hybrid nodes"
            else "Move them to an AMI with containerd 2.x before the upgrade.",
            DOCS_CONTAINERD,
        ))
    return findings


def git_repo_findings(snap: Snapshot) -> list[Finding]:
    findings = []
    for kind, namespace, name in workloads_with(snap, uses_git_repo):
        findings.append(Finding(
            BLOCK, kind, name, "uses a gitRepo volume, which is disabled since Kubernetes 1.33",
            "Clone the repository in an init container or with git-sync instead, before the upgrade.",
            DOCS_GIT_REPO, namespace=namespace,
        ))
    return findings


def workloads_with(snap: Snapshot, matches) -> list[tuple[str, str, str]]:
    """Return kind, namespace and name of the workloads whose pod spec matches.

    The pods add the workloads that are not read, such as DaemonSets. Finished pods are skipped.
    """
    found = [(item.kind, item.namespace, item.name) for item in workloads(snap) if matches(item.pod_spec)]
    for pod in snap.pods:
        finished = pod.get("status", {}).get("phase") in ("Succeeded", "Failed")
        if not finished and matches(pod.get("spec", {})):
            found.append(pod_workload(snap, pod))
    return sorted(set(found))


def runs_ingress_nginx(pod_spec: dict) -> bool:
    return any(INGRESS_NGINX_IMAGE.search(item.get("image", "")) for item in pod_spec.get("containers") or [])


def uses_git_repo(pod_spec: dict) -> bool:
    return any("gitRepo" in volume for volume in pod_spec.get("volumes") or [])


# --- Node health ---


def check_nodes(snap: Snapshot) -> Result:
    findings = []
    for node in snap.nodes:
        name = node["metadata"]["name"]
        if not node_ready(node):
            findings.append(Finding(
                WARN, "Node", name, "is NotReady",
                f"Fix or replace it before the upgrade. Conditions and events: kubectl describe node {name}",
                DOCS_DEBUG_CLUSTER,
            ))
        if node.get("spec", {}).get("unschedulable"):
            findings.append(Finding(
                WARN, "Node", name, "is cordoned, so drained pods have less room",
                f"Drain and remove it, or make it schedulable again: kubectl uncordon {name}",
                DOCS_DRAIN,
            ))
    if not snap.nodes:
        return Result("no nodes")
    return Result(f"{plural(len(snap.nodes), 'node')}, all Ready and schedulable", findings)


def node_ready(node: dict) -> bool:
    for condition in node.get("status", {}).get("conditions") or []:
        if condition["type"] == "Ready":
            return condition["status"] == "True"
    return False


def auto_mode_nodes(snap: Snapshot) -> int:
    """Count the nodes managed by EKS Auto Mode."""
    return len([node for node in snap.nodes if labels_of(node).get(COMPUTE_TYPE_LABEL) == "auto"])


def hybrid_nodes(snap: Snapshot) -> int:
    """Count the EKS Hybrid Nodes: https://docs.aws.amazon.com/eks/latest/userguide/hybrid-nodes-overview.html"""
    return len([node for node in snap.nodes if labels_of(node).get(COMPUTE_TYPE_LABEL) == "hybrid"])


def only_auto_mode(snap: Snapshot) -> bool:
    """Tell whether EKS Auto Mode manages every node except Fargate nodes.

    PodDisruptionBudgets delay its node replacement but don't prevent it:
    https://docs.aws.amazon.com/eks/latest/userguide/auto-upgrade.html
    """
    for node in snap.nodes:
        if labels_of(node).get(COMPUTE_TYPE_LABEL) not in ("auto", "fargate"):
            return False
    return auto_mode_nodes(snap) > 0


def self_managed(node: dict) -> bool:
    """Tell whether a node is not in a managed node group, Karpenter, Auto Mode, Fargate or a hybrid node."""
    labels = labels_of(node)
    return not (NODEGROUP_LABEL in labels or NODEPOOL_LABEL in labels or COMPUTE_TYPE_LABEL in labels)


# --- Pinned workloads ---


def check_pinning(snap: Snapshot) -> Result:
    """Find workloads that cannot follow their pods to replacement nodes."""
    findings = []
    for workload in workloads(snap):
        hosts = pinned_hosts(workload.pod_spec)
        if hosts:
            findings.append(Finding(
                WARN, workload.kind, workload.name,
                f"is pinned to node {', '.join(hosts)}; its pods stay Pending when the node is replaced",
                "Remove the hostname from nodeName, nodeSelector or node affinity. To keep the pods on certain "
                "nodes, use a label that new nodes also get.",
                DOCS_ASSIGN_PODS,
                namespace=workload.namespace,
            ))
    return Result("no workload pinned to a hostname", findings)


def pinned_hosts(pod_spec: dict) -> list[str]:
    """Return the hostnames that a pod spec requires."""
    values = set()
    if pod_spec.get("nodeName"):
        values.add(pod_spec["nodeName"])
    selector = pod_spec.get("nodeSelector") or {}
    if HOSTNAME_LABEL in selector:
        values.add(selector[HOSTNAME_LABEL])
    affinity = (pod_spec.get("affinity") or {}).get("nodeAffinity") or {}
    required = affinity.get("requiredDuringSchedulingIgnoredDuringExecution") or {}
    terms = required.get("nodeSelectorTerms") or []
    if len(terms) == 1:  # several terms are ORed, so none of them pins the pod
        for expression in terms[0].get("matchExpressions") or []:
            if expression["key"] == HOSTNAME_LABEL and expression["operator"] == "In":
                values.update(expression["values"])
    return sorted(values)


# --- Drain blockers ---


def check_drain(snap: Snapshot) -> Result:
    """Find what blocks node drains: PDBs, pods covered by several PDBs, bare pods, tolerations.

    PDB problems are only warnings when EKS Auto Mode manages the nodes.
    """
    level, suffix = BLOCK, ""
    if only_auto_mode(snap):
        level, suffix = WARN, ", which delays Auto Mode node replacement"
    pods = [pod for pod in snap.pods if drainable(pod)]
    overlaps = pdb_overlaps(snap, pods)

    findings = bare_pod_findings(pods)
    findings += blocking_pdb_findings(snap, overlaps, level, suffix)
    findings += overlap_findings(snap, overlaps, level, suffix)
    findings += toleration_findings(snap)
    summary = f"{plural(len(snap.pdbs), 'PDB')}, none blocks a drain" if snap.pdbs else "no PodDisruptionBudgets"
    if snap.failed("deployments", "statefulsets"):
        summary += "; tolerations not checked"
    return Result(summary, findings)


def drainable(pod: dict) -> bool:
    """Tell whether a drain evicts the pod: not finished, not a DaemonSet or static pod."""
    if pod.get("status", {}).get("phase") in ("Succeeded", "Failed"):
        return False
    if MIRROR_POD_ANNOTATION in (pod["metadata"].get("annotations") or {}):
        return False
    for owner in pod["metadata"].get("ownerReferences") or []:
        if owner["kind"] == "DaemonSet":
            return False
    return True


def pdb_overlaps(snap: Snapshot, pods: list[dict]) -> dict[tuple, list[dict]]:
    """Group pods covered by several PDBs: (namespace, PDB names) -> pods."""
    overlaps = {}
    for pod in pods:
        namespace = pod["metadata"]["namespace"]
        names = [pdb["metadata"]["name"] for pdb in snap.pdbs if pdb_covers(pdb, namespace, labels_of(pod))]
        if len(names) > 1:
            overlaps.setdefault((namespace, tuple(names)), []).append(pod)
    return overlaps


def bare_pod_findings(pods: list[dict]) -> list[Finding]:
    findings = []
    for pod in pods:
        if not pod["metadata"].get("ownerReferences"):
            findings.append(Finding(
                WARN, "Pod", pod["metadata"]["name"],
                "has no controller, so nothing recreates it after a drain",
                "Run it as a Deployment, StatefulSet or Job. If it is temporary, delete it or recreate it after "
                "the upgrade.",
                DOCS_CONTROLLERS,
                namespace=pod["metadata"]["namespace"],
            ))
    return findings


def blocking_pdb_findings(snap: Snapshot, overlaps: dict, level: str, suffix: str) -> list[Finding]:
    overlapping = set()
    for namespace, names in overlaps:
        for name in names:
            overlapping.add((namespace, name))

    findings = []
    for pdb in snap.pdbs:
        if not pdb_blocks(pdb):
            continue
        namespace, name = pdb["metadata"]["namespace"], pdb["metadata"]["name"]
        healthy, expected = pdb["status"].get("currentHealthy", 0), pdb["status"]["expectedPods"]
        # Kubernetes updates the status of only one of several PDBs on the same pods, so the
        # healthy count of the others can be out of date. The overlap is reported instead.
        if (namespace, name) in overlapping and healthy < expected and not never_allows(pdb):
            continue
        message = "allows 0 disruptions"
        if healthy < expected:
            message += f" with {healthy} of {expected} pods healthy"
        findings.append(Finding(
            level, "PodDisruptionBudget", name, message + suffix,
            pdb_fix(pdb),
            DOCS_PDB,
            namespace=namespace,
        ))
    return findings


def overlap_findings(snap: Snapshot, overlaps: dict, level: str, suffix: str) -> list[Finding]:
    """Return one finding per set of PDBs, on the workload or, for several workloads, on the first pod."""
    findings = []
    for (namespace, pdb_names), pods in overlaps.items():
        covered = f"covered by {len(pdb_names)} PDBs"
        owners = group_by_workload(snap, pods)
        if len(owners) == 1:
            kind, _, name = next(iter(owners))
            message = f"is {covered}"
            if kind != "Pod":
                message += f" ({plural(len(pods), 'pod')})"
        else:
            kind, name = "Pod", pods[0]["metadata"]["name"]
            message = f"and {plural(len(pods) - 1, 'other pod')} are {covered}"
        findings.append(Finding(
            level, kind, name, message + suffix,
            "Keep one PDB per pod: change the selectors or delete one of them.",
            DOCS_PDB,
            namespace=namespace,
            details=[f"PDBs: {', '.join(pdb_names)}"],
        ))
    return findings


def toleration_findings(snap: Snapshot) -> list[Finding]:
    """Find workloads whose pods can be scheduled back onto the node that is being drained."""
    findings = []
    for workload in workloads(snap):
        if tolerates_all_taints(workload.pod_spec):
            findings.append(Finding(
                WARN, workload.kind, workload.name,
                "tolerates all NoSchedule taints, so its pods can return to a node during its drain",
                "Replace the toleration that has operator: Exists and no key with tolerations for the specific "
                "taints the workload needs.",
                DOCS_NODE_UPDATE,
                namespace=workload.namespace,
            ))
    return findings


def tolerates_all_taints(pod_spec: dict) -> bool:
    """Tell whether a toleration matches every NoSchedule taint, such as the one of a cordoned node."""
    for toleration in pod_spec.get("tolerations") or []:
        if toleration.get("operator") != "Exists" or toleration.get("key"):
            continue
        if toleration.get("effect") in (None, "", "NoSchedule"):
            return True
    return False


def pdb_blocks(pdb: dict) -> bool:
    """Tell whether the PDB stops a drain.

    With AlwaysAllow, pods that are not healthy can be evicted even at 0 allowed disruptions:
    https://kubernetes.io/docs/tasks/run-application/configure-pdb/#unhealthy-pod-eviction-policy
    """
    status = pdb.get("status", {})
    if pdb["spec"].get("unhealthyPodEvictionPolicy") == "AlwaysAllow" and status.get("currentHealthy", 0) == 0:
        return False
    return status.get("expectedPods", 0) > 0 and status.get("disruptionsAllowed", 0) == 0


def pdb_limits(pdb: dict) -> tuple[str, str]:
    """Return minAvailable and maxUnavailable as text, "" when not set."""
    min_available = pdb["spec"].get("minAvailable")
    max_unavailable = pdb["spec"].get("maxUnavailable")
    return (
        "" if min_available is None else str(min_available),
        "" if max_unavailable is None else str(max_unavailable),
    )


def never_allows(pdb: dict) -> bool:
    """Tell whether the PDB allows no disruptions however many pods are healthy."""
    min_available, max_unavailable = pdb_limits(pdb)
    return max_unavailable in ("0", "0%") or min_available == "100%"


def pdb_fix(pdb: dict) -> str:
    """Explain how to let a blocking PDB allow disruptions."""
    min_available, max_unavailable = pdb_limits(pdb)
    healthy = pdb["status"].get("currentHealthy", 0)
    expected = pdb["status"].get("expectedPods", 0)
    if max_unavailable in ("0", "0%"):
        fix = "Set maxUnavailable to 1 or more. Adding replicas does not help."
    elif min_available == "100%":
        fix = "Lower minAvailable from 100%, or use maxUnavailable: 1. Adding replicas does not help."
    elif healthy < expected:
        return "Fix the unhealthy pods first. If it still allows 0 disruptions, relax the PDB or add replicas."
    elif min_available:
        fix = f"Lower minAvailable (now {min_available}), or add replicas."
    else:
        return (
            "Scan again. If it still allows 0 disruptions, check the PDB: "
            f"kubectl describe pdb -n {pdb['metadata']['namespace']} {pdb['metadata']['name']}"
        )
    if expected == 1:
        fix += " With 1 replica, the app is down while its pod moves."
    return fix


def pdb_covers(pdb: dict, namespace: str, labels: dict[str, str]) -> bool:
    return pdb["metadata"]["namespace"] == namespace and selector_matches(pdb["spec"].get("selector"), labels)


def selector_matches(selector: dict | None, labels: dict[str, str]) -> bool:
    """Match a label selector. A missing selector matches nothing, an empty one everything."""
    if selector is None:
        return False
    for key, value in (selector.get("matchLabels") or {}).items():
        if labels.get(key) != value:
            return False
    for expression in selector.get("matchExpressions") or []:
        if not expression_matches(expression, labels):
            return False
    return True


def expression_matches(expression: dict, labels: dict[str, str]) -> bool:
    key, operator = expression["key"], expression["operator"]
    values = expression.get("values") or []
    if operator == "In":
        return key in labels and labels[key] in values
    if operator == "NotIn":  # also matches pods without the label
        return key not in labels or labels[key] not in values
    if operator == "Exists":
        return key in labels
    if operator == "DoesNotExist":
        return key not in labels
    return False


# --- Workload health ---


def check_workloads(snap: Snapshot) -> Result:
    """Find workloads that are already broken, with one finding per workload and problem."""
    crashing = group_by_workload(snap, [pod for pod in snap.pods if crash_looping(pod)])
    waiting = group_by_workload(snap, [pod for pod in snap.pods if pending(snap, pod)])
    findings = []
    for deployment in snap.deployments:
        meta = deployment["metadata"]
        replicas = deployment["spec"].get("replicas", 0)
        if replicas == 0 or deployment.get("status", {}).get("availableReplicas", 0) > 0:
            continue
        # The crashlooping and pending pods explain the missing replicas, so all are one finding.
        workload = ("Deployment", meta["namespace"], meta["name"])
        crashed_pods, pending_pods = crashing.pop(workload, []), waiting.pop(workload, [])
        findings.append(unavailable_deployment(snap, meta, replicas, crashed_pods, pending_pods))
    for workload, pods in crashing.items():
        findings.append(crash_finding(workload, pods))
    for workload, pods in waiting.items():
        findings.append(pending_finding(snap, workload, pods))
    for workload, pods in group_by_workload(snap, [pod for pod in snap.pods if terminating(snap, pod)]).items():
        findings.append(terminating_finding(snap, workload, pods))
    for namespace in snap.namespaces:
        findings += stuck_namespace(snap, namespace)
    return Result("no unavailable, crashlooping, pending or stuck workloads", findings)


def unavailable_deployment(
    snap: Snapshot, meta: dict, replicas: int, crashed_pods: list[dict], pending_pods: list[dict]
) -> Finding:
    namespace, name = meta["namespace"], meta["name"]
    message = f"has 0 of {replicas} replicas available"
    if crashed_pods:
        message += ", CrashLoopBackOff"
    if pending_pods:
        message += f", {pending_text(snap, pending_pods)}"
    if crashed_pods:
        fix = logs_command(namespace, f"deploy/{name}", crashed_pods[0])
    elif pending_pods:
        fix = pending_fix(pending_pods)
    else:
        fix = f"Fix it, or scale it to 0 if it is not used: kubectl describe deployment -n {namespace} {name}"
    return Finding(WARN, "Deployment", name, message, fix, DOCS_DEBUG_PODS, namespace=namespace)


def crash_finding(workload: tuple[str, str, str], pods: list[dict]) -> Finding:
    kind, namespace, name = workload
    message = "is in CrashLoopBackOff" if kind == "Pod" else f"has {plural(len(pods), 'pod')} in CrashLoopBackOff"
    # Not deploy/<name>: kubectl would read the logs of a ready pod.
    fix = logs_command(namespace, pods[0]["metadata"]["name"], pods[0])
    return Finding(WARN, kind, name, message, fix, DOCS_DEBUG_PODS, namespace=namespace)


def logs_command(namespace: str, target: str, pod: dict) -> str:
    """Return the command for the logs of the crashed container; -c is needed when the pod has several."""
    crashed, statuses = crash_looping(pod), container_statuses(pod)
    command = f"kubectl logs -n {namespace} {target}"
    # In the state "terminated" the last crash is the current log, and the previous one is already deleted.
    if not any(item["name"] == crashed and item["state"].get("terminated") for item in statuses):
        command += " --previous"
    if len(statuses) > 1:
        command += f" -c {crashed}"
    return command


def pending(snap: Snapshot, pod: dict) -> bool:
    if pod["metadata"].get("deletionTimestamp") or pod.get("status", {}).get("phase") != "Pending":
        return False
    return age(snap, pod["metadata"]["creationTimestamp"]) > PENDING_GRACE


def pending_finding(snap: Snapshot, workload: tuple[str, str, str], pods: list[dict]) -> Finding:
    kind, namespace, name = workload
    text = pending_text(snap, pods)
    message = f"is {text.removeprefix('1 pod ')}" if kind == "Pod" else f"has {text}"
    return Finding(WARN, kind, name, message, pending_fix(pods), DOCS_DEBUG_PODS, namespace=namespace)


def oldest_pod(pods: list[dict]) -> dict:
    """Return the metadata of the pod that was created first."""
    return min(pods, key=lambda pod: pod["metadata"]["creationTimestamp"])["metadata"]


def pending_text(snap: Snapshot, pods: list[dict]) -> str:
    count = "1 pod" if len(pods) == 1 else f"{len(pods)} pods, the oldest"
    return f"{count} Pending for {format_age(age(snap, oldest_pod(pods)['creationTimestamp']))}"


def pending_fix(pods: list[dict]) -> str:
    oldest = oldest_pod(pods)
    return (
        "Check for missing CPU or memory, taints and unbound volumes: "
        f"kubectl describe pod -n {oldest['namespace']} {oldest['name']}"
    )


def terminating(snap: Snapshot, pod: dict) -> bool:
    deleted_at = pod["metadata"].get("deletionTimestamp")
    return bool(deleted_at) and age(snap, deleted_at) > STUCK_AFTER


def terminating_finding(snap: Snapshot, workload: tuple[str, str, str], pods: list[dict]) -> Finding:
    kind, namespace, name = workload
    duration = format_age(age(snap, min(pod["metadata"]["deletionTimestamp"] for pod in pods)))
    details = []
    for pod in pods:
        parts = [pod["metadata"]["name"]]
        if pod.get("spec", {}).get("nodeName"):
            parts.append(f"on node {pod['spec']['nodeName']}")
        if pod["metadata"].get("finalizers"):
            parts.append(f"finalizers: {', '.join(pod['metadata']['finalizers'])}")
        details.append(", ".join(parts))
    return Finding(
        WARN, kind, name, f"{stuck_text(kind, pods)} Terminating for {duration}",
        "Check the node and the controller that owns the finalizers. Force-delete a pod only when you are sure "
        "it no longer runs.",
        DOCS_FINALIZERS, namespace=namespace, details=first_details(details),
    )


def stuck_text(kind: str, pods: list[dict]) -> str:
    if kind == "Pod":
        return "is"
    return "has 1 pod" if len(pods) == 1 else f"has {len(pods)} pods, the oldest"


def first_details(details: list[str]) -> list[str]:
    """Return the first details, and how many more there are."""
    first = details[:MAX_DETAILS]
    if len(details) > MAX_DETAILS:
        first.append(f"+{len(details) - MAX_DETAILS} more")
    return first


def container_statuses(pod: dict) -> list[dict]:
    status = pod.get("status", {})
    return (status.get("initContainerStatuses") or []) + (status.get("containerStatuses") or [])


def crash_looping(pod: dict) -> str:
    """Return the name of the first container in CrashLoopBackOff, or "".

    Newer kubelets can keep the state "terminated" while a container waits for its next restart.
    """
    if pod.get("status", {}).get("phase") in ("Succeeded", "Failed"):
        return ""
    for container in container_statuses(pod):
        state = container.get("state", {})
        waiting, terminated = state.get("waiting") or {}, state.get("terminated") or {}
        crashed_again = terminated.get("exitCode", 0) != 0 and container.get("restartCount", 0) > 0
        if waiting.get("reason") == "CrashLoopBackOff" or crashed_again:
            return container["name"]
    return ""


def stuck_namespace(snap: Snapshot, namespace: dict) -> list[Finding]:
    deleted_at = namespace["metadata"].get("deletionTimestamp")
    if not deleted_at or age(snap, deleted_at) <= STUCK_AFTER:
        return []
    details = []
    for condition in namespace.get("status", {}).get("conditions") or []:
        if condition["status"] == "True" and condition.get("message"):
            details.append(condition["message"])
    return [Finding(
        WARN, "Namespace", namespace["metadata"]["name"],
        f"is Terminating for {format_age(age(snap, deleted_at))}",
        "Fix the controller of the finalizers, or the API service that is down. Removing finalizers by hand can "
        "leave load balancers behind.",
        DOCS_FINALIZERS, details=details,
    )]


# --- Webhooks ---


def check_webhooks(snap: Snapshot) -> Result:
    """Find fail-closed webhooks whose service has no ready endpoints.

    They reject every matching API request, which can stall drains and upgrades.
    """
    findings = []
    services = [webhook for webhook in snap.webhooks if webhook.service]
    urls = len(snap.webhooks) - len(services)
    for webhook in services:
        if webhook.ready_endpoints > 0:
            continue
        findings.append(Finding(
            WARN, webhook.kind, webhook.config,
            "rejects every request it matches, its service has no ready endpoints",
            "Fix the pods behind the service. Or set failurePolicy: Ignore for the upgrade, which lets requests "
            "skip the webhook, and set it back after.",
            DOCS_WEBHOOKS,
            details=[f"webhook {webhook.name}, service {webhook.service}"],
        ))
    if not snap.webhooks:
        summary = "no fail-closed webhooks"
    elif not services:
        summary = f"{urls} fail-closed with an external URL (not checked)"
    else:
        summary = f"{len(services)} fail-closed, all with ready endpoints"
        if urls:
            summary += f"; {urls} with an external URL (not checked)"
    return Result(summary, findings)


# --- Add-ons ---


def check_addons(snap: Snapshot) -> Result:
    """Check managed add-on status and self-managed core add-on versions.

    Managed add-on compatibility is covered by Upgrade Insights.
    """
    findings = []
    for addon in snap.addons:
        if addon.status != "ACTIVE":
            findings.append(Finding(
                WARN, "Add-on", addon.name, f"has status {addon.status}",
                "Fix the issues under health before the upgrade: "
                f"aws eks describe-addon --region {snap.region} --cluster-name {snap.cluster_name} "
                f"--addon-name {addon.name}",
                DOCS_UPDATE_ADDON,
            ))
    for addon in snap.self_managed_addons:
        if not parse_version(addon.tag):
            message = "has an image tag that is not a version"
            fix = f"Check yourself that it is compatible with Kubernetes {snap.target}."
        elif base_version(addon.tag) not in [base_version(version) for version in addon.compatible]:
            message = f"is not listed as compatible with {snap.target}"
            fix = f"Update the image yourself, EKS does not do it. Default for {snap.target}: {addon.default}."
        else:
            continue
        findings.append(Finding(
            WARN, "Self-managed add-on", f"{addon.name} {addon.tag}".strip(), message, fix, DOCS_ADDONS
        ))
    parts = []
    if snap.addons:
        parts.append(f"{len(snap.addons)} managed, all ACTIVE")
    if snap.self_managed_addons:
        parts.append(f"{len(snap.self_managed_addons)} self-managed, compatible with {snap.target}")
    return Result("; ".join(parts) or "no add-ons", findings)


def base_version(version: str) -> str:
    """Drop the build suffix: v1.31.2-minimal-eksbuild.3 becomes v1.31.2."""
    return version.split("-")[0]


# --- Node AMIs ---


def check_amis(snap: Snapshot) -> Result:
    if not snap.node_groups:
        return Result("no managed node groups")
    findings = []
    for group in snap.node_groups:
        if al2_node_group(group) and not has_al2_ami(snap.target):
            findings.append(Finding(
                BLOCK, "Node group", group.name,
                f"uses {group.ami_type}, but EKS publishes no AL2 AMI for {snap.target}",
                "Create a node group with AL2023 or Bottlerocket, move the workloads and delete the old one. The "
                "AMI type can't be changed.",
                DOCS_AL2,
            ))
        elif group.target_release_missing:
            findings.append(Finding(
                WARN, "Node group", group.name,
                f"has no {group.ami_type} release for {snap.target}",
                "Create a node group with another AMI type and move the workloads, or wait for the release. The "
                "AMI type can't be changed.",
                DOCS_AL2,
            ))
    unknown = len([group for group in snap.node_groups if group.ami_type not in AMI_PARAMETERS])
    summary = f"AMI published for {snap.target} for every node group"
    if unknown:
        known = plural(len(snap.node_groups) - unknown, "node group")
        summary = (
            f"AMI published for {snap.target} for {known}; "
            f"{unknown} with a custom or other AMI type (not checked)"
        )
    return Result(summary, findings)


def al2_node_group(group: NodeGroup) -> bool:
    return group.ami_type.startswith("AL2_")  # AL2023 types start with AL2023_


def has_al2_ami(target: str) -> bool:
    """Tell whether EKS publishes AL2 AMIs for the target. 1.32 is the last version with one:
    https://docs.aws.amazon.com/eks/latest/userguide/eks-ami-deprecation-faqs.html
    """
    return parse_version(target) <= parse_version("1.32")


# --- Karpenter ---


def check_karpenter(snap: Snapshot) -> Result:
    if not snap.karpenter:
        return Result("not used", status=NOT_USED)
    findings = karpenter_version_findings(snap)
    for node_class in snap.karpenter.node_classes:
        findings += node_class_findings(node_class, snap.target)
    for pool in snap.karpenter.node_pools:
        for name in sorted(pool.limits):
            findings += limit_findings(pool.name, name, pool.limits[name], pool.used.get(name, ""))
    return Result(f"{version_tag(snap.karpenter.tag)}, compatible with {snap.target}", findings)


def karpenter_version_findings(snap: Snapshot) -> list[Finding]:
    """Compare the installed version with the minimum for the target."""
    karpenter, target = snap.karpenter, snap.target
    installed = parse_version(karpenter.tag)
    minimum = KARPENTER_MINIMUM.get(target)
    level = WARN
    if not installed:
        message = f'has image tag "{karpenter.tag}", which is not a version'
        fix = f"Find the version and compare it with the minimum for {target} in the Karpenter compatibility matrix."
    elif not minimum:
        message = f"runs {version_tag(karpenter.tag)}, the minimum for {target} is not known"
        fix = f"Find the minimum for {target} in the Karpenter compatibility matrix before the upgrade."
    elif installed < parse_version(minimum):
        level = BLOCK
        message = f"runs {version_tag(karpenter.tag)}, but {target} needs Karpenter {minimum} or newer"
        fix = (
            "Upgrade Karpenter before the control plane. Read the upgrade guide of every minor version in between; "
            "some change CRDs or IAM."
        )
    else:
        return []
    return [Finding(level, "Deployment", karpenter.name, message, fix, DOCS_KARPENTER, namespace=karpenter.namespace)]


def node_class_findings(node_class: NodeClass, target: str) -> list[Finding]:
    """Find EC2NodeClasses with an AMI that does not follow the upgrade."""
    if no_al2_ami(node_class, target):
        return [Finding(
            BLOCK, "EC2NodeClass", node_class.name,
            f"uses {', '.join(node_class.ami_terms)}, but EKS publishes no AL2 AMI for {target}",
            "Change amiSelectorTerms to AL2023 or Bottlerocket before the upgrade. Change custom userData written "
            "for AL2 too.",
            DOCS_AL2,
        )]
    if pinned_ami(node_class):
        return [Finding(
            WARN, "EC2NodeClass", node_class.name,
            "has a pinned AMI, which new nodes keep using after the upgrade",
            f"Select an AMI for {target}, or an alias such as al2023@latest. With @latest, every new AMI release "
            "also replaces the nodes.",
            DOCS_KARPENTER_AMI,
        )]
    return []


def no_al2_ami(node_class: NodeClass, target: str) -> bool:
    """Tell whether it uses an AL2 alias and the target has no AL2 AMI."""
    uses_al2 = any(term.startswith("al2@") for term in node_class.ami_terms)
    return uses_al2 and not has_al2_ami(target)


def pinned_ami(node_class: NodeClass) -> bool:
    """Tell whether it selects an AMI other than an @latest alias."""
    return any(not term.endswith("@latest") for term in node_class.ami_terms)


def limit_findings(pool_name: str, resource: str, limit: str, used: str) -> list[Finding]:
    """Warn when a NodePool uses 90% of a limit or more."""
    try:
        limit_value, used_value = float(parse_quantity(limit)), float(parse_quantity(used))
    except ValueError:
        return []  # no usage reported, or not a quantity
    if limit_value == 0 or used_value / limit_value < LIMIT_WARN:
        return []
    percent = used_value / limit_value * 100
    return [Finding(
        WARN, "NodePool", pool_name,
        f"uses {used} of its {resource} limit of {limit} ({percent:.0f}%)",
        f"Raise spec.limits.{resource} before the upgrade. New nodes start before the old ones are removed, and "
        "both count toward it.",
        DOCS_KARPENTER_LIMIT,
    )]


def version_tag(tag: str) -> str:
    """Show an image tag as a version: 1.9.0 becomes v1.9.0."""
    return f"v{tag}" if re.match("[0-9]", tag) else tag


# --- Subnets ---


@dataclass
class SubnetEstimate:
    surge: int  # new nodes started at the same time
    ips_per_node: int
    needed: int
    free: int


def check_subnets(snap: Snapshot) -> Result:
    findings = cluster_subnet_findings(snap)
    parts = []
    for group in snap.node_groups:
        estimate = estimate_ips(snap, group)
        if not estimate:
            parts.append(f"{group.name} has no nodes, estimate skipped")
            continue
        parts.append(f"{group.name} needs ~{estimate.needed} free IPs, has {estimate.free}")
        if estimate.free < estimate.needed:
            findings.append(Finding(
                WARN, "Node group", group.name,
                f"needs ~{estimate.needed} free IPs for a rolling update, has {estimate.free}",
                "Free IPs in its subnets. The estimate is the maximum, and too high with VPC CNI prefix delegation.",
                DOCS_NODE_UPDATE,
                details=[f"up to {estimate.surge} new nodes × {estimate.ips_per_node} IPs"],
            ))
    return Result("; ".join(parts) or "cluster subnets have free IPs; no managed node groups", findings)


def free_ips(snap: Snapshot, subnet_id: str) -> int:
    subnet = snap.subnets.get(subnet_id)
    return subnet.free if subnet else 0


def cluster_subnet_findings(snap: Snapshot) -> list[Finding]:
    """Block when no cluster subnet has enough free IPs, warn when some have too few."""
    subnet_ids = cluster_subnet_ids(snap)
    low = [subnet_id for subnet_id in subnet_ids if free_ips(snap, subnet_id) < MIN_CLUSTER_SUBNET_IPS]
    if low and len(low) == len(subnet_ids):
        return [Finding(
            BLOCK, "Cluster subnets", "",
            f"all have fewer than {MIN_CLUSTER_SUBNET_IPS} free IPs, so the control plane upgrade fails",
            "Delete unused network interfaces, or switch to other subnets with aws eks update-cluster-config.",
            DOCS_SUBNETS,
        )]
    findings = []
    for subnet_id in low:
        findings.append(Finding(
            WARN, "Subnet", subnet_id,
            f"has {plural(free_ips(snap, subnet_id), 'free IP')}, the control plane upgrade needs up to {MIN_CLUSTER_SUBNET_IPS}",
            "Delete unused network interfaces in it, or replace it with aws eks update-cluster-config.",
            DOCS_SUBNETS,
        ))
    return findings


def estimate_ips(snap: Snapshot, group: NodeGroup) -> SubnetEstimate | None:
    """Estimate the IPs that a rolling update of a managed node group needs.

    It follows https://docs.aws.amazon.com/eks/latest/userguide/managed-node-update-behavior.html
    and assumes the VPC CNI without prefix delegation: one IP per pod plus one for the node.
    """
    pod_capacities = []
    for node in snap.nodes:
        if labels_of(node).get(NODEGROUP_LABEL) == group.name:
            allocatable = node.get("status", {}).get("allocatable") or {}
            pod_capacities.append(int(parse_quantity(allocatable.get("pods", "0"))))
    if not pod_capacities:
        return None

    max_unavailable = 1
    if group.max_unavailable:
        max_unavailable = group.max_unavailable
    elif group.max_unavailable_percentage:
        max_unavailable = (group.desired_size * group.max_unavailable_percentage + 99) // 100  # round up
    surge = max(2 * az_count(snap, group), max_unavailable)
    ips_per_node = max(pod_capacities) + 1
    free = sum(free_ips(snap, subnet_id) for subnet_id in set(group.subnets))
    return SubnetEstimate(surge, ips_per_node, surge * ips_per_node, free)


def az_count(snap: Snapshot, group: NodeGroup) -> int:
    """Count the Availability Zones of a node group's subnets."""
    zones = {snap.subnets[subnet_id].az for subnet_id in group.subnets if subnet_id in snap.subnets}
    return len(zones - {""})


# --- ENI quota ---


def check_eni_quota(snap: Snapshot) -> Result:
    if snap.enis < ENI_WARN * snap.eni_quota:
        return Result(f"{snap.enis} of {snap.eni_quota:.0f} network interfaces used")
    return Result("", [Finding(
        WARN, "ENI quota", "",
        f"has {snap.enis} of {snap.eni_quota:.0f} network interfaces used in {snap.region}",
        "Delete unused ones, or request an increase of Network interfaces per Region in Service Quotas before the "
        "upgrade.",
        DOCS_QUOTA,
    )])


# --- Fargate ---


def check_fargate(snap: Snapshot) -> Result:
    if not snap.fargate_profiles:
        return Result("not used", status=NOT_USED)
    findings = []
    for profile in snap.fargate_profiles:
        if profile.get("status") != "ACTIVE":
            findings.append(Finding(
                WARN, "Fargate profile", profile.get("fargateProfileName", ""),
                f"has status {profile.get('status', '')}",
                "Wait if it is being created or deleted. If it failed, check it with "
                "aws eks describe-fargate-profile and create it again.",
                DOCS_FARGATE,
            ))
    return Result(f"{plural(len(snap.fargate_profiles), 'profile')} active", findings)


def fargate_pods(snap: Snapshot) -> int:
    """Count the pods that run on Fargate."""
    return len([pod for pod in snap.pods if FARGATE_PROFILE_LABEL in labels_of(pod)])


# --- Runner ---

# Name, the sources it needs, and the function; in report order.
CHECKS = [
    ("Version and support", ["eks-versions"], check_version),
    ("EKS status", ["eks-cluster", "nodegroups"], check_status),
    ("Upgrade Insights", ["insights"], check_insights),
    ("Changes in {target}", ["nodes", "pods", "deployments", "statefulsets"], check_changes),
    ("Node health", ["nodes"], check_nodes),
    ("Pinned workloads", ["deployments", "statefulsets"], check_pinning),
    ("Drain blockers", ["pdbs", "pods"], check_drain),
    ("Workload health", ["deployments", "pods", "namespaces"], check_workloads),
    ("Webhooks", ["webhooks"], check_webhooks),
    ("Add-ons", ["addons"], check_addons),
    ("Node AMIs", ["nodegroups", "amis"], check_amis),
    ("Karpenter", ["deployments", "karpenter"], check_karpenter),
    ("Subnets", ["eks-cluster", "nodegroups", "subnets", "nodes"], check_subnets),
    ("ENI quota", ["eni-quota"], check_eni_quota),
    ("Fargate", ["fargate", "pods"], check_fargate),
]


def run_checks(snap: Snapshot) -> list[Result]:
    """Run every check. A check whose data could not be read is NOT_CHECKED."""
    results = []
    for name, sources, check in CHECKS:
        error = snap.failed(*sources)
        if error:
            result = Result(f"not checked: {reason(error)}", status=NOT_CHECKED)
        else:
            result = check(snap)
            finish(result)
        result.check = name.format(target=snap.target)
        results.append(result)
    return results


def finish(result: Result) -> None:
    """Sort the findings, blockers first, and set status and summary from them."""
    result.findings.sort(key=lambda finding: (finding.level != BLOCK, finding.namespace, finding.name))
    blocks = len([finding for finding in result.findings if finding.level == BLOCK])
    warnings = len(result.findings) - blocks
    if blocks:
        result.status, result.summary = BLOCK, plural(blocks, "blocker")
        if warnings:
            result.summary += f", {plural(warnings, 'warning')}"
    elif warnings:
        result.status, result.summary = WARN, plural(warnings, "warning")
