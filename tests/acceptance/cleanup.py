"""Finalize both gateways before falling back to independently recorded Connect identities."""

import hashlib
import re
from ipaddress import IPv4Address, ip_address, ip_network
from uuid import UUID

import cluster
import compute
import deploy
import iam
import kubeadm
import network
from cluster import get
from compute import command, local
from lab import PREFIX, ROLE, RUN, attempt, filters, pages, remove, required, tags, wait


def connect_attachments(lab, gateway):
    return pages(
        lab.ec2.describe_transit_gateway_connects,
        "TransitGatewayConnects",
        Filters=filters(**{"transit-gateway-id": gateway}),
    )


def connect_peers(lab, attachment):
    return pages(
        lab.ec2.describe_transit_gateway_connect_peers,
        "TransitGatewayConnectPeers",
        Filters=filters(**{"transit-gateway-attachment-id": attachment}),
    )


def connect(lab, gateway, *, baseline=None):
    attachments, peers = [], []
    for item in connect_attachments(lab, gateway):
        aid = item["TransitGatewayAttachmentId"]
        if item["State"] in network.TERMINAL_ATTACHMENTS:
            if baseline and aid == baseline["attachment"]:
                attachments.append(item)
            continue
        attachments.append(item)
        peers.extend(
            p
            for p in connect_peers(lab, aid)
            if p["State"] != "deleted"
            or (baseline and p["TransitGatewayConnectPeerId"] in baseline["peers"])
        )
    return attachments, peers


def check_gateway(lab, state, name):
    side = state["network"]["sides"][name]
    item = network.owned_gateway(lab, name)
    if (
        not item
        or side["gateway"] != item["TransitGatewayId"]
        or tags(item).get(PREFIX + "cluster-uid") != state["cluster"]
    ):
        raise ValueError(f"Unexpected gateway or cluster for {name}")


def check_cluster(lab, state):
    if lab.platform == "kubeadm":
        kubeadm.ensure_access(lab, state)
    if get(lab, "namespace", "kube-system")["metadata"]["uid"] != state["cluster"]:
        raise ValueError("Kubeconfig belongs to another cluster")


def load_state(lab):
    """Check all targets against this run before resuming interactive operations."""
    state = lab.read()
    check_cluster(lab, state)
    roles = {i["InstanceId"]: compute.role(i) for i in compute.instances(lab)}
    if len(set(state["workers"].values())) != 2 or not all(
        roles.get(i) == "worker" for i in state["workers"].values()
    ):
        raise ValueError("Unexpected worker")
    for name in network.SIDES:
        if roles.get(state["clients"][name]) != "client-" + name:
            raise ValueError("Unexpected client")
    check_network(lab, state)
    return state


def check_network(lab, state, *, teardown=False):
    net = state["network"]
    current = network.routing_inventory(lab)
    rows = current["attachments"] + current["tables"]
    resources = {tags(r)[ROLE]: r for r in rows}
    if len(resources) != len(rows):
        raise ValueError("Duplicate routing resource role")
    for name in network.SIDES:
        check_gateway(lab, state, name)
        side = net["sides"][name]
        for role in ("transport", "attachment", *network.TABLES):
            record = resources.get(role + "-" + name)
            if teardown and role == "attachment" and not record:
                continue
            table = role in network.TABLES
            key = "TransitGatewayRouteTableId" if table else "TransitGatewayAttachmentId"
            if (
                not record
                or record["TransitGatewayId"] != side["gateway"]
                or record[key] != side[role]
            ):
                raise ValueError(f"Unexpected {name} {role}")
            if not table:
                vpc = net["nodes"] if role == "transport" else side["client"]
                if record["VpcId"] != vpc["vpc"]:
                    raise ValueError("Unexpected VPC")


def checkpoint(lab, state, only=None, *, stopped=False):
    """Keep immutable lease data across worker replacement and partial deletion."""
    sides = state["network"]["sides"]
    gateways = {g["metadata"]["name"]: g for g in get(lab, "nektargateways")["items"]}
    leases = get(lab, "nektaraddressleases")["items"]
    for name, side in sides.items():
        if only and name != only:
            continue
        gateway = gateways.get("acceptance-" + name)
        if not gateway:
            continue
        spec = gateway["spec"]["aws"]["transitGatewayConnect"]
        uid = gateway["metadata"]["uid"]
        if (
            spec["transitGatewayID"] != side["gateway"]
            or spec["transportAttachmentID"] != side["transport"]
            or "uid" not in side
            or (side["uid"] is None and gateway["metadata"].get("labels", {}).get(RUN) != lab.id)
            or side["uid"] not in (None, uid)
        ):
            raise ValueError("Gateway identity changed")
        status = gateway.get("status", {})
        tokens = side.setdefault("tokens", {})
        # After the writer stops, the same Gateway's final status supersedes
        # rejected intents. Keep recorded IDs even after their token disappears.
        if stopped and side["uid"] == uid and status:
            side["tokens"] = tokens = {k: v for k, v in tokens.items() if v}
        side["uid"] = uid
        for a in status.get("attachments", []):
            token = a["token"]
            if tokens.get(token) and tokens[token] != a.get("id"):
                raise ValueError("Attachment identity changed")
            tokens[token] = a.get("id")
        holders = side.setdefault("leases", {})
        for item in leases:
            s = item["spec"]
            if s["gatewayRef"]["uid"] != uid:
                continue
            key = item["metadata"]["uid"]
            record = holders.setdefault(key, {"spec": s})
            if record["spec"] != s:
                raise ValueError("Lease identity changed")
            status = item.get("status", {})
            record["creating"] = status.get("creating", False)
            for field in ("connectPeerID", "transitGatewayOuterAddress"):
                if status.get(field) and record.setdefault(field, status[field]) != status[field]:
                    raise ValueError("Peer identity changed")
    lab.save(state)
    return gateways


def owned(lab, state, name, attachments, peers):
    side = state["network"]["sides"][name]
    check_gateway(lab, state, name)
    (transport,) = lab.ec2.describe_transit_gateway_vpc_attachments(
        TransitGatewayAttachmentIds=[side["transport"]]
    )["TransitGatewayVpcAttachments"]
    if (
        transport["TransitGatewayId"] != side["gateway"]
        or transport["TransitGatewayAttachmentId"] != side["transport"]
        or transport["VpcId"] != state["network"]["nodes"]["vpc"]
        or not (lab.tags | {ROLE: "transport-" + name}).items() <= tags(transport).items()
    ):
        raise ValueError("Unverified transport")
    ident = f"{side['gateway']}/{side['transport']}/gre"

    def verify(item, suffix):
        expected = {
            PREFIX + "managed": "true",
            PREFIX + "cluster-uid": state["cluster"],
            PREFIX + "gateway-uid": side["uid"],
            PREFIX + "spec-hash": hashlib.sha256((ident + "/" + suffix).encode()).hexdigest(),
        }
        if not expected.items() <= tags(item).items():
            raise ValueError("Unverified Connect ownership")

    parents = {}
    for a in attachments:
        token = tags(a).get(PREFIX + "attachment")
        aid = a["TransitGatewayAttachmentId"]
        if (
            not token
            or token in parents
            or token not in side["tokens"]
            or side["tokens"][token] not in (None, aid)
            or a["TransitGatewayId"] != side["gateway"]
            or a["TransportTransitGatewayAttachmentId"] != side["transport"]
            or a["Options"]["Protocol"] != "gre"
        ):
            raise ValueError("Unexpected Connect attachment or transport")
        verify(a, token)
        parents[token] = aid
    assignments = {}
    for peer in peers:
        uid = tags(peer).get(PREFIX + "assignment")
        if not uid or uid in assignments or uid not in side["leases"]:
            raise ValueError("Unexpected Connect assignment")
        holder = side["leases"][uid]
        s = holder["spec"]
        config = peer["ConnectPeerConfiguration"]
        aid = peer["TransitGatewayAttachmentId"]
        if (
            aid not in parents.values()
            or s["connectAttachmentID"] != aid
            or s["scope"]
            != "/".join([required("ACCEPTANCE_ACCOUNT"), lab.aws.region_name, side["gateway"]])
            or s["vpcID"] != state["network"]["nodes"]["vpc"]
            or s["gatewayRef"]["uid"] != side["uid"]
            or s["transitGatewayCIDRs"] != [side["outer"]]
            or s["returnCIDRs"] != [side["clientCIDR"]]
            or (not holder.get("connectPeerID") and not holder.get("creating"))
            or holder.get("connectPeerID") not in (None, peer["TransitGatewayConnectPeerId"])
            or holder.get("transitGatewayOuterAddress")
            not in (None, config["TransitGatewayAddress"])
            or ip_address(config["TransitGatewayAddress"]) not in ip_network(side["outer"])
            or config["PeerAddress"] != s["applianceOuterAddress"]
            or config["Protocol"] != "gre"
            or config["InsideCidrBlocks"] != [s["insideCIDR"]]
            or len(config["BgpConfigurations"]) != 2
            or any(b["PeerAsn"] != s["localASN"] for b in config["BgpConfigurations"])
        ):
            raise ValueError("Unexpected Connect peer")
        verify(
            peer,
            f"{uid}/{s['scope']}/{aid}/{s['applianceOuterAddress']}/{s['insideCIDR']}/{s['localASN']}",
        )
        assignments[uid] = peer["TransitGatewayConnectPeerId"]
    return parents, assignments


def gone(lab, side):
    """Check previously recorded IDs even after the filtered list is empty."""

    def deleted(call, key, field, value):
        row = network.by_id(call, key, field, value)
        return row is None or row["State"] == "deleted"

    for record in side.get("leases", {}).values():
        if (peer := record.get("connectPeerID")) and not deleted(
            lab.ec2.describe_transit_gateway_connect_peers,
            "TransitGatewayConnectPeers",
            "TransitGatewayConnectPeerId",
            peer,
        ):
            return False
    return all(
        deleted(
            lab.ec2.describe_transit_gateway_connects,
            "TransitGatewayConnects",
            "TransitGatewayAttachmentId",
            aid,
        )
        for aid in side.get("tokens", {}).values()
        if aid
    )


def uncertain(side):
    return None in side.get("tokens", {}).values() or any(
        record.get("creating") and not record.get("connectPeerID")
        for record in side.get("leases", {}).values()
    )


def verified_connect(lab, state, name):
    attachments, peers = connect(lab, lab.gateways[name])
    if not attachments:
        return attachments, peers
    parents, assignments = owned(lab, state, name, attachments, peers)
    side = state["network"]["sides"][name]
    # A recorded intent with a lost reply can acquire an ID only after all
    # independently saved tags, transport and peer parameters have matched.
    side["tokens"].update(parents)
    for uid, peer_id in assignments.items():
        side["leases"][uid]["connectPeerID"] = peer_id
    lab.save(state)
    return attachments, peers


def recover(lab, state, name):
    side = state.get("network", {}).get("sides", {}).get(name, {})
    attachments, peers = verified_connect(lab, state, name)
    if not attachments:
        return not uncertain(side) and gone(lab, side)
    for p in peers:
        if p["State"] == "available":
            remove(
                lab.ec2.delete_transit_gateway_connect_peer,
                TransitGatewayConnectPeerId=p["TransitGatewayConnectPeerId"],
            )
    if not peers and not uncertain(side):
        for a in attachments:
            if a["State"] == "available":
                remove(
                    lab.ec2.delete_transit_gateway_connect,
                    TransitGatewayAttachmentId=a["TransitGatewayAttachmentId"],
                )
    return False


def finish(lab, state, name):
    """Retire only the observed object. Save proof before a delete can lose its reply."""
    side = state["network"]["sides"][name]
    key = "acceptance-" + name
    lab.step("finalizing Nektar gateway", name=key)
    gateway = checkpoint(lab, state, name).get(key)
    if gateway:
        deploy.ensure_session(lab, state, 15)
        if PREFIX + "assignments" in gateway["metadata"].get("finalizers", []):
            side["finalizing"] = True
            lab.save(state)
        cluster.delete_uid(lab, f"/apis/nektar.dvzr.io/v1alpha1/nektargateways/{key}", side["uid"])
        wait(f"{key} deletion", lambda: key not in checkpoint(lab, state, name), timeout=600)
    wait(
        f"{key} Connect cleanup",
        lambda: not any(connect(lab, side["gateway"])) and gone(lab, side),
        timeout=120,
    )
    if side.pop("finalizing", False):
        side["tokens"] = {k: v for k, v in side["tokens"].items() if v}
        for record in side["leases"].values():
            record.pop("creating", None)
        lab.save(state)
    if uncertain(side):
        raise RuntimeError(f"Unverified finalization of {key}")


def fault_script(lab, target, ip, *, clear=False):
    dev = target["device"]
    if not re.fullmatch("nkt[0-9a-f]{12}", dev):
        raise ValueError("Unexpected fault interface")
    token = UUID(target["id"]).hex
    rule = (
        f"OUTPUT -o {dev} -d {IPv4Address(ip)} -p tcp "
        f"-m comment --comment {lab.name}-{token} -j REJECT --reject-with tcp-reset"
    )
    # SSM can deliver an insert after its caller timed out and cleared the fault.
    # Close this trial under the same lock before removing either rule.
    marker = f"/run/nektar-{token}.fault"
    lock = f"exec 9>>{marker}\nflock 9\n"
    if not clear:
        return lock + f"test ! -s {marker}\niptables -I {rule}"
    return (
        lock
        + f"""echo closed >&9
while :; do
    if iptables -C {rule}; then
        iptables -D {rule}
    else
        test "$?" -eq 1
        break
    fi
done
iptables -S OUTPUT >/dev/null"""
    )


def verify_fault_worker(lab, state, target):
    machine, uid = cluster.verify_worker(lab, state, target["node"]["name"])
    if machine["InstanceId"] != target["instance"] or uid != target["node"]["uid"]:
        raise ValueError("BGP fault worker changed")


def clear_fault(lab, state):
    target = state.get("fault")
    if not target:
        return
    lab.step("restoring BGP neighbors", node=target["node"]["name"])
    verify_fault_worker(lab, state, target)
    errors = []
    for ip in target["neighbors"]:
        with attempt(errors, ip):
            command(lab, [target["instance"]], fault_script(lab, target, ip, clear=True))
    if errors:
        raise ExceptionGroup("BGP fault cleanup failed", errors)
    del state["fault"]
    lab.save(state)


def uninstall(lab, state):
    clear_fault(lab, state)
    errors = []
    for name in state["network"]["sides"]:
        with attempt(errors, "finalize " + name):
            finish(lab, state, name)
    if errors:
        raise ExceptionGroup("Gateway finalization failed", errors)
    kinds = "nektargateways,nektartunnels,nektaraddressleases,ciliumbgpclusterconfigs,ciliumbgppeerconfigs,ciliumbgpadvertisements,ciliumbgpnodeconfigs"
    if get(lab, kinds)["items"]:
        raise RuntimeError("Operator resources remain after finalization")
    command(
        lab,
        list(state["workers"].values()),
        """links=$(ip -o link show)
routes=$(ip route show proto 197)
case "$links" in *': nkt'*) exit 1 ;; esac
test -z "$routes" """,
    )
    lab.step("removing Nektar Helm release")
    local(
        "helm",
        "uninstall",
        "nektar",
        "-n",
        deploy.NAMESPACE,
        "--ignore-not-found",
        "--wait",
        "--timeout",
        "2m",
        "--kubeconfig",
        lab.path / "kubeconfig",
    )
    lab.record("operator cleanup verified")


def workers_running(lab, state):
    """A missing tag or an empty list cannot confirm termination."""
    if len(set(state["workers"].values())) != 2:
        raise ValueError("Expected two distinct workers")
    running = set()
    vpc = state["network"]["nodes"]["vpc"]
    pending = state.get("retiringWorker")
    for node, instance in state["workers"].items():
        retiring = (
            pending
            and pending["instance"] == instance
            and pending["node"] == node
            and pending["uid"]
        )
        worker = compute.instance_by_id(lab, instance)
        if retiring and worker is None:
            continue
        if (
            worker is None
            or not lab.tags.items() <= tags(worker).items()
            or compute.role(worker) != "worker"
            or ("VpcId" in worker and worker["VpcId"] != vpc)
        ):
            raise ValueError("Unverified worker identity")
        phase = worker["State"]["Name"]
        # EC2 can drop network details before the replacement waiter completes.
        if retiring and phase in ("shutting-down", "terminated"):
            if phase == "shutting-down":
                lab.step("waiting for retiring worker", instance=instance)
                lab.ec2.get_waiter("instance_terminated").wait(InstanceIds=[instance])
            continue
        if "VpcId" not in worker or phase not in ("running", "terminated"):
            raise ValueError("Unverified worker VPC or state")
        if phase == "running":
            running.add(instance)
    return running


def stop_controller(lab, state):
    """An interrupted worker replacement can leave one active writer."""
    lab.step("stopping controller")
    cluster.kubectl(
        lab, "-n", deploy.NAMESPACE, "scale", "deployment/nektar-controller", "--replicas=0"
    )
    selector = "app.kubernetes.io/name=nektar-controller"
    wait(
        "Controller shutdown",
        lambda: not get(lab, "pods", "-n", deploy.NAMESPACE, "-l", selector)["items"],
    )
    checkpoint(lab, state, stopped=True)


def finalize(lab, state):
    """Stop the writer before relying on its recorded Connect identities."""
    running = workers_running(lab, state)
    if running:
        check_cluster(lab, state)
    complete = running == set(state["workers"].values())
    if complete:
        check_network(lab, state, teardown=True)
        uninstall(lab, state)
    elif running:
        stop_controller(lab, state)
    state["controllerStopped"] = True
    lab.save(state)
    return complete


def residuals(lab, state, errors):
    """Distinguish visible resources from checks that could not run."""
    found = set()
    with attempt(errors, "instance inventory"):
        found.update(i["InstanceId"] for i in compute.instances(lab))
    # An incomplete tag set blocks deletion but must not hide a leftover.
    by_run = filters(**{"tag:" + RUN: lab.id})
    scans = [(lab.ec2.describe_volumes, "Volumes", "VolumeId", by_run)]
    if lab.platform == "eks":
        for selected in (by_run, filters(**{"launch-template-name": lab.name})):
            scans.append(
                (lab.ec2.describe_launch_templates, "LaunchTemplates", "LaunchTemplateId", selected)
            )
    for call, group, field, selected in scans:
        with attempt(errors, group):
            for item in pages(call, group, Filters=selected):
                if item[field] in found:
                    continue
                found.add(item[field])
                with attempt(errors, item[field]):
                    if not lab.tags.items() <= tags(item).items():
                        raise ValueError("Incomplete ownership tags")
    with attempt(errors, "network inventory"):
        current = network.inventory(lab)
        for group, field in (
            ("vpcs", "VpcId"),
            ("internet", "InternetGatewayId"),
            ("subnets", "SubnetId"),
            ("interfaces", "NetworkInterfaceId"),
            ("attachments", "TransitGatewayAttachmentId"),
            ("tables", "TransitGatewayRouteTableId"),
        ):
            found.update(item[field] for item in current[group])
    net = state.get("network", {})
    vpcs = [net.get("nodes", {}), *(s.get("client", {}) for s in net.get("sides", {}).values())]
    for vpc in vpcs:
        for key, call, kind in (
            ("vpc", lab.ec2.describe_vpcs, "Vpc"),
            ("internet", lab.ec2.describe_internet_gateways, "InternetGateway"),
        ):
            if value := vpc.get(key):
                with attempt(errors, value):
                    if network.by_id(call, kind + "s", kind + "Id", value):
                        found.add(value)
    for name, gateway in lab.gateways.items():
        with attempt(errors, "Connect inventory " + name):
            attachments, peers = connect(lab, gateway)
            found.update(a["TransitGatewayAttachmentId"] for a in attachments)
            found.update(p["TransitGatewayConnectPeerId"] for p in peers)
    return found


def down(lab):
    lab.step("starting cleanup", platform=lab.platform)
    state = lab.read()
    errors = []
    cloud = []
    if "pending" in state:
        try:
            network.recover_create(lab, state)
        except Exception:
            lab.record("unverified create", pending=state["pending"], gateways=lab.gateways)
            raise
    for name, side in state.get("network", {}).get("sides", {}).items():
        # B may already be gone after an interruption between deletions.
        if side["gateway"] != lab.gateways.get(name) and (
            name != "b" or name in lab.gateways or network.gateway_by_id(lab, side["gateway"])
        ):
            raise ValueError(f"Unverified gateway {name}")
    finalized = False
    if "version" in state and not state.get("controllerStopped"):
        with attempt(cloud, "operator finalizers"):
            finalized = finalize(lab, state)
    if not finalized and not cloud and ("version" in state or not state):
        for name in lab.gateways:
            with attempt(cloud, "Connect ownership " + name):
                side = state.get("network", {}).get("sides", {}).get(name, {})
                attachments, _ = verified_connect(lab, state, name)
                if uncertain(side) or (not attachments and not gone(lab, side)):
                    raise RuntimeError(f"Unverified Connect inventory for {name}")
    stopped = cluster.destroy(lab, cloud, client_only=bool(cloud))
    recovered = False
    if stopped:
        with attempt(cloud, "volumes"):
            compute.volumes(lab)
        before = len(cloud)
        for name in lab.gateways:
            with attempt(cloud, "Connect recovery " + name):
                lab.step("checking Connect cleanup", side=name)
                wait(
                    "Connect recovery " + name,
                    lambda name=name: recover(lab, state, name),
                    timeout=420,
                    interval=10,
                )
        recovered = len(cloud) == before
        for file in ("kubeconfig", "client.key", "images.tar.gz"):
            with attempt(errors, file):
                (lab.path / file).unlink(missing_ok=True)
    with attempt(cloud, "IAM"):
        lab.step("removing IAM roles and instance profiles")
        iam.destroy(lab, cloud, client_only=not stopped)
    with attempt(cloud, "network"):
        network.destroy(lab, client_only=not recovered)
    lab.step("checking for remaining AWS resources")
    remaining = residuals(lab, state, cloud)
    if not cloud and not remaining:
        with attempt(cloud, "gateway"):
            for name in ("b", "a"):
                if name in lab.gateways:
                    network.delete_gateway(lab, name)
    if cloud or remaining:
        for gateway in lab.gateways.values():
            with attempt(cloud, gateway):
                if network.gateway_by_id(lab, gateway):
                    remaining.add(gateway)
    lab.record(
        "cleanup",
        gateways=lab.gateways,
        remaining=sorted(remaining),
        unverified=[e.__notes__[-1] for e in cloud],
        errors=[e.__notes__[-1] for e in errors],
    )
    if not cloud and not remaining:
        (lab.path / "state.json").unlink(missing_ok=True)
    if remaining:
        errors.append(RuntimeError(f"Resources remain: {sorted(remaining)}"))
    errors.extend(cloud)
    if errors:
        raise ExceptionGroup("Acceptance cleanup failed", errors)
