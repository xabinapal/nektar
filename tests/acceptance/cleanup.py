"""Exercise operator finalizers first. Recover interrupted runs from AWS ownership tags."""

import json

import compute
import iam
import network
from compute import command, get, kubectl, local
from deploy import NAMESPACE
from lab import PREFIX, ROLE, attempt, filters, pages, remove, tags, wait


def connect(lab):
    # The operator owns these objects. They deliberately do not have fixture tags.
    ec2 = lab.ec2
    attachments = [
        a
        for a in pages(
            ec2.describe_transit_gateway_connects,
            "TransitGatewayConnects",
            Filters=filters(**{"transit-gateway-id": lab.tgw}),
        )
        if a["State"] not in network.TERMINAL_ATTACHMENTS
    ]
    peers = []
    for a in attachments:
        peers.extend(
            p
            for p in pages(
                ec2.describe_transit_gateway_connect_peers,
                "TransitGatewayConnectPeers",
                Filters=filters(
                    **{"transit-gateway-attachment-id": a["TransitGatewayAttachmentId"]}
                ),
            )
            if p["State"] != "deleted"
        )
    return attachments, peers


def cluster_uid(lab):
    gateway = lab.ec2.describe_transit_gateways(TransitGatewayIds=[lab.tgw])["TransitGateways"][0]
    cluster = tags(gateway).get(PREFIX + "cluster-uid")
    if not cluster or not lab.tags.items() <= tags(gateway).items():
        raise ValueError("Missing TGW ownership")
    return cluster


def load_state(lab):
    """Check local targets against the selected run before resuming mutations."""
    state = json.loads((lab.path / "state.json").read_text())
    if get(lab, "namespace", "kube-system")["metadata"]["uid"] != cluster_uid(lab):
        raise ValueError("Kubeconfig belongs to another cluster")
    roles = {i["InstanceId"]: tags(i)[ROLE] for i in compute.instances(lab)}
    if roles.get(state["client"]) != "client" or not all(
        roles.get(i, "").startswith("worker") for i in state["workers"].values()
    ):
        raise ValueError("Unexpected client or worker")
    net = state["network"]
    current = network.inventory(lab)
    attachments = {tags(a)[ROLE]: a["TransitGatewayAttachmentId"] for a in current["attachments"]}
    tables = {tags(t)[ROLE]: t["TransitGatewayRouteTableId"] for t in current["tables"]}
    if any(attachments.get(k) != net[k]["attachment"] for k in ("nodes", "client")) or any(
        tables.get(k) != net[k] for k in ("allowed", "excluded", "return")
    ):
        raise ValueError("Unexpected TGW attachment or route table")
    return state


def owned(lab, attachments, peers):
    cluster = cluster_uid(lab)
    transports = {
        a["TransitGatewayAttachmentId"]
        for a in lab.owned(
            lab.ec2.describe_transit_gateway_vpc_attachments, "TransitGatewayVpcAttachments"
        )
        if tags(a).get(ROLE) == "nodes" and a["TransitGatewayId"] == lab.tgw
    }
    parents = {}
    for a in attachments:
        if (
            a["TransitGatewayId"] != lab.tgw
            or a["TransportTransitGatewayAttachmentId"] not in transports
        ):
            raise ValueError("Foreign Connect transport")
        parents[a["TransitGatewayAttachmentId"]] = tags(a).get(PREFIX + "gateway-uid")
    for item in attachments + peers:
        t = tags(item)
        uid = parents.get(item["TransitGatewayAttachmentId"])
        if (
            not uid
            or t.get(PREFIX + "gateway-uid") != uid
            or t.get(PREFIX + "cluster-uid") != cluster
            or t.get(PREFIX + "managed") != "true"
            or not t.get(PREFIX + "spec-hash")
        ):
            raise ValueError("Unverified Connect ownership")


def recover(lab):
    attachments, peers = connect(lab)
    if not attachments:
        return True
    owned(lab, attachments, peers)
    for p in peers:
        if p["State"] == "available":
            remove(
                lab.ec2.delete_transit_gateway_connect_peer,
                TransitGatewayConnectPeerId=p["TransitGatewayConnectPeerId"],
            )
    if not peers:
        for a in attachments:
            if a["State"] == "available":
                remove(
                    lab.ec2.delete_transit_gateway_connect,
                    TransitGatewayAttachmentId=a["TransitGatewayAttachmentId"],
                )
    return False


def uninstall(lab, state):
    kubectl(
        lab,
        "delete",
        "nektargateway",
        "acceptance",
        "--ignore-not-found",
        "--timeout=5m",
        timeout=330,
    )
    wait("operator Connect cleanup", lambda: connect(lab) == ([], []), timeout=120)
    for kind in ("nektartunnels", "nektaraddressleases"):
        if get(lab, kind)["items"]:
            raise RuntimeError(f"Leaked {kind}")
    command(
        lab,
        list(state["workers"].values()),
        """links=$(ip -o link show)
routes=$(ip route show proto 197)
case "$links" in *': nkt'*) exit 1 ;; esac
test -z "$routes" """,
    )
    local(
        "helm",
        "uninstall",
        "nektar",
        "-n",
        NAMESPACE,
        "--ignore-not-found",
        "--wait",
        "--timeout",
        "2m",
        "--kubeconfig",
        lab.path / "kubeconfig",
    )
    lab.record("operator cleanup verified")


def down(lab):
    state = lab.path / "state.json"
    errors = []
    with attempt(errors, "operator finalizers"):
        if state.exists() and (lab.path / "kubeconfig").exists():
            uninstall(lab, load_state(lab))
    # Only failed cloud operations need to keep the discovery anchor alive.
    cloud = []
    stopped = compute.destroy(lab, cloud)
    recovered = False
    if stopped:
        with attempt(cloud, "volumes"):
            compute.volumes(lab)
        with attempt(cloud, "Connect recovery"):
            if any(connect(lab)):
                lab.record("recovering orphaned Connect resources")
                wait("Connect recovery", lambda: recover(lab), timeout=420, interval=10)
            recovered = True
        for file in ("kubeconfig", "client.key", "images.tar.gz"):
            with attempt(errors, file):
                (lab.path / file).unlink(missing_ok=True)
    with attempt(cloud, "IAM"):
        iam.destroy(lab, cloud, client_only=not stopped)
    with attempt(cloud, "network"):
        network.destroy(lab, client_only=not recovered)
    if not cloud:
        with attempt(cloud, "gateway"):
            network.delete_gateway(lab)
            state.unlink(missing_ok=True)
            lab.record("cleanup", remaining=[])
    errors.extend(cloud)
    if errors:
        lab.record("cleanup errors", steps=[e.__notes__[-1] for e in errors], gateway=lab.tgw)
        raise ExceptionGroup("Acceptance cleanup failed", errors)
