"""Reads everything the checks need from Kubernetes and AWS into one Snapshot.

All calls are read-only: get, list and describe. Kubernetes objects are kept as the
same JSON that "kubectl get -o json" prints.
"""

import json
import logging
import os
import re
import shutil
import signal
import ssl
import time
from contextlib import contextmanager, redirect_stderr
from dataclasses import dataclass, field, replace
from datetime import UTC, datetime
from socket import gaierror
from typing import Any
from urllib.parse import urlsplit

import boto3
import urllib3
import yaml
from botocore.config import Config
from botocore.exceptions import (
    BotoCoreError,
    ClientError,
    HTTPClientError,
    NoAuthTokenError,
    NoCredentialsError,
    PartialCredentialsError,
    ProfileNotFound,
    SSOTokenLoadError,
)
from botocore.exceptions import ConnectionError as AWSConnectionError
from kubernetes import client, config
from kubernetes.client.exceptions import ApiException

log = logging.getLogger("eks_upgrade_check")

# A source is a group of API calls. When one of its calls fails, the error is stored in
# Snapshot.errors and the checks that need the source are not run.
AWS_SOURCES = [
    "eks-cluster", "eks-versions", "insights", "addons", "nodegroups",
    "amis", "fargate", "subnets", "eni-quota",
]

KUBE_REQUEST_TIMEOUT = 30  # seconds
FIRST_CALL_TIMEOUT = 10  # seconds
MAX_REASON = 100

# v1.32.5-eks-5d4a308. A release name such as v1.33.1-eks-1-33-5 is EKS Distro or EKS Anywhere.
EKS_VERSION = re.compile(r"v[0-9]+\.[0-9]+\.[0-9]+-eks-[0-9a-f]+")

# https://docs.aws.amazon.com/eks/latest/userguide/cluster-endpoint.html
EKS_API_DOMAINS = (".eks.amazonaws.com", ".api.aws", ".amazonwebservices.com.cn", ".eks.amazonaws.com.cn")

# EKS add-on name, and the kube-system workload that runs it.
CORE_ADDONS = [
    ("coredns", "Deployment", "coredns"),
    ("kube-proxy", "DaemonSet", "kube-proxy"),
    ("vpc-cni", "DaemonSet", "aws-node"),
]

# Public SSM parameters with the recommended AMI release per AMI type.
AMI_PARAMETERS = {
    "AL2023_x86_64_STANDARD": "/aws/service/eks/optimized-ami/{}/amazon-linux-2023/x86_64/standard/recommended/release_version",
    "AL2023_ARM_64_STANDARD": "/aws/service/eks/optimized-ami/{}/amazon-linux-2023/arm64/standard/recommended/release_version",
    "AL2_x86_64": "/aws/service/eks/optimized-ami/{}/amazon-linux-2/recommended/release_version",
    "AL2_ARM_64": "/aws/service/eks/optimized-ami/{}/amazon-linux-2-arm64/recommended/release_version",
    "BOTTLEROCKET_x86_64": "/aws/service/bottlerocket/aws-k8s-{}/x86_64/latest/image_version",
    "BOTTLEROCKET_ARM_64": "/aws/service/bottlerocket/aws-k8s-{}/arm64/latest/image_version",
}

# "Network interfaces per Region" in the vpc service.
ENI_QUOTA_SERVICE = "vpc"
ENI_QUOTA_CODE = "L-DF5E4CA3"


# --- Data ---


@dataclass
class Insight:
    """An EKS upgrade insight. The last three fields are set only when it is not passing."""

    name: str
    status: str  # PASSING, WARNING, ERROR or UNKNOWN
    reason: str = ""
    last_refresh: datetime | None = None
    recommendation: str = ""
    resources: list[str] = field(default_factory=list)
    deprecations: list[dict] = field(default_factory=list)  # deprecationDetails from AWS


@dataclass
class Addon:
    """An EKS managed add-on."""

    name: str
    version: str
    status: str = "ACTIVE"
    configured: bool = False  # has custom configuration values
    default: str = ""  # default version for the target
    latest: str = ""  # newest version compatible with the target


@dataclass
class SelfManagedAddon:
    """A core add-on installed without EKS managed add-ons."""

    name: str
    tag: str  # image tag
    compatible: list[str] = field(default_factory=list)
    default: str = ""  # default version for the target


@dataclass
class NodeGroup:
    """An EKS managed node group."""

    name: str
    ami_type: str = ""
    release_version: str = ""
    status: str = "ACTIVE"
    health_issues: list[str] = field(default_factory=list)  # "code: message"
    subnets: list[str] = field(default_factory=list)
    desired_size: int = 0
    max_unavailable: int = 0  # 0 when not set
    max_unavailable_percentage: int = 0  # 0 when not set
    target_release: str = ""  # recommended AMI release for the target; "" when unknown
    target_release_missing: bool = False  # AWS publishes no release for the target


@dataclass
class Subnet:
    az: str = ""
    free: int = 0


@dataclass
class Webhook:
    """A fail-closed admission webhook."""

    kind: str  # ValidatingWebhookConfiguration or MutatingWebhookConfiguration
    config: str
    name: str
    service: str = ""  # "namespace/name"; "" for a webhook with a URL
    ready_endpoints: int = 0


@dataclass
class NodePool:
    name: str
    limits: dict[str, str] = field(default_factory=dict)
    used: dict[str, str] = field(default_factory=dict)


@dataclass
class NodeClass:
    """A Karpenter EC2NodeClass. ami_terms holds the alias, the AMI ID or "selector"."""

    name: str
    ami_terms: list[str] = field(default_factory=list)


@dataclass
class Karpenter:
    namespace: str
    name: str
    tag: str  # image tag of the controller
    node_pools: list[NodePool] = field(default_factory=list)
    node_classes: list[NodeClass] = field(default_factory=list)


@dataclass
class Snapshot:
    """The state of one cluster at scanned_at."""

    scanned_at: datetime
    current: str  # "1.34"
    target: str = ""  # "" when the cluster is already on the latest version
    latest: str = ""  # "" when unknown
    context: str = ""
    cluster_name: str = ""
    region: str = ""

    # AWS
    aws_identity: dict | None = None  # account and arn
    aws_error: str = ""  # why AWS could not be used
    cluster: dict | None = None  # eks:DescribeCluster
    versions: dict[str, dict] = field(default_factory=dict)  # eks:DescribeClusterVersions
    insights: list[Insight] = field(default_factory=list)
    addons: list[Addon] = field(default_factory=list)
    self_managed_addons: list[SelfManagedAddon] = field(default_factory=list)
    node_groups: list[NodeGroup] = field(default_factory=list)
    fargate_profiles: list[dict] = field(default_factory=list)  # eks:DescribeFargateProfile
    subnets: dict[str, Subnet] = field(default_factory=dict)
    enis: int = 0
    eni_quota: float = 0

    # Kubernetes
    nodes: list[dict] = field(default_factory=list)
    pods: list[dict] = field(default_factory=list)
    deployments: list[dict] = field(default_factory=list)
    stateful_sets: list[dict] = field(default_factory=list)
    pdbs: list[dict] = field(default_factory=list)
    namespaces: list[dict] = field(default_factory=list)
    webhooks: list[Webhook] = field(default_factory=list)
    karpenter: Karpenter | None = None  # None when Karpenter is not installed

    errors: dict[str, Exception] = field(default_factory=dict)  # source -> first error

    def failed(self, *sources: str) -> Exception | None:
        """Return the error of the first source that failed, or None."""
        for source in sources:
            if source in self.errors:
                return self.errors[source]
        return None


@dataclass
class KubeContext:
    """The kubeconfig context that is scanned."""

    name: str
    cluster: str  # name of the cluster entry
    server: str
    aws_profile: str = ""  # profile of the login command


@dataclass
class Clients:
    """API clients for one scan. The AWS clients stay None until AWS is set up."""

    deadline: float  # time.monotonic() value at which the scan must stop
    kube: Any = None
    sts: Any = None
    eks: Any = None
    ec2: Any = None
    quotas: Any = None
    ssm: Any = None


# --- Errors ---


class ScanError(Exception):
    """The scan cannot run at all: exit code 3 and one line on stderr."""


class ScanTimeout(Exception):
    def __str__(self) -> str:
        return "scan timeout exceeded"


class AWSUnavailable(Exception):
    """No AWS call can succeed, so none is made after it."""


class CallError(Exception):
    """A failed API call. call is the IAM action for AWS calls."""

    def __init__(self, call: str, error: Exception):
        super().__init__(call, error)
        self.call = call
        self.error = error

    def __str__(self) -> str:
        return f"{self.call}: {error_text(self.error)}"


API_ERRORS = (
    ApiException, BotoCoreError, ClientError, ScanTimeout,
    urllib3.exceptions.HTTPError, OSError, ValueError,
)


def kube_status(err: ApiException) -> dict:
    """Return the Status object that the API server sends with an error."""
    try:
        status = json.loads(err.body or "")
    except ValueError:
        status = {}
    return status if isinstance(status, dict) else {}


def error_text(err: Exception) -> str:
    if isinstance(err, ApiException):
        return kube_status(err).get("message") or f"{err.status} {err.reason}"
    if isinstance(err, urllib3.exceptions.MaxRetryError):
        return str(err.reason)
    return str(err)


def error_code(err: Exception) -> str:
    """Return the short code of an API error, such as AccessDeniedException, or ""."""
    if isinstance(err, ClientError):
        return err.response["Error"]["Code"]
    if isinstance(err, ApiException) and err.status:
        return kube_status(err).get("reason") or str(err.reason).replace(" ", "")
    return ""


NO_CREDENTIALS_ERRORS = (
    NoAuthTokenError, NoCredentialsError, PartialCredentialsError, ProfileNotFound, SSOTokenLoadError,
)


def aws_problem(err: Exception) -> str:
    """Tell why the AWS credentials could not be used."""
    if isinstance(err, (AWSConnectionError, HTTPClientError, ScanTimeout)):
        return "cannot reach AWS"
    if "expired" in f"{error_code(err)} {err}".lower():
        return "AWS credentials expired"
    if isinstance(err, NO_CREDENTIALS_ERRORS):
        return "no AWS credentials"
    return "AWS credentials not valid"


def connection_problem(err: BaseException) -> str:
    """Tell in a few words why the cluster gave no usable answer."""
    if isinstance(err, ApiException) and err.status:
        return f"server error {err.status}" if err.status >= 500 else f"HTTP status {err.status}"
    causes = []  # the libraries wrap the error of the socket
    while err and err not in causes:
        causes.append(err)
        wrapped = getattr(err, "reason", None)
        err = wrapped if isinstance(wrapped, BaseException) else err.__cause__ or err.__context__
    for kind, text in (
        (urllib3.exceptions.ProxyError, "proxy not reachable"),
        (gaierror, "server name not found"),
        (ConnectionRefusedError, "connection refused"),
        (ssl.SSLCertVerificationError, "certificate not trusted"),
        ((ScanTimeout, TimeoutError, urllib3.exceptions.ReadTimeoutError), "connection timed out"),
        (ssl.SSLError, "TLS error"),
        ((ConnectionError, urllib3.exceptions.ProtocolError), "connection closed"),
        (urllib3.exceptions.NewConnectionError, "network not reachable"),
    ):
        if any(isinstance(cause, kind) for cause in causes):
            return text
    return "no valid answer from the server"


def reason(error: Exception) -> str:
    """Shorten an error to one line; the full error is in the -v log.

    An API error becomes its code and the call, such as "Forbidden (list pods)". An error that
    fails every call has no call in it, so that the report prints it once.
    """
    if not isinstance(error, CallError):
        return one_line(str(error), MAX_REASON)
    cause, code = error.error, error_code(error.error)
    if isinstance(cause, ScanTimeout):
        return str(cause)
    if isinstance(cause, (BotoCoreError, ClientError)):
        problem = aws_problem(cause)
        if problem != "AWS credentials not valid":  # here that only means any other error
            return problem
    if code:
        return f"{code} ({error.call})"
    if isinstance(cause, (BotoCoreError, ValueError)):
        return one_line(str(error), MAX_REASON)
    return f"cannot reach the cluster: {connection_problem(cause)}"


def one_line(text: str, limit: int) -> str:
    """Return the first line of text, cut to at most limit characters."""
    line = text.strip().split("\n")[0]
    if len(line) > limit:
        return line[: limit - 1] + "…"
    return line


# --- Versions and names ---

GENERIC_VERSION = re.compile(r"\s*v?((?:0|[1-9][0-9]*)(?:\.[0-9]+)+)")
SEMANTIC_VERSION = re.compile(
    r"\s*v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
    r"(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z.-]+)?\s*"
)


def parse_version(text: str) -> tuple[int, ...] | None:
    """Parse the leading numbers: "v1.9.0-rc1" and "1.9" both become (1, 9, 0)."""
    match = GENERIC_VERSION.match(text)
    if not match:
        return None
    numbers = [int(part) for part in match[1].split(".")]
    while len(numbers) < 3:
        numbers.append(0)
    return tuple(numbers)


def parse_semver(text: str) -> tuple | None:
    """Parse a version such as v1.19.2-eksbuild.1 into a tuple that sorts like semver."""
    match = SEMANTIC_VERSION.fullmatch(text)
    if not match:
        return None
    major, minor, patch, suffix = match.groups()
    numbers = (int(major), int(minor), int(patch))
    if suffix is None:
        return numbers, 1, ()  # a version without a suffix is newer than one with a suffix
    parts = []
    for part in suffix.split("."):
        parts.append((0, int(part), "") if part.isdigit() else (1, 0, part))
    return numbers, 0, tuple(parts)


def newest_version(versions: list[str]) -> str:
    valid = [version for version in versions if parse_semver(version)]
    return max(valid, key=parse_semver, default="")


def minor_version(text: str) -> str:
    """Return "1.35" for "v1.35.2-eks-abc"."""
    numbers = parse_version(text)
    if not numbers:
        raise ScanError(f'parse server version "{text}": not a version')
    return f"{numbers[0]}.{numbers[1]}"


def validate_target(target: str) -> None:
    if not re.fullmatch(r"[0-9]+\.[0-9]+", target) or not parse_version(target):
        raise ScanError(f'--target-version "{target}" is not a valid major.minor version')


def pick_target(current: str, requested: str) -> str:
    """Return the target version; without a requested one it is current + 1."""
    major, minor, _ = parse_version(current)
    next_version = f"{major}.{minor + 1}"
    if not requested:
        return next_version
    validate_target(requested)
    if parse_version(requested) <= parse_version(current):
        raise ScanError(f"cluster is on {current}; --target-version must be newer")
    if parse_version(requested) > parse_version(next_version):
        raise ScanError(f"EKS upgrades one minor version at a time; the next version is {next_version}")
    return next_version


def parse_cluster_name(kube_cluster: str) -> tuple[str, str, str]:
    """Return EKS name, region and account ID of a kubeconfig cluster entry.

    aws-cli writes an ARN; eksctl writes a name without an account ID.
    """
    # arn:aws:eks:eu-west-1:123456789012:cluster/prod
    if kube_cluster.startswith("arn:"):
        parts = kube_cluster.split(":", 5)
        if len(parts) == 6 and parts[2] == "eks" and parts[5].startswith("cluster/"):
            return parts[5].removeprefix("cluster/"), parts[3], parts[4]
        return "", "", ""
    # prod.eu-west-1.eksctl.io
    if kube_cluster.endswith(".eksctl.io"):
        name, _, region = kube_cluster.removesuffix(".eksctl.io").rpartition(".")
        if name:
            return name, region, ""
    return "", "", ""


def image_tag(image: str) -> str:
    """Return the tag of an image reference, without the digest."""
    last_part = image.split("@")[0].split("/")[-1]
    return last_part.partition(":")[2]


# --- API calls ---


def raise_timeout(signum, frame):
    raise ScanTimeout


@contextmanager
def time_limit(deadline: float):
    """Raise ScanTimeout at the deadline, even while a network call is blocked."""
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise ScanTimeout
    signal.signal(signal.SIGALRM, raise_timeout)
    signal.setitimer(signal.ITIMER_REAL, remaining)
    try:
        yield
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)


def api_call(clients: Clients, call: str, func, *args, **kwargs):
    """Run one API call, log it, and turn any API error into a CallError."""
    start = time.monotonic()
    try:
        with time_limit(clients.deadline):
            result = func(*args, **kwargs)
    except API_ERRORS as err:
        # The libraries can wrap the timeout in an error of their own.
        error = ScanTimeout() if time.monotonic() >= clients.deadline else err
        log_call(call, 0, start, error)
        raise CallError(call, error) from err
    log_call(call, len(result) if isinstance(result, list) else 1, start)
    return result


def log_call(call: str, items: int, start: float, error: Exception | None = None) -> None:
    line = f'msg="api call" call="{call}" items={items} duration={round((time.monotonic() - start) * 1000)}ms'
    if error:
        line += f" error={json.dumps(error_text(error), ensure_ascii=False)}"
    log.debug(line)


def read_json(method, *args, **params) -> dict:
    response = method(*args, _preload_content=False, _request_timeout=KUBE_REQUEST_TIMEOUT, **params)
    return json.loads(response.data)


def list_items(method, *args, **params) -> list[dict]:
    return read_json(method, *args, **params).get("items") or []


def read_pages(service, operation: str, key: str, **params) -> list:
    """Read every page of an AWS list call."""
    items = []
    for page in service.get_paginator(operation).paginate(**params):
        items.extend(page.get(key) or [])
    return items


# --- Scan ---


def collect(context: str, target: str, cluster_name: str, region: str, timeout: float) -> Snapshot:
    """Read the cluster. Raises ScanError when it can't be reached or the target is invalid.

    Every other failure goes into Snapshot.errors.
    """
    clients = Clients(deadline=time.monotonic() + timeout)
    kube = connect_kube(clients, context, region)
    scanned_at = datetime.now(UTC)
    current = server_version(clients, kube, region)
    snap = Snapshot(scanned_at, current, pick_target(current, target), context=kube.name)

    kube_name, kube_region, account = parse_cluster_name(kube.cluster)
    snap.cluster_name = cluster_name or kube_name
    snap.region = region or kube_region
    if snap.cluster_name != kube_name:
        account = ""  # the kubeconfig ARN is for another cluster

    try:
        connect_aws(snap, clients)
        check_identity(snap, clients, account)
        run_source("eks-cluster", collect_cluster, snap, clients)
    except AWSUnavailable as err:
        mark_aws_unavailable(snap, err)
    check_same_cluster(snap, kube, from_flags=(snap.cluster_name, snap.region) != (kube_name, kube_region))
    collect_sources(snap, clients, explicit_target=target != "")
    return snap


def check_same_cluster(snap: Snapshot, kube: KubeContext, from_flags: bool) -> None:
    """Stop when the kubeconfig context and the EKS cluster are not the same cluster."""
    if not snap.cluster_name:
        return
    error = snap.failed("eks-cluster")
    if isinstance(error, CallError) and error_code(error.error) == "ResourceNotFoundException":
        account = snap.aws_identity["account"]
        raise ScanError(f"EKS cluster {snap.cluster_name} not found in {snap.region} (account {account})")
    if error:
        if from_flags:  # nothing else ties the context to this cluster
            raise ScanError(
                f"cannot verify that context {kube.name} is EKS cluster {snap.cluster_name}: {reason(error)}"
            )
        return
    server, endpoint = host_name(kube.server), host_name(snap.cluster.get("endpoint", ""))
    if server.endswith(EKS_API_DOMAINS) and endpoint.endswith(EKS_API_DOMAINS):
        same = server == endpoint
    else:  # a tunnel or a proxy; the version changes during an update
        same = snap.cluster.get("status") != "ACTIVE" or snap.cluster.get("version") == snap.current
    if not same:
        raise ScanError(f"context {kube.name} and EKS cluster {snap.cluster_name} are different clusters")


def host_name(url: str) -> str:
    return (urlsplit(url).hostname or "").rstrip(".")


def mark_aws_unavailable(snap: Snapshot, err: AWSUnavailable) -> None:
    snap.aws_error = str(err)
    for source in AWS_SOURCES:
        snap.errors[source] = err


def collect_sources(snap: Snapshot, clients: Clients, explicit_target: bool) -> None:
    """Run every collector, one after the other."""
    if not snap.aws_error:
        run_source("eks-versions", collect_versions, snap, clients)
        check_latest(snap, explicit_target)

    run_source("nodes", collect_nodes, snap, clients)
    run_source("pods", collect_pods, snap, clients)
    run_source("deployments", collect_deployments, snap, clients)
    run_source("statefulsets", collect_stateful_sets, snap, clients)
    run_source("pdbs", collect_pdbs, snap, clients)
    run_source("namespaces", collect_namespaces, snap, clients)
    run_source("webhooks", collect_webhooks, snap, clients)
    run_source("karpenter", collect_karpenter, snap, clients)
    if snap.aws_error:
        return

    run_source("nodegroups", collect_node_groups, snap, clients)
    run_source("fargate", collect_fargate, snap, clients)
    run_source("subnets", collect_subnets, snap, clients)
    run_source("eni-quota", collect_eni_quota, snap, clients)
    if not snap.target:
        return  # nothing to upgrade, so the data for the target is not needed
    run_source("insights", collect_insights, snap, clients)
    run_source("addons", collect_addons, snap, clients)
    run_source("amis", collect_amis, snap, clients)


def run_source(source: str, collector, snap: Snapshot, clients: Clients) -> None:
    """Run one collector. A failed call fails only this source; the scan goes on."""
    try:
        collector(snap, clients)
    except CallError as err:
        snap.errors[source] = err


def check_latest(snap: Snapshot, explicit_target: bool) -> None:
    """Clear the target when EKS does not offer it yet, or fail when the user asked for it."""
    if not snap.latest or parse_version(snap.target) <= parse_version(snap.latest):
        return
    if explicit_target:
        raise ScanError(f"{snap.target} is not available on EKS yet (latest: {snap.latest})")
    snap.target = ""


# --- Kubernetes ---


def read_kubeconfig() -> dict:
    """Merge the kubeconfig files like kubectl does: the first file with a value wins."""
    merged = {"current-context": "", "contexts": {}, "clusters": {}, "users": {}, "files": {}}
    for path in (os.environ.get("KUBECONFIG") or "~/.kube/config").split(os.pathsep):
        path = os.path.expanduser(path)
        if not os.path.exists(path):
            continue
        content = read_kubeconfig_file(path)
        merged["current-context"] = merged["current-context"] or content.get("current-context") or ""
        for section, key in (("contexts", "context"), ("clusters", "cluster"), ("users", "user")):
            entries = content.get(section) or []
            if not isinstance(entries, list):
                raise ScanError(f"kubeconfig {path}: {section} is not a list")
            for entry in entries:
                if not isinstance(entry, dict) or not isinstance(entry.get("name"), str):
                    raise ScanError(f"kubeconfig {path}: an entry in {section} has no name")
                value = entry.get(key) or {}
                if not isinstance(value, dict):
                    raise ScanError(f"kubeconfig {path}: {key} {entry['name']} has the wrong structure")
                if section == "contexts":
                    merged["files"].setdefault(entry["name"], path)
                merged[section].setdefault(entry["name"], value)
    return merged


def read_kubeconfig_file(path: str) -> dict:
    try:
        with open(path, encoding="utf-8") as file:
            content = yaml.safe_load(file)
    except OSError as err:
        raise ScanError(f"kubeconfig {path}: {(err.strerror or 'cannot be read').lower()}") from err
    except (yaml.YAMLError, ValueError) as err:
        log.debug(f"read kubeconfig: {err}")
        raise ScanError(f"kubeconfig {path}: not valid YAML") from err
    if content is None:
        raise ScanError(f"kubeconfig {path}: the file is empty")
    if not isinstance(content, dict) or not isinstance(content.get("current-context") or "", str):
        raise ScanError(f"kubeconfig {path}: wrong structure")
    return content


def context_entry(kubeconfig: dict, context: str, key: str) -> tuple[str, dict]:
    """Return name and content of the cluster or user of a context."""
    file, name = kubeconfig["files"][context], kubeconfig["contexts"][context].get(key)
    if not name or not isinstance(name, str):
        raise ScanError(f"kubeconfig {file}: context {context} has no {key}")
    if name not in kubeconfig[f"{key}s"]:
        raise ScanError(f"kubeconfig {file}: {key} {name} of context {context} not found")
    return name, kubeconfig[f"{key}s"][name]


def connect_kube(clients: Clients, context: str, region: str) -> KubeContext:
    """Create the Kubernetes client, which also runs the login command of the kubeconfig."""
    kubeconfig = read_kubeconfig()
    context = context or kubeconfig["current-context"]
    if not context:
        raise ScanError("no current context in the kubeconfig")
    if context not in kubeconfig["contexts"]:
        raise ScanError(f'context "{context}" not found in kubeconfig')
    file = kubeconfig["files"][context]
    cluster_name, cluster = context_entry(kubeconfig, context, "cluster")
    user_name, user = context_entry(kubeconfig, context, "user")
    if not cluster.get("server") or not isinstance(cluster["server"], str):
        raise ScanError(f"kubeconfig {file}: cluster {cluster_name} has no server")
    login = user.get("exec")
    if "exec" in user and not (isinstance(login, dict) and isinstance(login.get("command"), str)):
        raise ScanError(f"kubeconfig {file}: user {user_name} has no login command")
    kube = KubeContext(context, cluster_name, cluster["server"], login_profile(login) if login else "")

    settings = client.Configuration()
    # Retry only when the server asks for it with a Retry-After header.
    settings.retries = urllib3.Retry(total=10, connect=0, read=0, other=0)
    try:
        with time_limit(clients.deadline), hidden_stderr():
            clients.kube = config.new_client_from_config(
                context=context, client_configuration=settings, persist_config=False
            )
    except ScanTimeout as err:
        raise ScanError(f"not logged in to the cluster (context {context}): login timed out") from err
    except (config.ConfigException, OSError, ValueError) as err:
        raise ScanError(f"kubeconfig {file}: {one_line(str(err), MAX_REASON)}") from err
    except (AttributeError, KeyError, TypeError) as err:
        raise ScanError(f"kubeconfig {file}: wrong structure") from err
    clients.kube.user_agent = "eks-upgrade-check"

    # The library only logs a failed login command, such as aws eks get-token, and would
    # go on as an anonymous user.
    if login and not settings.api_key and not settings.cert_file:
        if time.monotonic() >= clients.deadline:
            raise ScanError(f"not logged in to the cluster (context {context}): login timed out")
        if not command_exists(login, os.path.dirname(file)):
            raise ScanError(
                f'not logged in to the cluster (context {context}): command "{login["command"]}" not found'
            )
        raise login_error(clients, kube, region)
    return kube


@contextmanager
def hidden_stderr():
    """Hide what the login command prints to the terminal, except with -v."""
    if log.isEnabledFor(logging.DEBUG):
        yield
        return
    with open(os.devnull, "w") as devnull, redirect_stderr(devnull):
        yield


def login_environment(login: dict) -> dict[str, str]:
    """Return the environment variables that the kubeconfig sets for the login command."""
    items = login.get("env")
    if not isinstance(items, list):
        return {}
    return {item["name"]: str(item.get("value")) for item in items if isinstance(item, dict) and "name" in item}


def login_profile(login: dict) -> str:
    """Return the AWS profile of the login command; --profile wins over AWS_PROFILE."""
    args = login.get("args")
    args = [str(arg) for arg in args] if isinstance(args, list) else []
    for index, arg in enumerate(args):
        if arg.startswith("--profile="):
            return arg.removeprefix("--profile=")
        if arg == "--profile" and index + 1 < len(args):
            return args[index + 1]
    return login_environment(login).get("AWS_PROFILE", "")


def command_exists(login: dict, folder: str) -> bool:
    command = login["command"]
    if "/" in command:  # relative to the kubeconfig file
        command = os.path.join(folder, command)
    return shutil.which(command, path=login_environment(login).get("PATH")) is not None


def login_error(clients: Clients, kube: KubeContext, region: str, forbidden: bool = False) -> ScanError:
    """Tell a missing AWS login apart from an identity without access to the cluster."""
    try:
        session = boto3.Session(
            profile_name=kube.aws_profile or None, region_name=region or parse_cluster_name(kube.cluster)[1] or None
        )
        # The region is not known for every kubeconfig, and any region returns the identity.
        sts = session.client(
            "sts", region_name=session.region_name or "us-east-1", config=Config(retries={"mode": "standard"})
        )
        identity = api_call(first_call(clients), "sts:GetCallerIdentity", sts.get_caller_identity)
    except CallError as err:
        problem = aws_problem(err.error)
    except (BotoCoreError, ValueError) as err:
        log.debug(f"AWS setup: {err}")
        problem = aws_problem(err)
    else:
        return ScanError(f"no access to the cluster (context {kube.name}): {identity['Arn']}")
    if forbidden:  # the cluster knows the user, so the login itself worked
        return ScanError(f"no access to the cluster (context {kube.name})")
    return ScanError(f"not logged in to the cluster (context {kube.name}): {problem}")


def first_call(clients: Clients) -> Clients:
    """Return the clients with a short deadline, for a call that shows if a server can be reached."""
    return replace(clients, deadline=min(clients.deadline, time.monotonic() + FIRST_CALL_TIMEOUT))


def server_version(clients: Clients, kube: KubeContext, region: str) -> str:
    """Return the minor version. Raises ScanError when it is not an Amazon EKS cluster."""
    try:
        info = api_call(first_call(clients), "get /version", read_json, client.VersionApi(clients.kube).get_code)
    except CallError as err:
        status = err.error.status if isinstance(err.error, ApiException) else 0
        if status in (401, 403):
            raise login_error(clients, kube, region, forbidden=status == 403) from err
        problem = connection_problem(err.error)
        raise ScanError(f"cannot reach the cluster (context {kube.name}): {problem}") from err
    version = str(info.get("gitVersion", "unknown")) if isinstance(info, dict) else "unknown"
    if not EKS_VERSION.fullmatch(version):
        raise ScanError(f"not an EKS cluster (context {kube.name}, version {version})")
    return minor_version(version)


def collect_nodes(snap: Snapshot, clients: Clients) -> None:
    core = client.CoreV1Api(clients.kube)
    snap.nodes = api_call(clients, "list nodes", list_items, core.list_node)


def collect_pods(snap: Snapshot, clients: Clients) -> None:
    core = client.CoreV1Api(clients.kube)
    snap.pods = api_call(clients, "list pods", list_items, core.list_pod_for_all_namespaces)


def collect_deployments(snap: Snapshot, clients: Clients) -> None:
    apps = client.AppsV1Api(clients.kube)
    snap.deployments = api_call(clients, "list deployments", list_items, apps.list_deployment_for_all_namespaces)


def collect_stateful_sets(snap: Snapshot, clients: Clients) -> None:
    apps = client.AppsV1Api(clients.kube)
    snap.stateful_sets = api_call(clients, "list statefulsets", list_items, apps.list_stateful_set_for_all_namespaces)


def collect_pdbs(snap: Snapshot, clients: Clients) -> None:
    policy = client.PolicyV1Api(clients.kube)
    snap.pdbs = api_call(
        clients, "list poddisruptionbudgets", list_items, policy.list_pod_disruption_budget_for_all_namespaces
    )


def collect_namespaces(snap: Snapshot, clients: Clients) -> None:
    core = client.CoreV1Api(clients.kube)
    snap.namespaces = api_call(clients, "list namespaces", list_items, core.list_namespace)


def collect_webhooks(snap: Snapshot, clients: Clients) -> None:
    """Read the fail-closed webhooks and count the ready endpoints of their services."""
    admission = client.AdmissionregistrationV1Api(clients.kube)
    validating = api_call(
        clients, "list validatingwebhookconfigurations", list_items, admission.list_validating_webhook_configuration
    )
    mutating = api_call(
        clients, "list mutatingwebhookconfigurations", list_items, admission.list_mutating_webhook_configuration
    )
    webhooks = fail_closed_webhooks("ValidatingWebhookConfiguration", validating)
    webhooks += fail_closed_webhooks("MutatingWebhookConfiguration", mutating)

    ready = {}  # service -> ready endpoints, so each service is read once
    for webhook in webhooks:
        if not webhook.service:
            continue
        if webhook.service not in ready:
            ready[webhook.service] = count_ready_endpoints(clients, webhook.service)
        webhook.ready_endpoints = ready[webhook.service]
    snap.webhooks = webhooks


def fail_closed_webhooks(kind: str, configurations: list[dict]) -> list[Webhook]:
    webhooks = []
    for configuration in configurations:
        for hook in configuration.get("webhooks") or []:
            if hook.get("failurePolicy", "Fail") != "Fail":
                continue
            webhook = Webhook(kind, configuration["metadata"]["name"], hook["name"])
            service = hook["clientConfig"].get("service")
            if service:
                webhook.service = f"{service['namespace']}/{service['name']}"
            webhooks.append(webhook)
    return webhooks


def count_ready_endpoints(clients: Clients, service: str) -> int:
    namespace, name = service.split("/")
    slices = api_call(
        clients, f"list endpointslices {service}", list_items,
        client.DiscoveryV1Api(clients.kube).list_namespaced_endpoint_slice,
        namespace, label_selector=f"kubernetes.io/service-name={name}",
    )
    count = 0
    for endpoint_slice in slices:
        for endpoint in endpoint_slice.get("endpoints") or []:
            if (endpoint.get("conditions") or {}).get("ready", True):  # not set means ready
                count += 1
    return count


def collect_karpenter(snap: Snapshot, clients: Clients) -> None:
    """Find the Karpenter Deployment and read its NodePools and EC2NodeClasses."""
    for deployment in snap.deployments:
        meta = deployment["metadata"]
        containers = deployment["spec"]["template"]["spec"].get("containers")
        if (meta.get("labels") or {}).get("app.kubernetes.io/name") == "karpenter" and containers:
            snap.karpenter = Karpenter(meta["namespace"], meta["name"], image_tag(containers[0]["image"]))
            break
    if not snap.karpenter:
        return

    for item in list_custom_objects(clients, "karpenter.sh", "nodepools"):
        limits = (item.get("spec") or {}).get("limits") or {}
        used = (item.get("status") or {}).get("resources") or {}
        snap.karpenter.node_pools.append(NodePool(item["metadata"]["name"], text_values(limits), text_values(used)))
    for item in list_custom_objects(clients, "karpenter.k8s.aws", "ec2nodeclasses"):
        terms = (item.get("spec") or {}).get("amiSelectorTerms") or []
        ami_terms = [term.get("alias") or term.get("id") or "selector" for term in terms]
        snap.karpenter.node_classes.append(NodeClass(item["metadata"]["name"], ami_terms))


def list_custom_objects(clients: Clients, group: str, plural: str) -> list[dict]:
    """List custom resources. A missing CRD (404) means an empty list."""
    custom = client.CustomObjectsApi(clients.kube)
    try:
        return api_call(clients, f"list {plural}", list_items, custom.list_cluster_custom_object, group, "v1", plural)
    except CallError as err:
        if is_not_found(err):
            return []
        raise


def is_not_found(err: CallError) -> bool:
    return isinstance(err.error, ApiException) and err.error.status == 404


def text_values(quantities: dict) -> dict[str, str]:
    """Return the values as text; YAML allows both cpu: 1000 and cpu: "1000"."""
    return {name: str(value) for name, value in quantities.items()}


# --- AWS ---


def connect_aws(snap: Snapshot, clients: Clients) -> None:
    """Create the AWS clients with the default credential chain. Makes no API call."""
    if not snap.cluster_name or not snap.region:
        raise AWSUnavailable("EKS cluster name or region not known")
    settings = Config(retries={"mode": "standard"})
    try:
        session = boto3.Session(region_name=snap.region)
        clients.sts = session.client("sts", config=settings)
        clients.eks = session.client("eks", config=settings)
        clients.ec2 = session.client("ec2", config=settings)
        clients.quotas = session.client("service-quotas", config=settings)
        clients.ssm = session.client("ssm", config=settings)
    except (BotoCoreError, ValueError) as err:
        log.debug(f"AWS setup: {err}")
        raise AWSUnavailable(aws_problem(err)) from err


def check_identity(snap: Snapshot, clients: Clients, cluster_account: str) -> None:
    """Check that the credentials work and belong to the cluster's account.

    sts:GetCallerIdentity needs no IAM permission, so it fails only for bad credentials.
    """
    try:
        identity = api_call(clients, "sts:GetCallerIdentity", clients.sts.get_caller_identity)
    except CallError as err:
        raise AWSUnavailable(aws_problem(err.error)) from err
    account = identity["Account"]
    if cluster_account and account != cluster_account:
        raise AWSUnavailable(
            f"AWS credentials are for account {account}, the cluster is in account {cluster_account}"
        )
    snap.aws_identity = {"account": account, "arn": identity["Arn"]}


def collect_versions(snap: Snapshot, clients: Clients) -> None:
    """Read the support dates of every EKS version and find the latest version."""
    versions = api_call(
        clients, "eks:DescribeClusterVersions", read_pages, clients.eks,
        "describe_cluster_versions", "clusterVersions", clusterType="eks", includeAll=True,
    )
    for info in versions:
        if parse_version(info["clusterVersion"]):
            snap.versions[info["clusterVersion"]] = info
    if not snap.versions:
        snap.errors["eks-versions"] = ValueError("EKS returned no cluster versions")
        return
    snap.latest = max(snap.versions, key=parse_version)


def collect_cluster(snap: Snapshot, clients: Clients) -> None:
    response = api_call(clients, "eks:DescribeCluster", clients.eks.describe_cluster, name=snap.cluster_name)
    snap.cluster = response["cluster"]


def collect_node_groups(snap: Snapshot, clients: Clients) -> None:
    names = api_call(
        clients, "eks:ListNodegroups", read_pages, clients.eks,
        "list_nodegroups", "nodegroups", clusterName=snap.cluster_name,
    )
    for name in names:
        response = api_call(
            clients, "eks:DescribeNodegroup", clients.eks.describe_nodegroup,
            clusterName=snap.cluster_name, nodegroupName=name,
        )
        snap.node_groups.append(node_group(name, response["nodegroup"]))


def node_group(name: str, data: dict) -> NodeGroup:
    issues = data.get("health", {}).get("issues", [])
    update = data.get("updateConfig", {})
    return NodeGroup(
        name=name,
        ami_type=data.get("amiType", ""),
        release_version=data.get("releaseVersion", ""),
        status=data.get("status", ""),
        health_issues=[f"{issue.get('code', '')}: {issue.get('message', '')}" for issue in issues],
        subnets=data.get("subnets", []),
        desired_size=data.get("scalingConfig", {}).get("desiredSize", 0),
        max_unavailable=update.get("maxUnavailable", 0),
        max_unavailable_percentage=update.get("maxUnavailablePercentage", 0),
    )


def collect_fargate(snap: Snapshot, clients: Clients) -> None:
    names = api_call(
        clients, "eks:ListFargateProfiles", read_pages, clients.eks,
        "list_fargate_profiles", "fargateProfileNames", clusterName=snap.cluster_name,
    )
    for name in names:
        response = api_call(
            clients, "eks:DescribeFargateProfile", clients.eks.describe_fargate_profile,
            clusterName=snap.cluster_name, fargateProfileName=name,
        )
        snap.fargate_profiles.append(response["fargateProfile"])


def cluster_subnet_ids(snap: Snapshot) -> list[str]:
    return ((snap.cluster or {}).get("resourcesVpcConfig") or {}).get("subnetIds") or []


def collect_subnets(snap: Snapshot, clients: Clients) -> None:
    """Read the subnets of the cluster and of the node groups."""
    ids = set(cluster_subnet_ids(snap))
    for group in snap.node_groups:
        ids.update(group.subnets)
    if not ids:
        return
    subnets = api_call(
        clients, "ec2:DescribeSubnets", read_pages, clients.ec2,
        "describe_subnets", "Subnets", SubnetIds=sorted(ids),
    )
    for subnet in subnets:
        snap.subnets[subnet["SubnetId"]] = Subnet(
            subnet.get("AvailabilityZone", ""), subnet.get("AvailableIpAddressCount", 0)
        )


def collect_eni_quota(snap: Snapshot, clients: Clients) -> None:
    snap.eni_quota = api_call(clients, "servicequotas:GetServiceQuota", read_eni_quota, clients.quotas)
    interfaces = api_call(
        clients, "ec2:DescribeNetworkInterfaces", read_pages, clients.ec2,
        "describe_network_interfaces", "NetworkInterfaces", PaginationConfig={"PageSize": 1000},
    )
    snap.enis = len(interfaces)


def read_eni_quota(quotas) -> float:
    response = quotas.get_service_quota(ServiceCode=ENI_QUOTA_SERVICE, QuotaCode=ENI_QUOTA_CODE)
    value = response.get("Quota", {}).get("Value")
    if value is None:
        raise ValueError("no quota value returned")
    return value


def collect_insights(snap: Snapshot, clients: Clients) -> None:
    """Read the upgrade insights for the target, with details for those not passing."""
    summaries = api_call(
        clients, "eks:ListInsights", read_pages, clients.eks, "list_insights", "insights",
        clusterName=snap.cluster_name,
        filter={"categories": ["UPGRADE_READINESS"], "kubernetesVersions": [snap.target]},
    )
    for summary in summaries:
        status = summary.get("insightStatus", {})
        insight = Insight(
            name=summary.get("name", ""),
            status=status.get("status", ""),
            reason=status.get("reason", ""),
            last_refresh=summary.get("lastRefreshTime"),
        )
        if insight.status != "PASSING":
            response = api_call(
                clients, "eks:DescribeInsight", clients.eks.describe_insight,
                clusterName=snap.cluster_name, id=summary["id"],
            )
            add_insight_details(insight, response.get("insight", {}))
        snap.insights.append(insight)


def add_insight_details(insight: Insight, details: dict) -> None:
    insight.recommendation = details.get("recommendation", "")
    for resource in details.get("resources", []):
        if resource.get("insightStatus", {}).get("status") != "PASSING":
            insight.resources.append(resource.get("kubernetesResourceUri") or resource.get("arn", ""))
    insight.deprecations = details.get("categorySpecificSummary", {}).get("deprecationDetails", [])


def collect_addons(snap: Snapshot, clients: Clients) -> None:
    """Read the managed add-ons, then the core add-ons that EKS does not manage."""
    names = api_call(
        clients, "eks:ListAddons", read_pages, clients.eks, "list_addons", "addons", clusterName=snap.cluster_name
    )
    for name in names:
        response = api_call(
            clients, "eks:DescribeAddon", clients.eks.describe_addon, clusterName=snap.cluster_name, addonName=name
        )
        compatible, default = addon_versions(clients, name, snap.target)
        snap.addons.append(Addon(
            name=name,
            version=response["addon"].get("addonVersion", ""),
            status=response["addon"].get("status", ""),
            configured=bool(response["addon"].get("configurationValues")),
            default=default,
            latest=newest_version(compatible),
        ))
    for addon, kind, workload in CORE_ADDONS:
        if addon in names:
            continue
        tag = core_addon_tag(clients, kind, workload)
        if tag is None:
            continue
        compatible, default = addon_versions(clients, addon, snap.target)
        snap.self_managed_addons.append(SelfManagedAddon(addon, tag, compatible, default))


def core_addon_tag(clients: Clients, kind: str, name: str) -> str | None:
    """Return the image tag of a kube-system workload, or None when it does not exist."""
    apps = client.AppsV1Api(clients.kube)
    method = apps.read_namespaced_deployment if kind == "Deployment" else apps.read_namespaced_daemon_set
    try:
        workload = api_call(clients, f"get {kind.lower()} kube-system/{name}", read_json, method, name, "kube-system")
    except CallError as err:
        if is_not_found(err):
            return None
        raise
    containers = workload["spec"]["template"]["spec"]["containers"]
    for container in containers:
        if container["name"] == name:
            return image_tag(container["image"])
    return image_tag(containers[0]["image"])


def addon_versions(clients: Clients, name: str, target: str) -> tuple[list[str], str]:
    """Return the add-on versions compatible with the target, and the default one."""
    addons = api_call(
        clients, "eks:DescribeAddonVersions", read_pages, clients.eks,
        "describe_addon_versions", "addons", addonName=name, kubernetesVersion=target,
    )
    versions, default = [], ""
    for addon in addons:
        for info in addon.get("addonVersions", []):
            versions.append(info["addonVersion"])
            for compatibility in info.get("compatibilities", []):
                if compatibility.get("defaultVersion") and compatibility.get("clusterVersion") == target:
                    default = info["addonVersion"]
    return versions, default


def collect_amis(snap: Snapshot, clients: Clients) -> None:
    """Read the recommended AMI release for the target for each known AMI type."""
    for group in snap.node_groups:
        if group.ami_type not in AMI_PARAMETERS:
            continue
        name = AMI_PARAMETERS[group.ami_type].format(snap.target)
        try:
            response = api_call(clients, "ssm:GetParameter", clients.ssm.get_parameter, Name=name)
            group.target_release = response["Parameter"]["Value"]
        except CallError as err:
            if error_code(err.error) != "ParameterNotFound":
                raise
            group.target_release_missing = True
