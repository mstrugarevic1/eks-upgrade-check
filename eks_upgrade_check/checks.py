"""The 14 readiness checks. Each check takes a Snapshot and returns a Result.

Checks make no API calls and read the time only from Snapshot.scanned_at.
"""

import re
from dataclasses import dataclass, field
from datetime import UTC, datetime, timedelta

from kubernetes.utils.quantity import parse_quantity

from eks_upgrade_check.collect import (
    AMI_PARAMETERS,
    AWSUnavailable,
    CallError,
    NodeClass,
    NodeGroup,
    Snapshot,
    cluster_subnet_ids,
    error_code,
    one_line,
    parse_version,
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

SUPPORT_WARN_BEFORE = timedelta(days=90)
MAX_INSIGHT_RESOURCES = 5
PENDING_GRACE = timedelta(minutes=5)  # pods are often Pending for a short time
STUCK_AFTER = timedelta(minutes=30)  # how long an object may stay Terminating
MAX_REASON = 100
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
    """One problem with one resource."""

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
    replicas: int
    available: int
    labels: dict[str, str]  # pod labels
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
    """Round to minutes and format like Go: 2h0m0s, 10m0s."""
    minutes = int(duration.total_seconds() / 60 + 0.5)
    if minutes < 60:
        return f"{minutes}m0s"
    return f"{minutes // 60}h{minutes % 60}m0s"


def workloads(snap: Snapshot) -> list[Workload]:
    """Return the Deployments and StatefulSets."""
    result = []
    for kind, objects in (("Deployment", snap.deployments), ("StatefulSet", snap.stateful_sets)):
        for obj in objects:
            template = obj["spec"].get("template", {})
            result.append(Workload(
                kind=kind,
                namespace=obj["metadata"]["namespace"],
                name=obj["metadata"]["name"],
                replicas=obj["spec"].get("replicas", 1),  # not set means 1
                available=obj.get("status", {}).get("availableReplicas", 0),
                labels=labels_of(template),
                pod_spec=template.get("spec", {}),
            ))
    return result


# --- Version and support ---


def check_version(snap: Snapshot) -> Result:
    info = snap.versions.get(snap.current, {})
    standard_end = info.get("endOfStandardSupportDate")
    extended_end = info.get("endOfExtendedSupportDate")
    now = snap.scanned_at
    if not standard_end:
        return Result(f"{snap.current}, EKS returned no support dates")
    if extended_end and now > extended_end:
        message = f"extended support ended {day(extended_end)}"
        fix = "EKS upgrades clusters automatically after extended support ends. Upgrade now."
    elif now > standard_end:
        message = f"in extended support since {day(standard_end)} (extra cost), ends {day(extended_end)}"
        fix = (
            "Upgrade to a version in standard support. If that version is more than one minor away, "
            "repeat the upgrade one minor version at a time."
        )
    elif standard_end - now < SUPPORT_WARN_BEFORE:
        message = f"standard support ends {day(standard_end)}"
        fix = "Plan the upgrade before standard support ends."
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
            f"cluster status {snap.cluster.get('status', '')}",
            "EKS rejects a version update in this status. If an update is running, wait until it finishes. "
            "Otherwise check the cluster health issues in the EKS console.",
            DOCS_UPDATE_CLUSTER,
        ))
    for group in snap.node_groups:
        if group.status != "ACTIVE":
            findings.append(Finding(
                WARN, "Node group", group.name,
                f"node group status {group.status}",
                "If an update is running, wait until it finishes. Otherwise fix the health issues listed here, "
                "or with aws eks describe-nodegroup, before the upgrade.",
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
            WARN, "Upgrade Insights", snap.target,
            f"EKS returned no upgrade insights for {snap.target}",
            "EKS refreshes insights once a day. Check again later, or start a refresh with "
            f"aws eks start-insights-refresh --cluster-name {snap.cluster_name}.",
            DOCS_INSIGHTS,
        )])
    findings = []
    for insight in snap.insights:
        if insight.status == "PASSING":
            continue
        message = insight.reason
        if insight.status == "UNKNOWN":
            message = "EKS could not evaluate this insight"
            if insight.reason:
                message += f": {insight.reason}"
        findings.append(Finding(
            BLOCK if insight.status == "ERROR" else WARN,
            "Insight", f'"{insight.name}"', message, insight.recommendation, DOCS_INSIGHTS,
            details=insight_details(insight.resources, insight.deprecations),
        ))
    passing = len(snap.insights) - len(findings)
    return Result(f"{passing} of {len(snap.insights)} passing for {snap.target}", findings)


def insight_details(resources: list[str], deprecations: list[dict]) -> list[str]:
    """List the affected resources, the deprecated APIs and the clients that call them."""
    details = resources[:MAX_INSIGHT_RESOURCES]
    if len(resources) > MAX_INSIGHT_RESOURCES:
        details.append(f"+{len(resources) - MAX_INSIGHT_RESOURCES} more")
    for deprecation in deprecations:
        usage, replacement = deprecation.get("usage", ""), deprecation.get("replacedWith")
        details.append(f"{usage} → {replacement}" if replacement else f"{usage} (no replacement)")
        for stat in deprecation.get("clientStats", []):
            requests = stat.get("numberOfRequestsLast30Days", 0)
            details.append(f"  {stat.get('userAgent', '')}: {requests} requests in the last 30 days")
    return details


# --- Node health ---


def check_nodes(snap: Snapshot) -> Result:
    findings = []
    for node in snap.nodes:
        name = node["metadata"]["name"]
        if not node_ready(node):
            findings.append(Finding(
                WARN, "Node", name, "status NotReady",
                f"Check the conditions and events with kubectl describe node {name}. Fix or replace the node; "
                "its pods need capacity elsewhere during the upgrade.",
                DOCS_DEBUG_CLUSTER,
            ))
        if node.get("spec", {}).get("unschedulable"):
            findings.append(Finding(
                WARN, "Node", name, "node is cordoned",
                "New pods are not scheduled here, so drained pods have less room. "
                f"Run kubectl uncordon {name}, or drain and remove the node.",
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
    """Tell whether a node is not in a managed node group, Karpenter, Auto Mode or Fargate."""
    labels = labels_of(node)
    return not (NODEGROUP_LABEL in labels or NODEPOOL_LABEL in labels or COMPUTE_TYPE_LABEL in labels)


# --- Pinned workloads ---


def check_pinning(snap: Snapshot) -> Result:
    """Find workloads that cannot follow their pods to replacement nodes.

    Pins to a node group or NodePool are listed in the upgrade steps instead.
    """
    findings = []
    for workload in workloads(snap):
        hosts = node_pins(workload.pod_spec, HOSTNAME_LABEL)
        if hosts:
            findings.append(Finding(
                WARN, workload.kind, workload.name,
                f"pinned to node {', '.join(hosts)}; replacement nodes get new names, so its pods stay Pending",
                "Remove the hostname constraint (nodeName, nodeSelector or required node affinity) before the "
                "upgrade. If the pods need certain nodes, use a label that replacement nodes also get.",
                DOCS_ASSIGN_PODS,
                namespace=workload.namespace,
            ))
    return Result("no workload pinned to a hostname", findings)


def node_pins(pod_spec: dict, label: str) -> list[str]:
    """Return the values of a node label that a pod spec requires."""
    values = set()
    if label == HOSTNAME_LABEL and pod_spec.get("nodeName"):
        values.add(pod_spec["nodeName"])
    selector = pod_spec.get("nodeSelector") or {}
    if label in selector:
        values.add(selector[label])
    affinity = (pod_spec.get("affinity") or {}).get("nodeAffinity") or {}
    required = affinity.get("requiredDuringSchedulingIgnoredDuringExecution") or {}
    terms = required.get("nodeSelectorTerms") or []
    if len(terms) == 1:  # several terms are ORed, so none of them pins the pod
        for expression in terms[0].get("matchExpressions") or []:
            if expression["key"] == label and expression["operator"] == "In":
                values.update(expression["values"])
    return sorted(values)


# --- Drain blockers ---


def check_drain(snap: Snapshot) -> Result:
    """Find what blocks node drains: PDBs, pods covered by several PDBs, bare pods.

    PDB problems are only warnings when EKS Auto Mode manages the nodes.
    """
    level, suffix = BLOCK, ""
    if only_auto_mode(snap):
        level, suffix = WARN, "; this delays EKS Auto Mode node replacement"
    pods = [pod for pod in snap.pods if drainable(pod)]
    overlaps = pdb_overlaps(snap, pods)

    findings = bare_pod_findings(pods)
    findings += blocking_pdb_findings(snap, overlaps, level, suffix)
    findings += overlap_findings(overlaps, level, suffix)
    if not snap.pdbs:
        return Result("no PodDisruptionBudgets", findings)
    return Result(f"{plural(len(snap.pdbs), 'PDB')}, all allow disruptions", findings)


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


def pdb_overlaps(snap: Snapshot, pods: list[dict]) -> dict[tuple, list[str]]:
    """Group pods covered by several PDBs: (namespace, PDB names) -> pod names."""
    overlaps = {}
    for pod in pods:
        namespace = pod["metadata"]["namespace"]
        names = [pdb["metadata"]["name"] for pdb in snap.pdbs if pdb_covers(pdb, namespace, labels_of(pod))]
        if len(names) > 1:
            overlaps.setdefault((namespace, tuple(names)), []).append(pod["metadata"]["name"])
    return overlaps


def bare_pod_findings(pods: list[dict]) -> list[Finding]:
    findings = []
    for pod in pods:
        if not pod["metadata"].get("ownerReferences"):
            findings.append(Finding(
                WARN, "Pod", pod["metadata"]["name"],
                "pod has no controller; a drain deletes it and nothing recreates it",
                "Run it as a Deployment, StatefulSet or Job. If it is temporary, delete it or recreate it "
                "after the upgrade.",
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
        findings.append(Finding(
            level, "PodDisruptionBudget", name,
            f"{pdb_rule(pdb)} with {healthy} healthy of {expected} expected pods allows 0 disruptions{suffix}",
            pdb_fix(pdb),
            DOCS_PDB,
            namespace=namespace,
        ))
    return findings


def overlap_findings(overlaps: dict, level: str, suffix: str) -> list[Finding]:
    """Return one finding per set of PDBs, on the first pod."""
    findings = []
    for (namespace, pdb_names), pod_names in overlaps.items():
        covered, evict = "covered by", "evict it"
        if len(pod_names) > 1:
            covered = f"this and {plural(len(pod_names) - 1, 'other pod')} are covered by"
            evict = "evict them"
        findings.append(Finding(
            level, "Pod", pod_names[0],
            f"{covered} {len(pdb_names)} PodDisruptionBudgets ({', '.join(pdb_names)}); "
            f"the eviction API refuses to {evict}{suffix}",
            "Change the PDB selectors so each pod is covered by one PDB, or delete the PDB that is not needed.",
            DOCS_PDB,
            namespace=namespace,
        ))
    return findings


def pdb_blocks(pdb: dict) -> bool:
    status = pdb.get("status", {})
    return status.get("expectedPods", 0) > 0 and status.get("disruptionsAllowed", 0) == 0


def pdb_limits(pdb: dict) -> tuple[str, str]:
    """Return minAvailable and maxUnavailable as text, "" when not set."""
    min_available = pdb["spec"].get("minAvailable")
    max_unavailable = pdb["spec"].get("maxUnavailable")
    return (
        "" if min_available is None else str(min_available),
        "" if max_unavailable is None else str(max_unavailable),
    )


def pdb_rule(pdb: dict) -> str:
    min_available, max_unavailable = pdb_limits(pdb)
    if min_available:
        return f"minAvailable={min_available}"
    if max_unavailable:
        return f"maxUnavailable={max_unavailable}"
    return "PDB"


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
        fix = (
            "Set maxUnavailable to 1 or more. "
            f"Adding replicas does not help while it is {max_unavailable}."
        )
    elif min_available == "100%":
        fix = (
            "Lower minAvailable, or use maxUnavailable: 1 instead. "
            "Adding replicas does not help while it is 100%."
        )
    elif healthy < expected:
        return (
            "Fix the pods that are not healthy first. "
            "If the PDB still allows 0 disruptions, relax it or add replicas."
        )
    elif min_available:
        fix = "Lower minAvailable, or add replicas so that more pods run than it requires."
    else:
        return "Run the scan again; if it still allows 0 disruptions, check the PDB with kubectl describe pdb."
    if expected == 1:
        fix += " With 1 replica, the application is unavailable while its pod moves."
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


def blocked_by_pdb(snap: Snapshot, namespace: str, labels: dict[str, str]) -> bool:
    """Tell whether pods with these labels are covered by a PDB that allows no disruptions."""
    for pdb in snap.pdbs:
        if pdb_blocks(pdb) and pdb_covers(pdb, namespace, labels):
            return True
    return False


# --- Workload health ---


def check_workloads(snap: Snapshot) -> Result:
    findings = []
    for deployment in snap.deployments:
        findings += unavailable_deployment(deployment)
    for pod in snap.pods:
        findings += unhealthy_pod(snap, pod)
    for namespace in snap.namespaces:
        findings += stuck_namespace(snap, namespace)
    return Result("no unavailable, crashlooping, pending or stuck workloads", findings)


def unavailable_deployment(deployment: dict) -> list[Finding]:
    replicas = deployment["spec"].get("replicas", 0)
    if replicas == 0 or deployment.get("status", {}).get("availableReplicas", 0) > 0:
        return []
    return [Finding(
        WARN, "Deployment", deployment["metadata"]["name"],
        f"0 of {replicas} replicas available",
        "Check it with kubectl describe deployment and the events of its pods. Fix it, or scale it to 0 if it "
        "is not used, so problems caused by the upgrade are easy to tell apart.",
        DOCS_DEBUG_PODS,
        namespace=deployment["metadata"]["namespace"],
    )]


def unhealthy_pod(snap: Snapshot, pod: dict) -> list[Finding]:
    """Find a crashloop, and a pod that is stuck in Terminating or Pending."""
    meta = pod["metadata"]
    findings = []
    if crash_looping(pod):
        findings.append(Finding(
            WARN, "Pod", meta["name"], "container in CrashLoopBackOff",
            "Read the logs of the crashed container with kubectl logs --previous and fix the crash before the "
            "upgrade. A crashing pod can also keep a PDB at 0 allowed disruptions.",
            DOCS_DEBUG_PODS, namespace=meta["namespace"],
        ))
    if meta.get("deletionTimestamp"):
        terminating = age(snap, meta["deletionTimestamp"])
        if terminating > STUCK_AFTER:
            message = f"Terminating for {format_age(terminating)}"
            if pod.get("spec", {}).get("nodeName"):
                message += f" on node {pod['spec']['nodeName']}"
            if meta.get("finalizers"):
                message += f"; finalizers: {', '.join(meta['finalizers'])}"
            findings.append(Finding(
                WARN, "Pod", meta["name"], message,
                "Check that the node is running and that the controller that owns the finalizers works; stuck "
                "pods also stall drains. Force-delete the pod only when you are sure it no longer runs.",
                DOCS_FINALIZERS, namespace=meta["namespace"],
            ))
    elif pod.get("status", {}).get("phase") == "Pending" and age(snap, meta["creationTimestamp"]) > PENDING_GRACE:
        findings.append(Finding(
            WARN, "Pod", meta["name"], f"pod Pending for {format_age(age(snap, meta['creationTimestamp']))}",
            "Read the events with kubectl describe pod. Common causes are too little free CPU or memory, node "
            "selectors, taints and unbound volumes. Drained pods can fail to schedule for the same reason.",
            DOCS_DEBUG_PODS, namespace=meta["namespace"],
        ))
    return findings


def crash_looping(pod: dict) -> bool:
    status = pod.get("status", {})
    containers = (status.get("initContainerStatuses") or []) + (status.get("containerStatuses") or [])
    for container in containers:
        waiting = container.get("state", {}).get("waiting") or {}
        if waiting.get("reason") == "CrashLoopBackOff":
            return True
    return False


def stuck_namespace(snap: Snapshot, namespace: dict) -> list[Finding]:
    deleted_at = namespace["metadata"].get("deletionTimestamp")
    if not deleted_at or age(snap, deleted_at) <= STUCK_AFTER:
        return []
    message = f"Terminating for {format_age(age(snap, deleted_at))}"
    for condition in namespace.get("status", {}).get("conditions") or []:
        if condition["status"] == "True" and condition.get("message"):
            message += f"; {condition['message']}"
    return [Finding(
        WARN, "Namespace", namespace["metadata"]["name"], message,
        "Look for remaining resources with finalizers, and for an unavailable API service with kubectl get "
        "apiservices. Fix the controller that removes the finalizers. Removing them by hand can leave resources "
        "behind, such as load balancers.",
        DOCS_FINALIZERS,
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
        kind = webhook.kind.removesuffix("WebhookConfiguration").lower()
        findings.append(Finding(
            WARN, webhook.kind, webhook.config,
            f"fail-closed {kind} webhook {webhook.name}, service {webhook.service} has no ready endpoints",
            "Until the service has a ready pod, the API server rejects every request this webhook matches, which "
            "can include new pods. Fix the pods behind the service. If that is not possible, set failurePolicy: "
            "Ignore for the upgrade; requests then pass without this webhook, so set it back afterwards.",
            DOCS_WEBHOOKS,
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
    """Check managed add-on health and self-managed core add-on versions.

    Managed add-on compatibility is covered by Upgrade Insights.
    """
    findings = []
    for addon in snap.addons:
        if addon.status != "ACTIVE":
            findings.append(Finding(
                WARN, "Add-on", addon.name, f"add-on status {addon.status}",
                f"Run aws eks describe-addon --cluster-name {snap.cluster_name} --addon-name {addon.name} "
                "and fix the issues under health before the upgrade.",
                DOCS_UPDATE_ADDON,
            ))
    for addon in snap.self_managed_addons:
        if not parse_version(addon.tag):
            message = "cannot parse version from image tag"
            fix = f"Check compatibility with Kubernetes {snap.target} manually."
        elif base_version(addon.tag) not in [base_version(version) for version in addon.compatible]:
            message = f"version is not listed as compatible with Kubernetes {snap.target}"
            fix = (
                "EKS does not update self-managed add-ons. "
                f"Update the image (default for {snap.target}: {addon.default})."
            )
        else:
            continue
        findings.append(Finding(
            WARN, "Self-managed add-on", f"{addon.name} {addon.tag}".strip(), message, fix, DOCS_ADDONS
        ))
    summary = f"{len(snap.addons)} managed, {len(snap.self_managed_addons)} self-managed, all compatible"
    return Result(summary, findings)


def base_version(version: str) -> str:
    """Drop the build suffix: v1.31.2-minimal-eksbuild.3 becomes v1.31.2."""
    return version.split("-")[0]


# --- Node AMIs ---


def check_amis(snap: Snapshot) -> Result:
    if not snap.node_groups:
        return Result("no managed node groups")
    findings = []
    for group in snap.node_groups:
        if group.target_release_missing:
            findings.append(Finding(
                WARN, "Node group", group.name,
                f"no {group.ami_type} release published for Kubernetes {snap.target}",
                "The AMI type of a node group can't be changed. Create a new node group with a supported AMI "
                "type, such as AL2023 or Bottlerocket, move the workloads and delete the old one.",
                DOCS_AL2,
            ))
    unknown = len([group for group in snap.node_groups if group.ami_type not in AMI_PARAMETERS])
    summary = f"AMI published for {snap.target} for every node group"
    if unknown:
        known = plural(len(snap.node_groups) - unknown, "node group")
        summary = (
            f"AMI published for {snap.target} for {known}; "
            f"{unknown} with a custom or other AMI type (see upgrade steps)"
        )
    return Result(summary, findings)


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
        message = f'cannot parse Karpenter version from image tag "{karpenter.tag}"'
        fix = (
            "Find the installed version and compare it with the minimum for Kubernetes "
            f"{target} in the compatibility matrix."
        )
    elif not minimum:
        message = f"no Karpenter compatibility data for Kubernetes {target}"
        fix = f"Check the minimum Karpenter version for {target} in the compatibility matrix before the upgrade."
    elif installed < parse_version(minimum):
        level = BLOCK
        message = f"Karpenter {version_tag(karpenter.tag)}; Kubernetes {target} requires Karpenter {minimum} or newer"
        fix = (
            f"Upgrade Karpenter to {minimum} or newer before the control plane. Read the upgrade guide for every "
            "minor version in between; some change CRDs or IAM permissions."
        )
    else:
        return []
    return [Finding(level, "Deployment", karpenter.name, message, fix, DOCS_KARPENTER, namespace=karpenter.namespace)]


def node_class_findings(node_class: NodeClass, target: str) -> list[Finding]:
    """Find EC2NodeClasses with an AMI that does not follow the upgrade."""
    if no_al2_ami(node_class, target):
        return [Finding(
            BLOCK, "EC2NodeClass", node_class.name,
            f"uses {', '.join(node_class.ami_terms)}; EKS publishes no AL2 AMI for Kubernetes {target}",
            "Change amiSelectorTerms to AL2023 or Bottlerocket, such as alias al2023@latest, before the upgrade. "
            "Custom userData written for AL2 must be changed too.",
            DOCS_AL2,
        )]
    if pinned_ami(node_class):
        return [Finding(
            WARN, "EC2NodeClass", node_class.name,
            f"AMI is pinned; update it for Kubernetes {target}",
            f"Karpenter keeps using this AMI after the upgrade. Select an AMI built for {target}, or an alias such "
            "as al2023@latest. With @latest, nodes are also replaced when a new AMI is released.",
            DOCS_KARPENTER_AMI,
        )]
    return []


def no_al2_ami(node_class: NodeClass, target: str) -> bool:
    """Tell whether it uses an AL2 alias and the target has no AL2 AMI.

    1.32 is the last version with one:
    https://docs.aws.amazon.com/eks/latest/userguide/eks-ami-deprecation-faqs.html
    """
    uses_al2 = any(term.startswith("al2@") for term in node_class.ami_terms)
    return uses_al2 and parse_version(target) > parse_version("1.32")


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
        f"{resource} in use {used} of limit {limit} ({percent:.0f}%); drift replacement may stall",
        "Karpenter starts replacement nodes before it removes the old ones, and both count toward the limit. "
        f"Raise spec.limits.{resource} before the upgrade.",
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
                f"rolling update can start up to {estimate.surge} nodes × {estimate.ips_per_node} IPs = "
                f"{estimate.needed}; the subnets of {group.name} have {estimate.free} free",
                "New nodes start before the old ones are removed, so both need IPs. Free IPs in these subnets. The "
                "estimate is the highest number of new nodes; with VPC CNI prefix delegation it is too high.",
                DOCS_NODE_UPDATE,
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
            f"no cluster subnet has {MIN_CLUSTER_SUBNET_IPS} free IPs for the control plane upgrade",
            "EKS creates new network interfaces in these subnets during the upgrade, and the update fails without "
            "free IPs. Delete unused network interfaces, or switch to other subnets with "
            "aws eks update-cluster-config.",
            DOCS_SUBNETS,
        )]
    findings = []
    for subnet_id in low:
        findings.append(Finding(
            WARN, "Subnet", subnet_id,
            f"cluster subnet has {free_ips(snap, subnet_id)} free IPs (EKS needs up to {MIN_CLUSTER_SUBNET_IPS})",
            "EKS may place its new network interfaces in any cluster subnet. Delete unused network interfaces in "
            "this subnet, or replace it with aws eks update-cluster-config.",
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
        f"{snap.enis} of {snap.eni_quota:.0f} network interfaces in {snap.region} used",
        "New nodes need network interfaces during the upgrade. Delete unused ones, or request an increase of "
        "Network interfaces per Region in Service Quotas before the upgrade.",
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
                f"profile status {profile.get('status', '')}",
                "Wait if the profile is being created or deleted. If it failed, check it with "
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
    ("Node health", ["nodes"], check_nodes),
    ("Pinned workloads", ["deployments", "statefulsets"], check_pinning),
    ("Drain blockers", ["pdbs", "pods", "deployments", "statefulsets"], check_drain),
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
        result.check = name
        results.append(result)
    return results


def finish(result: Result) -> None:
    """Sort the findings, and set status and summary from them."""
    result.findings.sort(key=lambda finding: (finding.namespace, finding.name))
    blocks = len([finding for finding in result.findings if finding.level == BLOCK])
    warnings = len(result.findings) - blocks
    if blocks:
        result.status, result.summary = BLOCK, plural(blocks, "blocker")
        if warnings:
            result.summary += f", {plural(warnings, 'warning')}"
    elif warnings:
        result.status, result.summary = WARN, plural(warnings, "warning")


def reason(error: Exception) -> str:
    """Shorten an error to one line; the full error is in the -v log.

    An API error becomes its code and the call, such as "Forbidden (list pods)".
    """
    if isinstance(error, AWSUnavailable):
        return "no AWS access (see CLUSTER)"
    if isinstance(error, CallError) and error_code(error.error):
        return f"{error_code(error.error)} ({error.call})"
    return one_line(str(error), MAX_REASON)
