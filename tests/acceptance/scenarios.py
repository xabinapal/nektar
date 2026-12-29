"""Verify publication, forwarding and withdrawal from outside Kubernetes."""

import json
import re
import time
from contextlib import contextmanager
from copy import deepcopy
from ipaddress import IPv4Address
from uuid import uuid4

import cleanup
import cluster
import compute
import deploy
import network
from cluster import CANDIDATE, get, kubectl
from compute import command
from lab import ROOT, RUN, attempt, on_exit, pages, wait

VIP = "10.250.0.10"


def fixtures(lab, net):
    # Reuse the pinned echo workload and the same Gateway defaults as Kind.
    files = [f"-f=dev/scenarios/{name}.yaml" for name in ("echo", "loadbalancer", "gateway")]
    stream = kubectl(lab, "create", "--dry-run=client", "-o", r'jsonpath={@}{"\n"}', *files)
    objects = {(o["kind"], o["metadata"]["name"]): o for o in map(json.loads, stream.splitlines())}
    pod = objects["Pod", "echo"]
    pool = objects["CiliumLoadBalancerIPPool", "echo"]
    service = objects["Service", "echo"]
    pool["spec"]["blocks"] = [{"cidr": VIP + "/32"}]
    pod["spec"]["nodeSelector"] = {CANDIDATE: "true"}
    service["spec"]["loadBalancerClass"] = "io.cilium/bgp-control-plane"
    service["metadata"]["annotations"] = {"lbipam.cilium.io/ips": VIP}
    yield from (pool, pod, objects["Service", "echo-cluster"], service)
    template = objects["NektarGateway", "lab"]
    for name, side in net["sides"].items():
        gateway = deepcopy(template)
        gateway["metadata"]["name"] = "acceptance-" + name
        gateway["metadata"]["labels"] = {RUN: lab.id}
        spec = gateway["spec"]
        spec["returnCIDRs"] = [side["clientCIDR"]]
        if name == "a":
            spec["services"]["addresses"].append("LoadBalancerIP")
        spec["aws"]["transitGatewayConnect"] = {
            "transitGatewayID": side["gateway"],
            "transportAttachmentID": side["transport"],
            "routeTables": {"association": side["return"], "propagation": [side["allowed"]]},
        }
        yield gateway


def setup(lab, state):
    net = state["network"]
    gateways = cleanup.checkpoint(lab, state)
    for name, side in net["sides"].items():
        if side.get("uid") and "acceptance-" + name not in gateways:
            raise ValueError(f"Missing gateway {name}")
    for obj in fixtures(lab, net):
        if obj["kind"] != "NektarGateway":
            kubectl(lab, "apply", "-f", "-", input=json.dumps(obj))
            continue
        name = obj["metadata"]["name"]
        if name not in gateways:
            side = net["sides"][name.removeprefix("acceptance-")]
            side["uid"] = None
            lab.save(state)
            uid = kubectl(
                lab, "create", "-f", "-", "-o", "jsonpath={.metadata.uid}", input=json.dumps(obj)
            )
            side["uid"] = uid.strip()
            lab.save(state)
    cleanup.checkpoint(lab, state)
    kubectl(lab, "wait", "--for=condition=Ready", "pod/echo", "--timeout=2m")
    kubectl(
        lab,
        "wait",
        "--for=jsonpath={.status.loadBalancer.ingress[0].ip}=" + VIP,
        "service/echo",
        "--timeout=2m",
    )
    state["vip"] = str(IPv4Address(get(lab, "service/echo-cluster")["spec"]["clusterIP"]))
    lab.save(state)
    for side in net["sides"].values():
        network.service_routes(lab, side, [state["vip"], VIP])


def routes(lab, table, ip=None):
    match = (
        {"Name": "route-search.longest-prefix-match", "Values": [ip]}
        if ip
        else {"Name": "type", "Values": ["propagated", "static"]}
    )
    result = lab.ec2.search_transit_gateway_routes(
        TransitGatewayRouteTableId=table, Filters=[match]
    )
    if result.get("AdditionalRoutesAvailable") or result.get("NextToken"):
        raise RuntimeError(f"Incomplete route inventory on {table}")
    return result["Routes"]


def propagated(rows):
    observed = {}
    for route in rows:
        prefix = route.get("DestinationCidrBlock")
        # ECMP can repeat the same attachment within one route.
        owners = {
            a["TransitGatewayAttachmentId"] for a in route.get("TransitGatewayAttachments", [])
        }
        if (
            route["State"] != "active"
            or route["Type"] != "propagated"
            or len(owners) != 1
            or not prefix
            or prefix in observed
        ):
            return None
        observed[prefix] = owners.pop()
    return observed


def fault_target(workers, tunnel):
    spec = tunnel["spec"]
    return {
        "node": spec["nodeRef"],
        "instance": workers[spec["nodeRef"]["name"]],
        "peer": spec["aws"]["connectPeerID"],
        "device": tunnel["status"]["interface"],
        "neighbors": sorted(spec["gre"]["remoteAddresses"]),
    }


def bgp_status(entries):
    return {b["TransitGatewayAddress"]: b.get("BgpStatus") for b in entries}


def sessions_match(workers, tunnels, peers, bgp, down, target=None):
    # A neighbor belongs to a particular worker and Connect peer, even during failover.
    observed = {b["node"]: set(b.get("established", [])) for b in bgp}
    configs = {p["TransitGatewayConnectPeerId"]: p["ConnectPeerConfiguration"] for p in peers}
    if (
        observed.keys() != workers.keys()
        or len(tunnels) != len(workers)
        or len({p["PeerAddress"] for p in configs.values()}) != len(workers)
    ):
        return False
    matched = target is None and not down
    for tunnel in tunnels:
        spec = tunnel["spec"]
        aws = spec["aws"]
        peer = configs.pop(aws["connectPeerID"], None)
        if not peer or peer["PeerAddress"] != aws["applianceOuterAddress"]:
            return False
        neighbors = set(spec["gre"]["remoteAddresses"])
        entries = peer.get("BgpConfigurations", [])
        sessions = bgp_status(entries)
        if (
            len(neighbors) != 2
            or len(entries) != 2
            or sessions.keys() != neighbors
            or not set(sessions.values()) <= {"up", "down"}
        ):
            return False
        expected = neighbors
        if target and target["peer"] == aws["connectPeerID"]:
            if fault_target(workers, tunnel) != target or not down <= neighbors:
                return False
            matched = True
            expected = neighbors - down
        active = {ip for ip, status in sessions.items() if status == "up"}
        if observed.pop(spec["nodeRef"]["name"], None) != expected or active != expected:
            return False
    return matched and not configs and not observed


def relationships(lab, side, connect_id):
    """Observe the effective tables independently of the operator status."""
    ec2 = lab.ec2
    expected = {
        connect_id: side["return"],
        side["transport"]: side["excluded"],
        side["attachment"]: side["allowed"],
    }
    rows = ec2.describe_transit_gateway_attachments(TransitGatewayAttachmentIds=list(expected))[
        "TransitGatewayAttachments"
    ]
    if {
        r["TransitGatewayAttachmentId"]: r["Association"]["TransitGatewayRouteTableId"]
        for r in rows
        if r["TransitGatewayId"] == side["gateway"]
        and r.get("Association", {}).get("State") == "associated"
    } != expected:
        return False
    for aid, table in (
        (connect_id, side["allowed"]),
        (side["attachment"], side["return"]),
        (side["transport"], None),
    ):
        props = pages(
            ec2.get_transit_gateway_attachment_propagations,
            "TransitGatewayAttachmentPropagations",
            TransitGatewayAttachmentId=aid,
        )
        enabled = {
            (p["TransitGatewayRouteTableId"], p["State"]) for p in props if p["State"] != "disabled"
        }
        if enabled != ({(table, "enabled")} if table else set()):
            return False
    return True


def published(gateway, name, vip, paths, steady):
    """Return the expected addresses only when Kubernetes reports the exact publication."""
    status = gateway.get("status", {})
    if status.get("observedGeneration") != gateway["metadata"]["generation"]:
        return ()
    bgp = status.get("bgp", [])
    services = status.get("services", [])
    if steady and (
        any(s.get("configuredPaths", paths) < paths for s in services)
        or any("established" in b and len(b["established"]) < 2 for b in bgp)
    ):
        raise RuntimeError(f"Lost a path or BGP neighbor on {name}")
    want = {("default", "echo-cluster", "ClusterIP"): vip}
    if name == "a":
        want["default", "echo", "LoadBalancerIP"] = VIP
    if len(bgp) != 2 or len(services) != len(want):
        return ()
    reported = {
        (s["namespace"], s["name"], s["addressType"]): s.get("ipv4")
        for s in services
        if s.get("configuredPaths") == paths
    }
    if reported == {key: [ip] for key, ip in want.items()}:
        return tuple(want.values())
    return ()


def converged(lab, state, name, gateway, tunnels, addresses, down, *, steady=None, target=None):
    if not addresses and not steady:
        return False
    side = state["network"]["sides"][name]
    status = gateway.get("status", {})
    attachments, peers = cleanup.connect(lab, side["gateway"], baseline=steady)
    if steady:
        lost = network.TERMINAL_ATTACHMENTS | {"deleting", "failing", "rejecting"}
        if (
            any(a["TransitGatewayAttachmentId"] != steady["attachment"] for a in attachments)
            or any(p["TransitGatewayConnectPeerId"] not in steady["peers"] for p in peers)
            or any(i["State"] in lost for i in attachments + peers)
        ):
            raise RuntimeError(f"Lost a Connect attachment or peer on {name}")
        if any(
            b.get("BgpStatus") == "down"
            for p in peers
            for b in p["ConnectPeerConfiguration"].get("BgpConfigurations", [])
        ):
            raise RuntimeError(f"Transit Gateway BGP neighbor down on {name}")
    if (
        not addresses
        or len(attachments) != 1
        or len(peers) != 2
        or any(i["State"] != "available" for i in attachments + peers)
    ):
        return False
    if not sessions_match(state["workers"], tunnels, peers, status["bgp"], down, target):
        return False
    cleanup.owned(lab, state, name, attachments, peers)
    aid = attachments[0]["TransitGatewayAttachmentId"]
    if not relationships(lab, side, aid):
        if steady:
            raise RuntimeError(f"Association or propagation changed on {name}")
        return False
    # Test forbidden destinations even when a static or malformed row would
    # otherwise make the table look like it was still converging.
    if any(routes(lab, side["excluded"], ip) for ip in (state["vip"], VIP)) or (
        name == "b" and routes(lab, side["allowed"], VIP)
    ):
        raise RuntimeError(f"Leaked Service route on {name}")
    rows = {side[key]: routes(lab, side[key]) for key in network.TABLES}
    tables = {table: propagated(entries) for table, entries in rows.items()}
    if steady and tables != steady["routes"]:
        raise RuntimeError(f"Routes changed on {name}: {rows}")
    if tables[side["excluded"]] != {}:
        raise RuntimeError(
            f"Unexpected routes in the excluded table on {name}: {rows[side['excluded']]}"
        )
    expected = {ip + "/32": aid for ip in addresses}
    allowed = tables[side["allowed"]]
    if allowed and (extra := allowed.keys() - expected.keys()):
        raise RuntimeError(f"Unexpected Service routes on {name}: {sorted(extra)}")
    if allowed != expected or tables[side["return"]] != {side["clientCIDR"]: side["attachment"]}:
        return False
    if not any(
        a.get("id") == aid
        and a.get("association") == side["return"]
        and a.get("propagation") == [side["allowed"]]
        for a in status.get("attachments", [])
    ):
        return False
    return {
        "gateway": side["gateway"],
        "attachment": aid,
        "paths": status["services"][0]["configuredPaths"],
        "peers": sorted(p["TransitGatewayConnectPeerId"] for p in peers),
        "routes": tables,
    }


def report_timeout(lab, name, side, progress):
    # Read AWS once on timeout, even if the gateway never reached the route checks.
    errors = []
    attachments, peers = {}, {}
    with attempt(errors, "Connect"):
        attachments = {
            a["TransitGatewayAttachmentId"]: a["State"]
            for a in cleanup.connect_attachments(lab, side["gateway"])
        }
    for aid, status in attachments.items():
        if status in network.TERMINAL_ATTACHMENTS:
            continue
        with attempt(errors, aid):
            for peer in cleanup.connect_peers(lab, aid):
                config = peer.get("ConnectPeerConfiguration", {})
                peers[peer["TransitGatewayConnectPeerId"]] = {
                    "state": peer["State"],
                    "bgp": bgp_status(config.get("BgpConfigurations", [])),
                }
    tables = {}
    for key in network.TABLES:
        with attempt(errors, key):
            tables[key] = routes(lab, side[key])
    lab.record(
        "convergence timeout",
        side=name,
        **progress,
        attachments=attachments,
        peers=peers,
        routes=tables,
        unverified=[e.__notes__[-1] for e in errors],
    )


def convergence(
    lab,
    state,
    paths=2,
    down=frozenset(),
    *,
    timeout=420,
    sides=("a", "b"),
    steady_b=None,
    target=None,
):
    progress = {}

    def ready():
        gateways = cleanup.checkpoint(lab, state)
        addresses = {}
        for name in sides:
            gateway = gateways["acceptance-" + name]
            status = gateway.get("status", {})
            current = {
                "conditions": {c["type"]: c["reason"] for c in status.get("conditions", [])},
                "assigned": status.get("assigned", 0),
                "bgp": {b["node"]: b.get("established", []) for b in status.get("bgp", [])},
                "paths": {s["name"]: s.get("configuredPaths") for s in status.get("services", [])},
            }
            if current != progress.get(name):
                lab.record("gateway progress", side=name, **current)
                progress[name] = current
            addresses[name] = published(
                gateway, name, state["vip"], paths if name == "a" else 2, name == "b" and steady_b
            )
        # Skip AWS reads during setup until both sides are ready. During an A fault
        # we must still observe B on every poll, even when A is pending.
        if not steady_b and not all(addresses.values()):
            return False
        observed = {}
        tunnels = get(lab, "nektartunnels")["items"]
        for name in sides:
            gateway = gateways["acceptance-" + name]
            owned = [
                t for t in tunnels if t["spec"]["gatewayRef"]["uid"] == gateway["metadata"]["uid"]
            ]
            observed[name] = converged(
                lab,
                state,
                name,
                gateway,
                owned,
                addresses[name],
                down if name == "a" else set(),
                steady=steady_b if name == "b" else None,
                target=target if name == "a" else None,
            )
        return observed if all(observed.values()) else False

    lab.step(
        "waiting for routes and BGP", sides=sides, disabled=sorted(down), timeout_seconds=timeout
    )
    description = "Transit Gateway routes and BGP sessions"
    deadline = time.monotonic() + timeout
    try:
        observed = wait(description, ready, timeout=timeout)
        if time.monotonic() > deadline:
            raise TimeoutError(description)
    except TimeoutError:
        for name in sides:
            report_timeout(lab, name, state["network"]["sides"][name], progress.get(name, {}))
        raise
    lab.record("convergence", sides=observed, disabled=sorted(down))
    return observed["b"]


def probe_script(vip, mode):
    source = (ROOT / "tests/e2e/traffic.py").read_text()
    return f"python3 - {IPv4Address(vip)} {mode} --single-client <<'PYTHON'\n{source}\nPYTHON"


@contextmanager
def monitor(lab, state, name, mode):
    def collect():
        try:
            responses = compute.collect(lab.ssm, client, cmd, timeout=30)
        except BaseException as error:
            try:
                lab.ssm.cancel_command(CommandId=cmd)
            except Exception as cancel:  # noqa: BLE001 - keep the collection failure primary
                error.add_note(f"Could not cancel SSM {cmd}: {cancel}")
            raise

        # Only the traffic program's counters are safe to log on failure.
        response = responses[instance]
        lines = [
            line
            for line in response.get("StandardOutputContent", "").splitlines()
            if re.fullmatch(
                r"(?:tcp|udp|persistent) via 14: \d+ replies, \d+ errors, \d+ TCP opens, longest gap \d+\.\d+s",
                line,
            )
        ]
        lab.record("client", side=name, vip=state["vip"], mode=mode, summary="\n".join(lines))
        compute.output(cmd, instance, response)

    instance = state["clients"][name]
    client = [instance]
    lab.step("starting continuous traffic", side=name, mode=mode)
    command(lab, client, "rm -f /tmp/stop /tmp/nektar-ready-*")
    # Include two forwarding waits, control-plane convergence, probes and cleanup.
    cmd = compute.submit(lab.ssm, client, probe_script(state["vip"], mode), timeout=5400)
    # Collect even if the stop signal loses its reply.
    with on_exit(collect), on_exit(command, lab, client, "touch /tmp/stop", timeout=30):
        command(
            lab,
            client,
            """
for i in $(seq 1 30); do
    if test -f /tmp/nektar-ready-tcp && test -f /tmp/nektar-ready-udp && test -f /tmp/nektar-ready-persistent; then exit 0; fi
    sleep 1
done
exit 1""",
            timeout=45,
        )
        yield


@contextmanager
def continuous(lab, state, *, shared_fault=False):
    with (
        monitor(lab, state, "a", "recover"),
        monitor(lab, state, "b", "recover" if shared_fault else "steady"),
    ):
        yield


def assignments(lab, state, sides):
    nodes = {n["metadata"]["name"]: n["metadata"]["uid"] for n in get(lab, "nodes")["items"]}
    result = {name: {} for name in sides}
    owners = {state["network"]["sides"][name]["uid"]: name for name in sides}
    for t in get(lab, "nektartunnels")["items"]:
        spec = t["spec"]
        name = owners.get(spec["gatewayRef"]["uid"])
        if not name:
            continue
        ref = spec["nodeRef"]
        worker = ref["name"]
        dev = t["status"]["interface"]
        if (
            worker in result[name]
            or nodes.get(worker) != ref["uid"]
            or spec["desiredState"] != "Present"
            or not re.fullmatch("nkt[0-9a-f]{12}", dev)
        ):
            raise ValueError("Unexpected gateway tunnel")
        result[name][worker] = t
    if any(row.keys() != state["workers"].keys() for row in result.values()):
        raise ValueError("Expected one tunnel per gateway on each worker")
    return result


# Count requests even if no reply follows. A dropped request on another
# gateway or a withdrawn peer must fail the isolation check.
MATCH = r"""
# Linux cooked v2 prefixes IP with the interface and direction.
{ sub(/^.* IP /, "IP ") }
$5 == "UDP," || $5 == "Flags" {
    proto = ($5 == "UDP," ? "udp" : "tcp")
    if ($4 == vip ".8080:") {
        requests++
        if (index($2, client ".") != 1) wrong++
        sent[proto, $2 ":"] = 1
    }
    if ($2 == vip ".8080" && sent[proto, $4] && !seen[proto, $4]++) replies[proto]++
}
END { printf "{\"requests\":%d,\"wrong\":%d,\"tcp\":%d,\"udp\":%d}\n", requests, wrong, replies["tcp"], replies["udp"] }
"""


def capture(dev, vip):
    return f"""rm -f /run/nektar-{dev}.pcap
systemd-run --collect --unit=nektar-{dev} -p RuntimeMaxSec=360 tcpdump -Z root --immediate-mode -nnpi {dev} -U \\
    -w /run/nektar-{dev}.pcap 'host {vip} and port 8080 and (udp or tcp[tcpflags] & tcp-syn != 0)'
for i in $(seq 1 50); do test ! -s /run/nektar-{dev}.pcap || exit 0; sleep 0.1; done
exit 1"""


def read_capture(dev, vip, client):
    return f"""trap 'rm -f /run/nektar-{dev}.pcap' EXIT
systemctl stop nektar-{dev}
bash -o pipefail <<'EOF'
tcpdump -nntr /run/nektar-{dev}.pcap | awk -v vip={vip} -v client={client} '{MATCH}'
EOF"""


def traffic(lab, state, failed=None, *, ingress=False, sides=("a", "b")):
    tunnels = assignments(lab, state, sides)
    vip = VIP if ingress else str(IPv4Address(state["vip"]))
    lab.step("checking TCP and UDP over GRE", sides=sides, vip=vip)
    samples = {name: {} for name in sides}
    captures = []

    def read():
        errors = []
        for name, node, target, dev in captures:
            with attempt(errors, dev):
                client = IPv4Address(state["sources"][name])
                (sample,) = command(lab, target, read_capture(dev, vip, client), timeout=30)
                samples[name][node] = json.loads(sample)
        lab.record("matched GRE flows", vip=vip, samples=samples)
        if errors:
            raise ExceptionGroup("GRE capture failed", errors)

    with on_exit(read):
        for name, workers in tunnels.items():
            for node, tunnel in workers.items():
                target = [state["workers"][node]]
                dev = tunnel["status"]["interface"]
                captures.append((name, node, target, dev))
                command(lab, target, capture(dev, vip), timeout=30)
        for name in sides:
            mode = "denied" if ingress and name == "b" else "check"
            command(lab, [state["clients"][name]], probe_script(vip, mode), timeout=90)
    for name, workers in samples.items():
        for node, counts in workers.items():
            excluded = (ingress and name == "b") or (name == "a" and node == failed)
            if counts["wrong"] or (
                counts["requests"] if excluded else not (counts["tcp"] and counts["udp"])
            ):
                raise RuntimeError(f"Unexpected GRE traffic on {name}/{node}: {counts}")


def wait_for_ecmp(lab):
    # BGP session status can change before TGW updates forwarding.
    seconds = 5 * 60
    lab.step("waiting for TGW forwarding", seconds=seconds)
    time.sleep(seconds)


def verify_new_paths(lab, state):
    deploy.ensure_session(lab, state, 40)
    baseline = convergence(lab, state, timeout=1800)
    wait_for_ecmp(lab)
    traffic(lab, state)
    return baseline


def failures(lab, state, baseline):
    tunnels = assignments(lab, state, ("a", "b"))
    failed = min(tunnels["a"])
    target = fault_target(state["workers"], tunnels["a"][failed])
    cleanup.verify_fault_worker(lab, state, target)
    lab.record("BGP fault", **target)
    # Save both exact rules before sending the first command. Recovery is
    # safe even if the command succeeded and its reply was lost.
    with continuous(lab, state):
        state["fault"] = target | {"id": uuid4().hex}
        lab.save(state)
        down = set()
        with on_exit(cleanup.clear_fault, lab, state):
            for i, ip in enumerate(target["neighbors"]):
                lab.step("blocking BGP neighbor", node=failed, address=ip)
                command(lab, [target["instance"]], cleanup.fault_script(lab, state["fault"], ip))
                down.add(ip)
                convergence(lab, state, paths=2 - i, down=down, target=target, steady_b=baseline)
                if i:
                    wait_for_ecmp(lab)
                traffic(lab, state, failed if i else None)
        convergence(lab, state, target=target, steady_b=baseline)
        wait_for_ecmp(lab)
        traffic(lab, state)


def replace(lab, state, bundle):
    endpoint = get(lab, "pod/echo")["spec"]["nodeName"]
    (victim,) = set(state["workers"]) - {endpoint}
    with continuous(lab, state, shared_fault=True):
        replacement = cluster.replace(lab, state, victim)
        deploy.load(lab, replacement, bundle)
        (name,) = replacement
        cluster.label(lab, name)
        return verify_new_paths(lab, state)


def retire(lab, state, baseline):
    with monitor(lab, state, "b", "steady"):
        cleanup.finish(lab, state, "a")
        convergence(lab, state, sides=("b",), steady_b=baseline)
        traffic(lab, state, sides=("b",))


def run(lab, state, bundle=None):
    deploy.ensure_session(lab, state, 40)
    lab.step("preparing Services and client routes")
    setup(lab, state)
    baseline = verify_new_paths(lab, state)
    traffic(lab, state, ingress=True)
    lab.record("testing", version=state["version"])
    deploy.ensure_session(lab, state, 55)
    failures(lab, state, baseline)
    if bundle:
        deploy.ensure_session(lab, state, 50)
        baseline = replace(lab, state, bundle)
        deploy.ensure_session(lab, state, 30)
        retire(lab, state, baseline)
