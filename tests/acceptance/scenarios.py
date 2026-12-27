"""Verify publication, forwarding and withdrawal from outside Kubernetes."""

import json
import re
import time
from contextlib import contextmanager
from ipaddress import IPv4Address

import cleanup
import compute
import deploy
import network
from compute import CANDIDATE, command, get, kubectl, local
from lab import PREFIX, ROOT, attempt, filters, tags, wait

VIP = "10.250.0.10"
GATEWAY = "nektargateway/acceptance"


def fixtures(lab, net):
    # Reuse the pinned echo workload and the same Gateway defaults as Kind.
    def read(name):
        stream = kubectl(
            lab, "create", "--dry-run=client", "-o", "json", "-f", f"dev/scenarios/{name}.yaml"
        )
        return json.loads(local("jq", "-s", ".", stdin=stream))

    pool, pod, service = read("echo")
    pool["spec"]["blocks"] = [{"cidr": VIP + "/32"}]
    pod["spec"]["nodeSelector"] = {CANDIDATE: "true"}
    service["spec"]["loadBalancerClass"] = "io.cilium/bgp-control-plane"
    service["metadata"]["annotations"] = {"lbipam.cilium.io/ips": VIP}
    (gateway,) = read("gateway")
    gateway["metadata"]["name"] = "acceptance"
    gateway["spec"]["returnCIDRs"] = [network.CLIENT]
    gateway["spec"]["aws"] = {
        "transitGatewayID": lab.tgw,
        "transportAttachmentID": net["nodes"]["attachment"],
        "routeTables": {"association": net["return"], "propagation": [net["allowed"]]},
    }
    return [pool, pod, service, gateway]


def setup(lab, net):
    for obj in fixtures(lab, net):
        kubectl(lab, "apply", "-f", "-", stdin=json.dumps(obj))
    kubectl(lab, "wait", "--for=condition=Ready", "pod/echo", "--timeout=2m")
    kubectl(
        lab,
        "wait",
        "--for=jsonpath={.status.loadBalancer.ingress[0].ip}=" + VIP,
        "service/echo",
        "--timeout=2m",
    )


def routes(lab, table, destination):
    # Check expected prefixes exactly. A covering route also leaks the VIP into an excluded table.
    match = "exact-match" if "/" in destination else "longest-prefix-match"
    result = lab.ec2.search_transit_gateway_routes(
        TransitGatewayRouteTableId=table,
        Filters=filters(**{"route-search." + match: destination}),
    )
    if result.get("AdditionalRoutesAvailable"):
        raise RuntimeError("Unexpected extra TGW routes")
    return result["Routes"]


def routed(lab, table, cidr, attachment):
    items = routes(lab, table, cidr)
    return (
        len(items) == 1
        and items[0]["DestinationCidrBlock"] == cidr
        and items[0]["State"] == "active"
        and items[0]["Type"] == "propagated"
        # Multiple ECMP paths can report the same Connect attachment.
        and {a["TransitGatewayAttachmentId"] for a in items[0]["TransitGatewayAttachments"]}
        == {attachment}
    )


def sessions_match(workers, tunnels, peers, bgp, down):
    # A neighbor belongs to a particular worker and Connect peer, even during failover.
    observed = {b["node"]: set(b.get("established", [])) for b in bgp}
    configs = {p["TransitGatewayConnectPeerId"]: p["ConnectPeerConfiguration"] for p in peers}
    if (
        observed.keys() != workers.keys()
        or len(tunnels) != len(workers)
        or len({p["PeerAddress"] for p in configs.values()}) != len(workers)
    ):
        return False
    for tunnel in tunnels:
        spec = tunnel["spec"]
        aws = spec["aws"]
        peer = configs.pop(aws["connectPeerID"], None)
        if not peer or peer["PeerAddress"] != aws["applianceOuterAddress"]:
            return False
        neighbors = set(spec["gre"]["remoteAddresses"])
        sessions = {
            b["TransitGatewayAddress"]: b.get("BgpStatus") for b in peer["BgpConfigurations"]
        }
        if len(neighbors) != 2 or sessions.keys() != neighbors:
            return False
        expected = neighbors - down
        active = {ip for ip, status in sessions.items() if status == "up"}
        if observed.pop(spec["nodeRef"]["name"], None) != expected or active != expected:
            return False
    return not configs and not observed


def convergence(lab, state, paths=2, down=frozenset(), *, timeout=420):
    net = state["network"]

    def converged():
        gateway = get(lab, GATEWAY)
        status = gateway.get("status", {})
        bgp = status.get("bgp", [])
        if len(bgp) != 2 or status.get("observedGeneration") != gateway["metadata"]["generation"]:
            return False
        if not any(
            s["name"] == "echo" and s["configuredPaths"] == paths and s.get("ipv4") == [VIP]
            for s in status.get("services", [])
        ):
            return False
        attachments, peers = cleanup.connect(lab)
        if (
            len(attachments) != 1
            or len(peers) != 2
            or any(i["State"] != "available" for i in attachments + peers)
        ):
            return False
        tunnels = get(lab, "nektartunnels")["items"]
        if not sessions_match(state["workers"], tunnels, peers, bgp, down):
            return False
        cleanup.owned(lab, attachments, peers)
        attachment = attachments[0]
        if not any(
            a.get("id") == attachment["TransitGatewayAttachmentId"]
            and a.get("association") == net["return"]
            and a.get("propagation") == [net["allowed"]]
            for a in status.get("attachments", [])
        ):
            return False
        if tags(attachment)[PREFIX + "gateway-uid"] != gateway["metadata"]["uid"]:
            raise ValueError("Wrong Gateway UID")
        # Cilium routeCount can lag the speaker. Verify TGW routes and real packets.
        if not routed(lab, net["allowed"], VIP + "/32", attachment["TransitGatewayAttachmentId"]):
            return False
        if not routed(lab, net["return"], network.CLIENT, net["client"]["attachment"]):
            return False
        if routes(lab, net["excluded"], VIP):
            raise RuntimeError("Leaked Service route")
        lab.record(
            "convergence",
            bgp=bgp,
            peers=[p["ConnectPeerConfiguration"] for p in peers],
            paths=paths,
            attachment=attachment["TransitGatewayAttachmentId"],
        )
        return True

    wait(
        f"BGP convergence with {paths} paths and {len(down)} disabled sessions",
        converged,
        timeout=timeout,
    )


def probe_script(mode):
    source = (ROOT / "tests/e2e/traffic.py").read_text()
    return f"python3 - {VIP} {mode} --single-client <<'PYTHON'\n{source}\nPYTHON"


def probe(lab, state):
    result = command(lab, [state["client"]], probe_script("check"), timeout=90)
    lab.record("client", vip=VIP, mode="check", summary=result[0])


@contextmanager
def continuous(lab, state):
    client = [state["client"]]
    ssm = lab.aws.client("ssm")
    command(lab, client, "rm -f /tmp/stop /tmp/nektar-ready-*")
    monitor = compute.submit(ssm, client, probe_script("recover"), timeout=1800)
    try:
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
    finally:
        try:
            command(lab, client, "touch /tmp/stop", timeout=30)
            (summary,) = compute.collect(ssm, client, monitor, timeout=30)
        except BaseException:
            ssm.cancel_command(CommandId=monitor)
            raise
        lab.record("client", vip=VIP, mode="recover", summary=summary)


# Keep the raw capture on the worker. SSM truncates long command results.
MATCH = r"""
$5 == "UDP," || $5 == "Flags" {
    proto = ($5 == "UDP," ? "udp" : "tcp")
    if ($4 == vip ".8080:") sent[proto, $2 ":"] = 1
    if ($2 == vip ".8080" && sent[proto, $4] && !seen[proto, $4]++) replies[proto]++
}
END { printf "{\"tcp\":%d,\"udp\":%d}\n", replies["tcp"], replies["udp"] }
"""


def traffic(lab, state, expected=None):
    workers = state["workers"]
    if expected is None:
        expected = set(workers)
    ids = list(workers.values())
    command(
        lab,
        ids,
        f"""
dev=$(ip -o link show | awk -F'[:@ ]+' '$2 ~ /^nkt/ {{ print $2 }}')
test -n "$dev"
rm -f /run/nektar.pcap
systemd-run --collect --unit=nektar-capture -p RuntimeMaxSec=90 tcpdump -Z root --immediate-mode -npi "$dev" -U \
    -w /run/nektar.pcap 'host {VIP} and port 8080 and (udp or tcp[tcpflags] & tcp-syn != 0)'
for i in $(seq 1 50); do test ! -s /run/nektar.pcap || exit 0; sleep 0.1; done
exit 1
""",
    )
    try:
        probe(lab, state)
    finally:
        packets = command(
            lab,
            ids,
            f"""trap 'rm -f /run/nektar.pcap' EXIT
systemctl stop nektar-capture
bash -o pipefail <<'EOF'
tcpdump -nntr /run/nektar.pcap | awk -v vip={VIP} '{MATCH}'
EOF
""",
        )
    samples = dict(zip(workers, map(json.loads, packets), strict=True))
    lab.record("matched GRE flows", samples=samples)
    for kind in ("tcp", "udp"):
        actual = {node for node, counts in samples.items() if counts[kind] > 0}
        if actual != expected:
            raise RuntimeError(
                f"Expected {kind} requests and replies on {expected}, observed {actual}"
            )


def wait_for_ecmp(lab):
    # BGP session status can change before TGW updates forwarding.
    seconds = 5 * 60
    lab.record("waiting for TGW forwarding", seconds=seconds)
    time.sleep(seconds)


def failures(lab, state):
    tunnels = get(lab, "nektartunnels")["items"]
    if len(tunnels) != 2:
        raise RuntimeError("Expected two assigned GRE tunnels")
    lab.record("tunnels", hosts=[t["status"] for t in tunnels])
    t = tunnels[0]
    dev = t["status"]["interface"]
    if not re.fullmatch("nkt[0-9a-f]{12}", dev):
        raise ValueError("Unexpected GRE device")
    failed = t["spec"]["nodeRef"]["name"]
    node = [state["workers"][failed]]
    rules = {}
    # Stop one BGP neighbor, then the whole peer. No other node traffic is affected.
    with continuous(lab, state):
        try:
            for i, ip in enumerate(t["spec"]["gre"]["remoteAddresses"]):
                rule = (
                    f"OUTPUT -o {dev} -d {IPv4Address(ip)} -p tcp -j REJECT --reject-with tcp-reset"
                )
                rules[ip] = rule
                command(lab, node, "iptables -I " + rule)
                convergence(lab, state, paths=2 - i, down=rules.keys())
                if i == 0:
                    traffic(lab, state)
                else:
                    wait_for_ecmp(lab)
                    traffic(lab, state, set(state["workers"]) - {failed})
        finally:
            errors = []
            for ip, rule in rules.items():
                with attempt(errors, ip):
                    command(
                        lab,
                        node,
                        f"""if iptables -C {rule}; then
    iptables -D {rule}
else
    test "$?" -eq 1
    iptables -S OUTPUT >/dev/null
fi""",
                    )
            if errors:
                raise ExceptionGroup("BGP fault cleanup failed", errors)
        convergence(lab, state)
        wait_for_ecmp(lab)
        traffic(lab, state)


def upgrade(lab, state, bundle):
    version, chart, _, _ = bundle
    with continuous(lab, state):
        deploy.release(lab, state, chart, version)
        for obj in ("deployment/nektar-controller", "daemonset/nektar-agent"):
            kubectl(lab, "-n", deploy.NAMESPACE, "rollout", "status", obj, "--timeout=3m")
        convergence(lab, state)
        traffic(lab, state)


def replace(lab, state, bundle):
    endpoint = get(lab, "pod/echo")["spec"]["nodeName"]
    (victim,) = set(state["workers"]) - {endpoint}
    with continuous(lab, state):
        replacement = compute.replace(lab, state, victim)
        deploy.load(lab, replacement, bundle)
        (name,) = replacement
        compute.label(lab, name)
        convergence(lab, state)
        traffic(lab, state)


def run(lab, state, bundle=None):
    setup(lab, state["network"])
    # Initial provisioning waits for both Connect peers in sequence.
    convergence(lab, state, timeout=30 * 60)
    traffic(lab, state)
    if bundle and state["version"] != bundle[0]:
        upgrade(lab, state, bundle)
    lab.record("testing", version=state["version"])
    failures(lab, state)
    if bundle:
        replace(lab, state, bundle)
