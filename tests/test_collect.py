"""Kubernetes calls go to a local HTTP server and AWS calls to botocore's Stubber."""

import json
import logging
import ssl
import subprocess
import sys
import threading
import time
from datetime import UTC, datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import unquote, urlsplit

import boto3
import pytest
from botocore.exceptions import (
    EndpointConnectionError,
    NoCredentialsError,
    ProfileNotFound,
    UnauthorizedSSOTokenError,
)
from botocore.stub import Stubber
from kubernetes import client

from eks_upgrade_check import cli, collect
from eks_upgrade_check.collect import (
    AWS_SOURCES,
    AWSUnavailable,
    CallError,
    Clients,
    KubeContext,
    NodeGroup,
    ScanError,
    Snapshot,
)

APPS = "/apis/apps/v1"
ADMISSION = "/apis/admissionregistration.k8s.io/v1"
SLICES = "/apis/discovery.k8s.io/v1/namespaces/policy/endpointslices"
NODE_POOLS = "/apis/karpenter.sh/v1/nodepools"
NODE_CLASSES = "/apis/karpenter.k8s.aws/v1/ec2nodeclasses"
KUBE_LISTS = [
    "/api/v1/nodes", "/api/v1/pods", "/api/v1/namespaces", f"{APPS}/deployments", f"{APPS}/statefulsets",
    "/apis/policy/v1/poddisruptionbudgets",
    f"{ADMISSION}/validatingwebhookconfigurations", f"{ADMISSION}/mutatingwebhookconfigurations",
]


class FakeKube(ThreadingHTTPServer):
    """Answers GET requests from the responses dict; every other path is a 404."""

    daemon_threads = True

    def __init__(self):
        super().__init__(("127.0.0.1", 0), FakeKubeHandler)
        self.responses = {}
        self.requests = []
        self.stopped = threading.Event()

    def items(self, path, *objects):
        self.responses[path] = (200, {"items": list(objects)})

    def denied(self, path):
        self.responses[path] = (403, {"kind": "Status", "reason": "Forbidden", "message": "access denied"})


class FakeKubeHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.server.requests.append(self.path)
        path = urlsplit(self.path).path.rstrip("/")
        not_found = (404, {"kind": "Status", "reason": "NotFound", "message": "not found"})
        status, body = self.server.responses.get(path, not_found)
        if body == "hang":
            self.server.stopped.wait(10)
            return
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps(body).encode())

    def do_POST(self):
        """Answer sts:GetCallerIdentity, the only POST request of the tests."""
        self.rfile.read(int(self.headers["Content-Length"]))
        status, body = self.server.responses["sts"]
        self.send_response(status)
        self.send_header("Content-Type", "text/xml")
        self.end_headers()
        self.wfile.write(body.encode())

    def log_message(self, *args):
        pass


@pytest.fixture
def kube():
    server = FakeKube()
    for path in KUBE_LISTS:
        server.items(path)
    threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()
    yield server
    server.stopped.set()
    server.shutdown()
    server.server_close()


@pytest.fixture
def clients(kube):
    """Clients with fake credentials; a call without a stubbed response would raise."""
    session = boto3.Session(
        aws_access_key_id="test", aws_secret_access_key="test", aws_session_token="test", region_name="eu-west-1"
    )
    return Clients(
        deadline=time.monotonic() + 30,
        kube=client.ApiClient(client.Configuration(host=f"http://127.0.0.1:{kube.server_port}")),
        sts=session.client("sts"),
        eks=session.client("eks"),
        ec2=session.client("ec2"),
        quotas=session.client("service-quotas"),
        ssm=session.client("ssm"),
    )


@pytest.fixture
def snap():
    return Snapshot(datetime.now(UTC), "1.29", "1.30", cluster_name="prod", region="eu-west-1")


def deployment(name, namespace="kube-system", image="", labels=None) -> dict:
    return {
        "metadata": {"name": name, "namespace": namespace, "labels": labels or {}},
        "spec": {"template": {"spec": {"containers": [{"name": name, "image": image}]}}},
    }


# --- Kubernetes ---


def test_failed_call_fails_only_its_source(kube, clients, snap):
    kube.items("/api/v1/nodes", {"metadata": {"name": "a"}})
    kube.denied("/api/v1/pods")
    snap.aws_error = "no AWS"
    collect.collect_sources(snap, clients, explicit_target=False)
    assert list(snap.errors) == ["pods"]
    assert str(snap.errors["pods"]) == "list pods: access denied"
    assert collect.error_code(snap.errors["pods"].error) == "Forbidden"
    assert len(snap.nodes) == 1


PROD = KubeContext("prod", "prod", "https://127.0.0.1")


def test_server_version(kube, clients):
    kube.responses["/version"] = (200, {"gitVersion": "v1.35.2-eks-abc123"})
    assert collect.server_version(clients, PROD, "") == "1.35"


def test_timeout_stops_a_blocked_call(kube, clients, snap):
    kube.responses["/version"] = (200, "hang")
    clients.deadline = time.monotonic() + 0.2
    start = time.monotonic()
    with pytest.raises(ScanError, match=r"cannot reach the cluster \(context prod\): connection timed out"):
        collect.server_version(clients, PROD, "")
    assert time.monotonic() - start < 2

    # After the deadline no other call is made.
    requests = len(kube.requests)
    collect.run_source("nodes", collect.collect_nodes, snap, clients)
    assert str(snap.errors["nodes"]) == "list nodes: scan timeout exceeded"
    assert len(kube.requests) == requests


def test_webhooks(kube, clients, snap):
    service = {"service": {"namespace": "policy", "name": "webhook"}}
    kube.items(f"{ADMISSION}/validatingwebhookconfigurations", {
        "metadata": {"name": "policy"},
        "webhooks": [{"name": "validate.example.com", "failurePolicy": "Fail", "clientConfig": service}],
    })
    kube.items(f"{ADMISSION}/mutatingwebhookconfigurations", {
        "metadata": {"name": "inject"},
        "webhooks": [
            {"name": "mutate.example.com", "clientConfig": service},  # no policy means Fail
            {"name": "optional.example.com", "failurePolicy": "Ignore", "clientConfig": service},
            {"name": "url.example.com", "clientConfig": {"url": "https://example.com"}},
        ],
    })
    kube.items(SLICES, {"endpoints": [{"conditions": {"ready": True}}, {"conditions": {"ready": False}}]})
    collect.collect_webhooks(snap, clients)
    assert [(hook.kind, hook.config, hook.name, hook.service, hook.ready_endpoints) for hook in snap.webhooks] == [
        ("ValidatingWebhookConfiguration", "policy", "validate.example.com", "policy/webhook", 1),
        ("MutatingWebhookConfiguration", "inject", "mutate.example.com", "policy/webhook", 1),
        ("MutatingWebhookConfiguration", "inject", "url.example.com", "", 0),
    ]
    slice_requests = [unquote(path) for path in kube.requests if path.startswith(SLICES)]
    assert slice_requests == [f"{SLICES}?labelSelector=kubernetes.io/service-name=webhook"]


def test_endpoint_slice_without_endpoints(kube, clients):
    kube.items(SLICES, {"endpoints": None})  # what Kubernetes returns for a service without pods
    assert collect.count_ready_endpoints(clients, "policy/webhook") == 0


KARPENTER = deployment(
    "karpenter", image="public.ecr.aws/karpenter/controller:1.9.0@sha256:abc",
    labels={"app.kubernetes.io/name": "karpenter"},
)


def test_karpenter(kube, clients, snap):
    snap.deployments = [KARPENTER]
    kube.items(NODE_POOLS, {
        "metadata": {"name": "default"},
        "spec": {"limits": {"cpu": 1000}},
        "status": {"resources": {"cpu": "950"}},
    })
    kube.items(
        NODE_CLASSES,
        {"metadata": {"name": "latest"}, "spec": {"amiSelectorTerms": [{"alias": "al2023@latest"}]}},
        {"metadata": {"name": "by-id"}, "spec": {"amiSelectorTerms": [{"id": "ami-0123"}]}},
        {"metadata": {"name": "by-tags"}, "spec": {"amiSelectorTerms": [{"tags": {"x": "y"}}]}},
    )
    collect.collect_karpenter(snap, clients)
    assert snap.karpenter.tag == "1.9.0"
    pool = snap.karpenter.node_pools[0]
    assert (pool.name, pool.limits, pool.used) == ("default", {"cpu": "1000"}, {"cpu": "950"})
    assert {item.name: item.ami_terms for item in snap.karpenter.node_classes} == {
        "latest": ["al2023@latest"], "by-id": ["ami-0123"], "by-tags": ["selector"]
    }


def test_karpenter_without_crds(clients, snap):
    snap.deployments = [KARPENTER]
    collect.collect_karpenter(snap, clients)  # the server answers 404
    assert snap.karpenter.node_pools == [] and snap.karpenter.node_classes == []


def test_karpenter_denied(kube, clients, snap):
    snap.deployments = [KARPENTER]
    kube.denied(NODE_POOLS)
    collect.run_source("karpenter", collect.collect_karpenter, snap, clients)
    assert collect.error_code(snap.errors["karpenter"].error) == "Forbidden"


def test_karpenter_not_installed(clients, snap):
    collect.collect_karpenter(snap, clients)
    assert snap.karpenter is None


# --- Kubeconfig ---


def write_kubeconfig(path, contexts, server="http://127.0.0.1:1", current="", user=None, **cluster):
    content = {
        "contexts": [{"name": name, "context": {"cluster": name, "user": "me"}} for name in contexts],
        "clusters": [{"name": name, "cluster": {"server": server, **cluster}} for name in contexts],
        "users": [{"name": "me", "user": user or {}}],
    }
    if current:
        content["current-context"] = current
    path.write_text(json.dumps(content))


def test_kubeconfig_files_are_merged(monkeypatch, tmp_path):
    write_kubeconfig(tmp_path / "one", ["a"], current="a")
    write_kubeconfig(tmp_path / "two", ["b"], current="b")
    monkeypatch.setenv("KUBECONFIG", f"{tmp_path}/one:{tmp_path}/missing:{tmp_path}/two")
    merged = collect.read_kubeconfig()
    assert merged["current-context"] == "a"
    assert list(merged["contexts"]) == ["a", "b"]


# --- AWS identity ---


@pytest.mark.parametrize(("code", "message"), [
    ("ExpiredTokenException", "AWS credentials expired"),
    ("InvalidClientTokenId", "AWS credentials not valid"),
])
def test_invalid_credentials(clients, snap, code, message):
    with Stubber(clients.sts) as sts:
        sts.add_client_error("get_caller_identity", code)
        with pytest.raises(AWSUnavailable, match=message):
            collect.check_identity(snap, clients, "")
    assert snap.aws_identity is None


@pytest.mark.parametrize(("error", "message"), [
    (NoCredentialsError(), "no AWS credentials"),
    (ProfileNotFound(profile="prod"), "no AWS credentials"),
    (UnauthorizedSSOTokenError(), "AWS credentials expired"),
    (EndpointConnectionError(endpoint_url="https://sts.amazonaws.com"), "cannot reach AWS"),
])
def test_aws_problem(error, message):
    assert collect.aws_problem(error) == message


def identity(account) -> dict:
    return {"Account": account, "Arn": f"arn:aws:sts::{account}:assumed-role/admin/miro", "UserId": "x"}


def test_wrong_account(clients, snap):
    with Stubber(clients.sts) as sts:
        sts.add_response("get_caller_identity", identity("111111111111"))
        with pytest.raises(AWSUnavailable) as error:
            collect.check_identity(snap, clients, "222222222222")
    assert str(error.value) == (
        "AWS credentials are for account 111111111111, the cluster is in account 222222222222"
    )


def test_identity(clients, snap):
    with Stubber(clients.sts) as sts:
        sts.add_response("get_caller_identity", identity("123456789012"))
        collect.check_identity(snap, clients, "123456789012")
        assert snap.aws_identity == {
            "account": "123456789012", "arn": "arn:aws:sts::123456789012:assumed-role/admin/miro"
        }
        # The account of an eksctl cluster is not known, so it is not compared.
        sts.add_response("get_caller_identity", identity("1"))
        collect.check_identity(snap, clients, "")


def test_no_aws_call_without_valid_credentials(kube, clients, snap):
    clients.sts = clients.eks = clients.ec2 = clients.quotas = clients.ssm = None  # any use would raise
    error = AWSUnavailable("no AWS credentials")
    collect.mark_aws_unavailable(snap, error)
    collect.collect_sources(snap, clients, explicit_target=False)
    assert snap.errors == {source: error for source in AWS_SOURCES}
    assert len(kube.requests) == len(KUBE_LISTS)  # the Kubernetes calls still run


# --- AWS sources ---


def test_versions(clients, snap):
    arguments = {"clusterType": "eks", "includeAll": True}
    with Stubber(clients.eks) as eks:
        first = [{"clusterVersion": "1.9"}, {"clusterVersion": "1.35"}]
        eks.add_response("describe_cluster_versions", {"clusterVersions": first, "nextToken": "two"}, arguments)
        second = {"clusterVersions": [{"clusterVersion": "1.34"}]}
        eks.add_response("describe_cluster_versions", second, {**arguments, "nextToken": "two"})
        collect.collect_versions(snap, clients)
    assert snap.latest == "1.35"
    assert len(snap.versions) == 3


def test_no_versions(clients, snap):
    with Stubber(clients.eks) as eks:
        eks.add_response("describe_cluster_versions", {"clusterVersions": []})
        collect.collect_versions(snap, clients)
    assert str(snap.errors["eks-versions"]) == "EKS returned no cluster versions"


def test_insights_paging_and_details(clients, snap):
    def summary(insight_id, status):
        return {"id": insight_id, "name": f"insight {insight_id}", "insightStatus": {"status": status}}

    arguments = {
        "clusterName": "prod", "filter": {"categories": ["UPGRADE_READINESS"], "kubernetesVersions": ["1.30"]}
    }
    affected = [{"insightStatus": {"status": "PASSING"}, "kubernetesResourceUri": "/ok"}]
    affected += [{"insightStatus": {"status": "ERROR"}, "kubernetesResourceUri": f"/flow/{n}"} for n in range(5)]
    affected.append({"insightStatus": {"status": "ERROR"}, "arn": "arn:x"})
    deprecation = {
        "usage": "/v1beta3/flowschemas", "replacedWith": "/v1/flowschemas",
        "clientStats": [{"userAgent": "helm/3.14", "numberOfRequestsLast30Days": 12}],
    }
    details = {
        "id": "2", "recommendation": "do the thing", "resources": affected,
        "categorySpecificSummary": {"deprecationDetails": [deprecation]},
    }
    with Stubber(clients.eks) as eks:
        eks.add_response("list_insights", {"insights": [summary("1", "PASSING")], "nextToken": "two"}, arguments)
        eks.add_response("list_insights", {"insights": [summary("2", "ERROR")]}, {**arguments, "nextToken": "two"})
        eks.add_response("describe_insight", {"insight": details}, {"clusterName": "prod", "id": "2"})
        collect.collect_insights(snap, clients)
        eks.assert_no_pending_responses()
    assert [insight.status for insight in snap.insights] == ["PASSING", "ERROR"]
    failing = snap.insights[1]
    assert failing.recommendation == "do the thing"
    assert failing.resources == ["/flow/0", "/flow/1", "/flow/2", "/flow/3", "/flow/4", "arn:x"]
    assert failing.deprecations == [deprecation]


def addon_versions(default, *versions) -> dict:
    infos = []
    for version in versions:
        compatibility = {"clusterVersion": "1.30", "defaultVersion": version == default}
        infos.append({"addonVersion": version, "compatibilities": [compatibility]})
    return {"addons": [{"addonVersions": infos}]}


def test_addons(kube, clients, snap):
    image = "602401143452.dkr.ecr.eu-west-1.amazonaws.com/eks/coredns:v1.11.1-eksbuild.4"
    kube.responses[f"{APPS}/namespaces/kube-system/deployments/coredns"] = (200, deployment("coredns", image=image))
    default = "v1.18.0-eksbuild.1"
    with Stubber(clients.eks) as eks:
        eks.add_response("list_addons", {"addons": ["vpc-cni"]}, {"clusterName": "prod"})
        eks.add_response("describe_addon", {
            "addon": {"addonName": "vpc-cni", "addonVersion": "v1.15.0-eksbuild.1", "status": "ACTIVE"}
        })
        arguments = {"addonName": "vpc-cni", "kubernetesVersion": "1.30"}
        page = addon_versions(default, default, "v1.19.1-eksbuild.2")
        eks.add_response("describe_addon_versions", {**page, "nextToken": "two"}, arguments)
        page = addon_versions(default, "v1.15.0-eksbuild.1")
        eks.add_response("describe_addon_versions", page, {**arguments, "nextToken": "two"})
        eks.add_response("describe_addon_versions", addon_versions(default, default))  # coredns
        collect.collect_addons(snap, clients)
        eks.assert_no_pending_responses()
    addon = snap.addons[0]
    assert (addon.name, addon.version, addon.default, addon.latest, addon.configured) == (
        "vpc-cni", "v1.15.0-eksbuild.1", default, "v1.19.1-eksbuild.2", False
    )
    # kube-proxy does not exist (404), and vpc-cni is managed.
    assert [(item.name, item.tag, item.default) for item in snap.self_managed_addons] == [
        ("coredns", "v1.11.1-eksbuild.4", default)
    ]


def test_node_groups_and_fargate(clients, snap):
    with Stubber(clients.eks) as eks:
        eks.add_response("list_nodegroups", {"nodegroups": ["a"], "nextToken": "two"}, {"clusterName": "prod"})
        eks.add_response("list_nodegroups", {"nodegroups": ["b"]}, {"clusterName": "prod", "nextToken": "two"})
        eks.add_response("describe_nodegroup", {"nodegroup": {
            "amiType": "AL2023_x86_64_STANDARD", "releaseVersion": "1.29.1-1", "status": "DEGRADED",
            "health": {"issues": [{"code": "AccessDenied", "message": "denied"}]},
            "subnets": ["subnet-a"], "scalingConfig": {"desiredSize": 3},
            "updateConfig": {"maxUnavailablePercentage": 33},
        }})
        eks.add_response("describe_nodegroup", {"nodegroup": {"amiType": "CUSTOM", "status": "ACTIVE"}})
        collect.collect_node_groups(snap, clients)
        eks.add_response("list_fargate_profiles", {"fargateProfileNames": ["x"], "nextToken": "two"})
        eks.add_response("list_fargate_profiles", {"fargateProfileNames": ["y"]})
        for name in ("x", "y"):
            eks.add_response("describe_fargate_profile", {"fargateProfile": {"fargateProfileName": name}})
        collect.collect_fargate(snap, clients)
        eks.assert_no_pending_responses()
    assert snap.node_groups == [
        NodeGroup("a", "AL2023_x86_64_STANDARD", "1.29.1-1", "DEGRADED", ["AccessDenied: denied"], ["subnet-a"], 3, 0, 33),
        NodeGroup("b", "CUSTOM"),
    ]
    assert [profile["fargateProfileName"] for profile in snap.fargate_profiles] == ["x", "y"]


def test_ami_releases(clients, snap):
    snap.node_groups = [
        NodeGroup("al2023", "AL2023_x86_64_STANDARD"), NodeGroup("br", "BOTTLEROCKET_ARM_64"),
        NodeGroup("al2", "AL2_x86_64"), NodeGroup("custom", "CUSTOM"),
    ]
    with Stubber(clients.ssm) as ssm:
        for name, value in [
            ("/aws/service/eks/optimized-ami/1.30/amazon-linux-2023/x86_64/standard/recommended/release_version",
             "1.30.8-20261205"),
            ("/aws/service/bottlerocket/aws-k8s-1.30/arm64/latest/image_version", "1.30.0-abc123"),
        ]:
            ssm.add_response("get_parameter", {"Parameter": {"Value": value}}, {"Name": name})
        ssm.add_client_error("get_parameter", "ParameterNotFound")
        collect.collect_amis(snap, clients)
        ssm.assert_no_pending_responses()
    assert [group.target_release for group in snap.node_groups] == ["1.30.8-20261205", "1.30.0-abc123", "", ""]
    assert [group.target_release_missing for group in snap.node_groups] == [False, False, True, False]


def test_subnets(clients, snap):
    snap.cluster = {"resourcesVpcConfig": {"subnetIds": ["subnet-b", "subnet-a"]}}
    snap.node_groups = [NodeGroup("ng", subnets=["subnet-a", "subnet-c"])]
    ids = {"SubnetIds": ["subnet-a", "subnet-b", "subnet-c"]}
    found = {"SubnetId": "subnet-a", "AvailabilityZone": "eu-west-1a", "AvailableIpAddressCount": 7}
    with Stubber(clients.ec2) as ec2:
        ec2.add_response("describe_subnets", {"Subnets": [found], "NextToken": "two"}, ids)
        second = {"Subnets": [{**found, "SubnetId": "subnet-b"}]}
        ec2.add_response("describe_subnets", second, {**ids, "NextToken": "two"})
        collect.collect_subnets(snap, clients)
    assert list(snap.subnets) == ["subnet-a", "subnet-b"]
    assert (snap.subnets["subnet-a"].az, snap.subnets["subnet-a"].free) == ("eu-west-1a", 7)


def test_eni_quota(clients, snap):
    with Stubber(clients.quotas) as quotas, Stubber(clients.ec2) as ec2:
        quotas.add_response(
            "get_service_quota", {"Quota": {"Value": 5000.0}}, {"ServiceCode": "vpc", "QuotaCode": "L-DF5E4CA3"}
        )
        ec2.add_response(
            "describe_network_interfaces", {"NetworkInterfaces": [{}, {}], "NextToken": "two"}, {"MaxResults": 1000}
        )
        ec2.add_response(
            "describe_network_interfaces", {"NetworkInterfaces": [{}]}, {"MaxResults": 1000, "NextToken": "two"}
        )
        collect.collect_eni_quota(snap, clients)
    assert (snap.enis, snap.eni_quota) == (3, 5000.0)


def test_access_denied_is_recorded(clients, snap):
    with Stubber(clients.quotas) as quotas:
        quotas.add_client_error("get_service_quota", "AccessDeniedException", "not authorized")
        collect.run_source("eni-quota", collect.collect_eni_quota, snap, clients)
    error = snap.errors["eni-quota"]
    assert isinstance(error, CallError)
    assert error.call == "servicequotas:GetServiceQuota"
    assert collect.error_code(error.error) == "AccessDeniedException"


# --- Versions and names ---


@pytest.mark.parametrize(("requested", "expected"), [("", "1.30"), ("1.30", "1.30")])
def test_pick_target(requested, expected):
    assert collect.pick_target("1.29", requested) == expected


@pytest.mark.parametrize(("requested", "message"), [
    ("1.29", "cluster is on 1.29; --target-version must be newer"),
    ("1.9", "cluster is on 1.29; --target-version must be newer"),
    ("1.31", "EKS upgrades one minor version at a time; the next version is 1.30"),
    ("latest", "not a valid major.minor version"),
    ("1.3x", "not a valid major.minor version"),
    ("1.30.0", "not a valid major.minor version"),
])
def test_pick_invalid_target(requested, message):
    with pytest.raises(ScanError, match=message):
        collect.pick_target("1.29", requested)


def test_check_latest(snap):
    snap.latest = "1.29"
    with pytest.raises(ScanError, match=r"1.30 is not available on EKS yet \(latest: 1.29\)"):
        collect.check_latest(snap, explicit_target=True)
    collect.check_latest(snap, explicit_target=False)
    assert snap.target == ""


def test_versions_are_compared_as_numbers():
    assert collect.parse_version("1.9") < collect.parse_version("1.10")
    assert collect.parse_version("1.9") == collect.parse_version("v1.9.0-rc.1")
    assert collect.parse_version("latest") is None
    assert collect.parse_version("20260101") is None
    assert collect.newest_version(["v1.9.0-eksbuild.1", "v1.10.0-eksbuild.9", "v1.10.0-eksbuild.10", "bad"]) == (
        "v1.10.0-eksbuild.10"
    )
    assert collect.newest_version([]) == ""


@pytest.mark.parametrize(("kube_cluster", "expected"), [
    ("arn:aws:eks:eu-west-1:123456789012:cluster/prod", ("prod", "eu-west-1", "123456789012")),
    ("prod.us-east-1.eksctl.io", ("prod", "us-east-1", "")),
    ("kind-kind", ("", "", "")),
    ("arn:aws:iam::123456789012:role/x", ("", "", "")),
])
def test_parse_cluster_name(kube_cluster, expected):
    assert collect.parse_cluster_name(kube_cluster) == expected


def test_one_line():
    assert collect.one_line("first line\nsecond", 80) == "first line"
    assert collect.one_line("x" * 120, 100) == "x" * 99 + "…"


@pytest.mark.parametrize(("image", "tag"), [
    ("registry:5000/karpenter/controller:1.2.0@sha256:x", "1.2.0"),
    ("karpenter/controller", ""),
    ("registry:5000/karpenter/controller", ""),
])
def test_image_tag(image, tag):
    assert collect.image_tag(image) == tag


# --- Errors that stop the scan ---

ARN = "arn:aws:sts::123456789012:assumed-role/dev/miro"
EKS_NAME = "arn:aws:eks:eu-west-1:123456789012:cluster/prod"
EKS_HOST = "http://ABC.gr7.eu-west-1.eks.amazonaws.com"
VERSION = "v1.34.2-eks-5d4a308"
LOGIN = {"exec": {"apiVersion": "client.authentication.k8s.io/v1beta1", "command": "false", "args": []}}
IDENTITY = f"""<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>{ARN}</Arn><UserId>x</UserId>
<Account>123456789012</Account></GetCallerIdentityResult></GetCallerIdentityResponse>"""
EXPIRED = "<ErrorResponse><Error><Code>ExpiredToken</Code><Message>expired</Message></Error></ErrorResponse>"
NOT_FOUND = (404, {"__type": "ResourceNotFoundException", "message": "No cluster found"})


@pytest.fixture
def scan(monkeypatch, capsys, tmp_path, kube):
    """Run "scan" against local servers and return the exit code, stdout and stderr."""
    config = tmp_path / "config"
    local = f"http://127.0.0.1:{kube.server_port}"
    monkeypatch.setattr("kubernetes.config.kube_config.KUBE_CONFIG_DEFAULT_LOCATION", str(config))
    monkeypatch.setenv("KUBECONFIG", str(config))
    for name in ("AWS_PROFILE", "AWS_REGION", "AWS_DEFAULT_REGION"):
        monkeypatch.delenv(name, raising=False)
    for name in ("AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE"):
        monkeypatch.setenv(name, str(tmp_path / "missing"))
    for name in ("AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"):
        monkeypatch.setenv(name, "test")
    monkeypatch.setenv("AWS_EC2_METADATA_DISABLED", "true")
    monkeypatch.setenv("AWS_MAX_ATTEMPTS", "1")
    monkeypatch.setenv("AWS_ENDPOINT_URL", local)
    kube.responses["sts"] = (200, IDENTITY)
    kube.responses["/version"] = (200, {"gitVersion": VERSION})

    def run(*args, content=None, cluster="prod", server=local, user=None, **options):
        if content is None:
            write_kubeconfig(config, ["prod"], server=server, current="prod", user=user, **options)
            text = json.loads(config.read_text())
            text["contexts"][0]["context"]["cluster"] = text["clusters"][0]["name"] = cluster
            config.write_text(json.dumps(text))
        else:
            config.write_text(content)
        monkeypatch.setattr(logging.root, "handlers", [])  # print log lines as outside of pytest
        monkeypatch.setattr(collect.log, "level", logging.NOTSET)
        monkeypatch.setattr("sys.argv", ["eks-upgrade-check", "scan", *args])
        code = cli.main()
        output = capsys.readouterr()
        return code, output.out, output.err

    return run


def assert_error(result, message):
    assert result == (3, "", f"error: {message}\n")


@pytest.mark.parametrize("version", ["v1.37.0", "v1.33.1-eks-1-33-5", "v1.33.1-gke.100"])
@pytest.mark.parametrize("flags", [[], ["--cluster", "prod", "--region", "eu-west-1"]])
def test_not_eks(kube, scan, version, flags):
    kube.responses["/version"] = (200, {"gitVersion": version})
    assert_error(scan(*flags), f"not an EKS cluster (context prod, version {version})")
    assert kube.requests == ["/version/"]  # no other call


def test_connection_refused(scan):
    assert_error(scan(server="https://127.0.0.1:1"), "cannot reach the cluster (context prod): connection refused")


def test_server_name_not_found(scan):
    message = "cannot reach the cluster (context prod): server name not found"
    assert_error(scan(server="https://eks.invalid"), message)


def test_first_call_times_out(monkeypatch, kube, scan):
    assert collect.FIRST_CALL_TIMEOUT == 10
    monkeypatch.setattr(collect, "FIRST_CALL_TIMEOUT", 0.2)
    kube.responses["/version"] = (200, "hang")
    assert_error(scan(), "cannot reach the cluster (context prod): connection timed out")


def test_server_error(kube, scan):
    kube.responses["/version"] = (503, {})
    assert_error(scan(), "cannot reach the cluster (context prod): server error 503")


def test_certificate_not_trusted(kube, scan, tmp_path):
    key, certificate = str(tmp_path / "key"), str(tmp_path / "certificate")
    subprocess.run(
        ["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=localhost",
         "-keyout", key, "-out", certificate],
        check=True, capture_output=True,
    )
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certificate, key)
    kube.socket = context.wrap_socket(kube.socket, server_side=True)
    message = "cannot reach the cluster (context prod): certificate not trusted"
    assert_error(scan(server=f"https://localhost:{kube.server_port}"), message)


@pytest.mark.parametrize("cause", ["login command", "401"])
def test_not_logged_in(monkeypatch, kube, scan, cause):
    kube.responses["/version"] = (401, {})
    user = LOGIN if cause == "login command" else None
    assert_error(scan(user=user), f"no access to the cluster (context prod): {ARN}")
    kube.responses["sts"] = (403, EXPIRED)
    assert_error(scan(user=user), "not logged in to the cluster (context prod): AWS credentials expired")
    monkeypatch.delenv("AWS_ACCESS_KEY_ID")
    monkeypatch.delenv("AWS_SECRET_ACCESS_KEY")
    assert_error(scan(user=user), "not logged in to the cluster (context prod): no AWS credentials")


def test_forbidden(kube, scan):
    kube.denied("/version")
    assert_error(scan(), f"no access to the cluster (context prod): {ARN}")
    kube.responses["sts"] = (403, EXPIRED)
    assert_error(scan(), "no access to the cluster (context prod)")


def test_login_command_not_found(scan):
    user = {"exec": {**LOGIN["exec"], "command": "no-such-command"}}
    message = 'not logged in to the cluster (context prod): command "no-such-command" not found'
    assert_error(scan(user=user), message)


def test_login_uses_the_profile_of_the_kubeconfig(scan):
    user = {"exec": {**LOGIN["exec"], "env": [{"name": "AWS_PROFILE", "value": "missing"}]}}
    assert_error(scan(user=user), "not logged in to the cluster (context prod): no AWS credentials")
    assert collect.login_profile({"args": ["--profile", "dev"], "env": user["exec"]["env"]}) == "dev"
    assert collect.login_profile({"args": ["--profile=dev"]}) == "dev"


def test_raw_error_only_with_verbose(scan):
    code, out, err = scan("-v", server="https://127.0.0.1:1")
    assert (code, out) == (3, "")
    assert "Connection refused" in err and err.count("\n") > 1


def test_login_output_is_hidden_in_a_terminal(tmp_path):
    """In a terminal the library lets the login command write to stderr directly."""
    login = {"exec": {**LOGIN["exec"], "command": "sh", "args": ["-c", "echo raw error >&2; exit 1"]}}
    write_kubeconfig(tmp_path / "config", ["prod"], current="prod", user=login)
    script = (
        "import sys; sys.stdout.isatty = lambda: True; sys.argv = ['x', 'scan']\n"
        "from eks_upgrade_check.cli import main; sys.exit(main())"
    )
    environment = {
        "PATH": "/usr/bin:/bin", "KUBECONFIG": str(tmp_path / "config"), "AWS_EC2_METADATA_DISABLED": "true",
        "HOME": str(tmp_path),
    }
    result = subprocess.run([sys.executable, "-c", script], env=environment, capture_output=True, text=True)
    assert (result.returncode, result.stdout) == (3, "")
    assert result.stderr == "error: not logged in to the cluster (context prod): no AWS credentials\n"


def eks_cluster(kube, status="ACTIVE", version="1.34", endpoint="https://ABC.gr7.eu-west-1.eks.amazonaws.com"):
    kube.responses["/clusters/prod"] = (200, {"cluster": {
        "name": "prod", "status": status, "version": version, "endpoint": endpoint,
    }})


DIFFERENT = "context prod and EKS cluster prod are different clusters"


def test_different_endpoint(kube, scan):
    proxy = {"proxy-url": f"http://127.0.0.1:{kube.server_port}"}
    eks_cluster(kube, endpoint="https://XYZ.gr7.eu-west-1.eks.amazonaws.com")
    assert_error(scan(cluster=EKS_NAME, server=EKS_HOST, **proxy), DIFFERENT)
    eks_cluster(kube)
    assert scan(cluster=EKS_NAME, server=EKS_HOST, **proxy)[2] == ""


def test_tunnel_to_another_version(kube, scan):
    eks_cluster(kube, version="1.33")
    assert_error(scan(cluster=EKS_NAME), DIFFERENT)
    eks_cluster(kube, version="1.33", status="UPDATING")
    assert scan(cluster=EKS_NAME)[2] == ""
    eks_cluster(kube)
    assert scan(cluster=EKS_NAME)[2] == ""


def test_eks_cluster_not_found(kube, scan):
    kube.responses["/clusters/prod"] = NOT_FOUND
    assert_error(scan(cluster=EKS_NAME), "EKS cluster prod not found in eu-west-1 (account 123456789012)")


def test_cluster_from_flags_must_be_verified(kube, scan):
    flags = ["--cluster", "staging", "--region", "eu-west-1"]
    kube.responses["sts"] = (403, EXPIRED)
    message = "cannot verify that context prod is EKS cluster staging: AWS credentials expired"
    assert_error(scan(*flags, cluster=EKS_NAME), message)
    code, out, err = scan(cluster=EKS_NAME)  # the name from the kubeconfig needs no proof
    assert (code, err) == (3, "")
    assert "[!] Not checked: AWS credentials expired\n" in out


ENTRY = "contexts: [{name: prod, context: {%s}}]\ncurrent-context: prod\n"


@pytest.mark.parametrize(("content", "message"), [
    ("", "the file is empty"),
    ("a: [b", "not valid YAML"),
    ("just text", "wrong structure"),
    ("- a", "wrong structure"),
    ("contexts: text", "contexts is not a list"),
    ("contexts: [text]", "an entry in contexts has no name"),
    ("contexts: [{name: prod, context: text}]", "context prod has the wrong structure"),
    (ENTRY % "user: me", "context prod has no cluster"),
    (ENTRY % "cluster: prod" + "clusters: [{name: prod, cluster: {server: 'https://x'}}]", "context prod has no user"),
    (ENTRY % "cluster: prod, user: me", "cluster prod of context prod not found"),
    (ENTRY % "cluster: prod, user: me" + "clusters: [{name: prod}]\nusers: [{name: me}]", "cluster prod has no server"),
])
def test_invalid_kubeconfig(scan, tmp_path, content, message):
    assert_error(scan(content=content), f"kubeconfig {tmp_path / 'config'}: {message}")
