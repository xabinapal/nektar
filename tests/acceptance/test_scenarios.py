"""Acceptance evidence that must distinguish forwarding from a routing leak."""

import json
import subprocess
from unittest import TestCase
from unittest.mock import Mock, patch

import scenarios


class AcceptanceTest(TestCase):
    def test_ecmp_repeats_one_attachment_not_routes_or_owners(self):
        row = {
            "DestinationCidrBlock": "10.0.0.1/32",
            "Type": "propagated",
            "State": "active",
            "TransitGatewayAttachments": [{"TransitGatewayAttachmentId": "ours"}] * 2,
        }
        self.assertEqual(scenarios.propagated([row]), {"10.0.0.1/32": "ours"})
        self.assertIsNone(scenarios.propagated([row, row]))
        row["TransitGatewayAttachments"].append({"TransitGatewayAttachmentId": "foreign"})
        self.assertIsNone(scenarios.propagated([row]))

    def test_withdrawal_requires_explicit_down_on_the_target_peer(self):
        neighbors = ["169.254.1.2", "169.254.1.3"]
        workers = {"node": "i-worker"}
        tunnel = {
            "spec": {
                "nodeRef": {"name": "node", "uid": "original"},
                "aws": {"connectPeerID": "peer", "applianceOuterAddress": "10.10.0.1"},
                "gre": {"remoteAddresses": neighbors},
            },
            "status": {"interface": "nkt000000000001"},
        }
        sessions = [{"TransitGatewayAddress": ip} for ip in neighbors]
        sessions[1]["BgpStatus"] = "up"
        peer = {
            "TransitGatewayConnectPeerId": "peer",
            "ConnectPeerConfiguration": {"PeerAddress": "10.10.0.1", "BgpConfigurations": sessions},
        }
        bgp = [{"node": "node", "sessionSource": "CiliumStatus", "established": [neighbors[1]]}]
        target = scenarios.fault_target(workers, tunnel)
        args = workers, [tunnel], [peer], bgp, {neighbors[0]}
        self.assertFalse(scenarios.sessions_match(*args, target))
        sessions[0]["BgpStatus"] = "down"
        self.assertTrue(scenarios.sessions_match(*args, target))
        self.assertFalse(scenarios.sessions_match(*args, target | {"peer": "other"}))

        sessions[1]["BgpStatus"] = "down"
        bgp = [{"node": "node"}]
        args = workers, [tunnel], [peer], bgp, set(neighbors)
        self.assertFalse(scenarios.sessions_match(*args, target))
        bgp[0]["sessionSource"] = "TransitGateway"
        self.assertTrue(scenarios.sessions_match(*args, target))

    def test_path_evidence_excludes_bgp_and_unpaired_flows(self):
        packets = """IP 10.20.0.4.100 > 10.250.0.10.8080: Flags [S], seq 1
IP 10.250.0.10.8080 > 10.20.0.4.100: Flags [S.], seq 2
IP 10.20.0.4.101 > 10.250.0.10.8080: UDP, length 8
IP 10.250.0.10.8080 > 10.20.0.4.102: UDP, length 4
nkt0 In IP 10.40.0.4.103 > 10.250.0.10.8080: UDP, length 8
IP 169.254.1.1.1234 > 169.254.1.2.179: Flags [S], seq 3"""
        result = subprocess.check_output(
            ["awk", "-v", "vip=" + scenarios.VIP, "-v", "client=10.20.0.4", scenarios.MATCH],
            input=packets,
            text=True,
        )
        self.assertEqual(json.loads(result), {"tcp": 1, "udp": 0, "wrong": 1, "requests": 3})

    def test_ingress_requires_both_protocols_on_each_a_tunnel_and_no_requests_on_b(self):
        lab = Mock()
        state = {
            "network": {"sides": {"a": {"uid": "ga"}, "b": {"uid": "gb"}}},
            "workers": {"one": "i-1", "two": "i-2"},
            "clients": {"a": "client-a", "b": "client-b"},
            "sources": {"a": "10.20.0.4", "b": "10.40.0.4"},
        }
        nodes = [{"name": n, "uid": "uid-" + n} for n in state["workers"]]
        devices = {
            f"nkt{side}{i:011d}": (node, side) for i, node in enumerate(nodes) for side in "ab"
        }
        tunnels = [
            {
                "spec": {
                    "gatewayRef": {"uid": "g" + side},
                    "nodeRef": node,
                    "desiredState": "Present",
                },
                "status": {"interface": device},
            }
            for device, (node, side) in devices.items()
        ]
        resources = {"nodes": [{"metadata": n} for n in nodes], "nektartunnels": tunnels}
        vip = scenarios.VIP
        probes, started, read = {}, set(), set()
        udp, leaked = 1, 0

        def command(lab, ids, script, **kwargs):
            (host,) = ids
            if host.startswith("client-"):
                probes[host] = script.splitlines()[0].split()[2:4]
                return
            (dev,) = [d for d in devices if d in script]
            node, side = devices[dev]
            self.assertEqual(host, state["workers"][node["name"]])
            self.assertIn(vip, script)
            if "client=" not in script:
                self.assertIn(dev, script.split())
                started.add(dev)
                return
            self.assertIn("client=" + state["sources"][side], script)
            read.add(dev)
            if side == "a":
                count = udp if host == "i-2" else 1
                return [json.dumps({"requests": 2, "wrong": 0, "tcp": 1, "udp": count})]
            return [json.dumps({"requests": leaked, "wrong": 0, "tcp": 0, "udp": 0})]

        with (
            patch("scenarios.get", lambda lab, kind: {"items": resources[kind]}),
            patch("scenarios.command", command),
        ):
            scenarios.traffic(lab, state, ingress=True)
            self.assertEqual(probes, {"client-a": [vip, "check"], "client-b": [vip, "denied"]})
            self.assertEqual(started, set(devices))
            self.assertEqual(read, set(devices))
            udp = 0
            with self.assertRaisesRegex(RuntimeError, "a/two"):
                scenarios.traffic(lab, state, ingress=True)
            udp, leaked = 1, 1
            with self.assertRaisesRegex(RuntimeError, "b/"):
                scenarios.traffic(lab, state, ingress=True)
