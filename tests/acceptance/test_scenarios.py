import json
import os
import subprocess
import tempfile
import unittest
from base64 import b64decode
from datetime import UTC, datetime, timedelta
from pathlib import Path
from unittest.mock import Mock, patch

from botocore.stub import Stubber

import main
import scenarios
from lab import ROLE, ROOT, Lab
from test_lab import offline


class AcceptanceTest(unittest.TestCase):
    def setUp(self):
        (ROOT / ".local").mkdir(exist_ok=True)
        tmp = self.enterContext(tempfile.TemporaryDirectory(dir=ROOT / ".local"))
        self.enterContext(patch("main.RUNS", Path(tmp)))
        self.aws = offline()
        self.run = Lab.new(self.aws, "eks")
        self.run.record = Mock()
        self.run.tgw = "tgw-01"

    def test_ci_cannot_access_aws(self):
        for flag in ("CI", "GITHUB_ACTIONS"):
            with (
                patch.dict(os.environ, {flag: "true"}, clear=True),
                patch("main.session") as session,
            ):
                for action in (
                    "acceptance",
                    "up",
                    "down",
                    "test",
                    "renew",
                    "deploy",
                    "status",
                    "list",
                ):
                    with self.assertRaisesRegex(ValueError, "local only"):
                        main.main(action)
                session.assert_not_called()

    def test_existing_lab_blocks_creation_and_can_be_removed_without_state(self):
        with (
            patch.dict(os.environ, {"PLATFORM": "kubeadm"}, clear=True),
            patch("main.session", return_value=self.aws),
            patch("main.discover", return_value=self.run),
            patch("main.create") as create,
            patch("cleanup.down") as down,
        ):
            with self.assertRaisesRegex(ValueError, "already exists"):
                main.main("up")
            create.assert_not_called()
            main.main("down")
            down.assert_called_once_with(self.run)

    def test_create_and_test_failures_trigger_cleanup(self):
        with (
            tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp,
            patch("main.Lab.new", return_value=self.run),
            patch("compute.runner"),
            patch("iam.create"),
            patch("shutil.which", return_value="tool"),
            patch("deploy.build"),
            patch("network.create", return_value={}),
            patch("compute.bootstrap", return_value={}) as boot,
            patch("compute.diagnose") as diagnose,
            patch("deploy.prepare"),
            patch("deploy.install"),
            patch("scenarios.run", side_effect=RuntimeError("test")),
            patch("cleanup.down") as down,
        ):
            self.run.path = Path(tmp)
            main.create(self.aws, "eks", True)
            down.assert_not_called()
            with self.assertRaisesRegex(RuntimeError, "test"):
                main.create(self.aws, "eks", False)
            diagnose.assert_not_called()
            boot.side_effect = TimeoutError("bootstrap")
            diagnose.side_effect = lambda _: self.assertEqual(down.call_count, 1)
            with self.assertRaisesRegex(TimeoutError, "bootstrap"):
                main.create(self.aws, "eks", True)
            diagnose.assert_called_once_with(self.run)
            self.assertEqual(down.call_count, 2)

    def test_route_must_be_exact_active_and_owned(self):
        vip = scenarios.VIP + "/32"
        route = {
            "DestinationCidrBlock": vip,
            "Type": "propagated",
            "State": "active",
            "TransitGatewayAttachments": [{"TransitGatewayAttachmentId": "ours"}],
        }
        with Stubber(self.run.ec2) as stub:
            for change in (
                {"State": "blackhole"},
                {"DestinationCidrBlock": "10.250.0.0/24"},
                {"TransitGatewayAttachments": [{"TransitGatewayAttachmentId": "other"}]},
                {"TransitGatewayAttachments": []},
                {
                    "TransitGatewayAttachments": [
                        {"TransitGatewayAttachmentId": "ours"},
                        {"TransitGatewayAttachmentId": "other"},
                    ]
                },
                {},
            ):
                stub.add_response("search_transit_gateway_routes", {"Routes": [route | change]})
                self.assertEqual(scenarios.routed(self.run, "allowed", vip, "ours"), not change)
            stub.assert_no_pending_responses()

    def test_path_evidence_excludes_bgp_and_unpaired_flows(self):
        samples = """IP 10.20.0.4.100 > 10.250.0.10.8080: Flags [S], seq 1
IP 10.250.0.10.8080 > 10.20.0.4.100: Flags [S.], seq 2
IP 10.20.0.4.101 > 10.250.0.10.8080: UDP, length 8
IP 10.250.0.10.8080 > 10.20.0.4.102: UDP, length 4
IP 169.254.1.1.1234 > 169.254.1.2.179: Flags [S], seq 3"""
        for port in range(1000, 1200):
            samples += f"\nIP 10.20.0.4.{port} > 10.250.0.10.8080: UDP, length 8\nIP 10.250.0.10.8080 > 10.20.0.4.{port}: UDP, length 4"
        samples += "\n" + samples
        self.assertGreater(len(samples), 24000)
        result = subprocess.check_output(
            ["awk", "-v", "vip=" + scenarios.VIP, scenarios.MATCH], input=samples, text=True
        )
        self.assertEqual(json.loads(result), {"tcp": 1, "udp": 200})
        self.assertLess(len(result), 100)

    def test_exact_forwarding_nodes_per_protocol(self):
        state = {"workers": {"a": "i-1", "b": "i-2"}}
        for a, b, expected, valid in [
            ((1, 0), (0, 1), {"a"}, False),
            ((1, 1), (0, 0), {"b"}, False),
            ((0, 0), (1, 1), {"b"}, True),
            ((1, 0), (1, 1), None, False),
            ((1, 1), (7, 5), None, True),
        ]:
            results = [json.dumps({"tcp": tcp, "udp": udp}) for tcp, udp in (a, b)]
            with (
                patch("scenarios.probe"),
                patch("scenarios.command", side_effect=[None, results]) as command,
            ):
                if valid:
                    scenarios.traffic(self.run, state, expected)
                else:
                    with self.assertRaises(RuntimeError):
                        scenarios.traffic(self.run, state, expected)
        for call in command.call_args_list:
            subprocess.run(["sh", "-n"], input=call.args[2], text=True, check=True)

    def test_replacement_is_loaded_before_it_becomes_a_gateway(self):
        state = {"workers": {"a": "i-1", "b": "i-2"}}
        steps = Mock()
        steps.replace.return_value = {"c": "i-3"}
        steps.label.side_effect = lambda *_: steps.load.assert_called_once_with(
            self.run, {"c": "i-3"}, "bundle"
        )
        with (
            patch("scenarios.continuous"),
            patch("scenarios.get", return_value={"spec": {"nodeName": "a"}}),
            patch("compute.replace", steps.replace),
            patch("deploy.load", steps.load),
            patch("compute.label", steps.label),
            patch("scenarios.convergence", steps.convergence),
            patch("scenarios.traffic", steps.traffic),
        ):
            scenarios.replace(self.run, state, "bundle")
        steps.replace.assert_called_once_with(self.run, state, "b")
        steps.label.assert_called_once_with(self.run, "c")

    def test_fault_cleanup_attempts_both_neighbors(self):
        tunnel = {
            "status": {"interface": "nkt012345abcdef"},
            "spec": {
                "nodeRef": {"name": "a"},
                "gre": {"remoteAddresses": ["169.254.10.2", "169.254.10.3"]},
            },
        }
        with (
            patch("scenarios.get", return_value={"items": [tunnel, tunnel]}),
            patch("scenarios.continuous"),
            patch("scenarios.convergence"),
            patch("scenarios.traffic"),
            patch("time.sleep"),
            patch("scenarios.command", side_effect=[None, None, TimeoutError(), None]) as commands,
            self.assertRaises(ExceptionGroup),
        ):
            scenarios.failures(self.run, {"workers": {"a": "i-1"}})
        self.assertIn("iptables -D", commands.call_args_list[3].args[2])
        self.assertIn("169.254.10.3", commands.call_args_list[3].args[2])

    def test_interactive_commands_reuse_the_installed_identity(self):
        net = {
            "client": {"attachment": "client"},
            "nodes": {"attachment": "nodes"},
            "return": "r",
            "allowed": "a",
            "excluded": "b",
        }
        state = {
            "version": "installed",
            "client": "i-client",
            "workers": {"edge": "i-worker"},
            "network": net,
        }

        def resource(role, **fields):
            return fields | {"Tags": [{"Key": ROLE, "Value": role}]}

        resources = {
            "attachments": [resource(k, TransitGatewayAttachmentId=k) for k in ("client", "nodes")],
            "tables": [
                resource(k, TransitGatewayRouteTableId=net[k])
                for k in ("return", "allowed", "excluded")
            ],
        }
        with (
            tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp,
            patch("main.session", return_value=self.aws),
            patch("main.discover", return_value=self.run),
            patch("cleanup.cluster_uid", return_value="expected"),
            patch("cleanup.get", return_value={"metadata": {"uid": "other"}}) as cluster,
            patch(
                "compute.instances",
                return_value=[
                    resource("client", InstanceId="i-client"),
                    resource("worker", InstanceId="i-worker"),
                ],
            ),
            patch("network.inventory", return_value=resources),
            patch("deploy.load"),
            patch("deploy.build", return_value=("new", "chart", "archive", "sha")) as build,
            patch("compute.kubectl", return_value=""),
            patch("deploy.local") as helm,
            patch("deploy.prepare") as prepare,
            patch("scenarios.run") as run,
        ):
            self.run.path = Path(tmp)
            (self.run.path / "state.json").write_text(json.dumps(state))
            with self.assertRaisesRegex(ValueError, "Kubeconfig"):
                main.main("test")
            cluster.return_value["metadata"]["uid"] = "expected"
            for bad in (
                {"client": "i-foreign"},
                {"network": net | {"allowed": "foreign"}},
                {"network": net | {"client": {"attachment": "foreign"}}},
            ):
                (self.run.path / "state.json").write_text(json.dumps(state | bad))
                with self.assertRaisesRegex(ValueError, "Unexpected"):
                    main.main("test")
            run.assert_not_called()
            (self.run.path / "state.json").write_text(json.dumps(state))
            main.main("test")
            build.assert_not_called()
            run.assert_called_once_with(self.run, state)
            main.main("deploy")
            prepare.assert_not_called()
            helm.assert_called_once()
            self.assertEqual(
                json.loads((self.run.path / "state.json").read_text())["version"], "new"
            )

    def test_renew_only_replaces_the_controller_session(self):
        sts = self.aws.client("sts")
        role = f"arn:aws:iam::123456789012:role/{self.run.name}-controller"
        credentials = {
            "AccessKeyId": "A" * 16,
            "SecretAccessKey": "test-key",
            "SessionToken": "test-token",
            "Expiration": datetime.now(UTC) + timedelta(hours=1),
        }
        with (
            tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp,
            patch.dict(os.environ, {"ACCEPTANCE_ACCOUNT": "123456789012"}, clear=True),
            patch("main.session", return_value=self.aws),
            patch("main.discover", return_value=self.run),
            patch("cleanup.load_state") as check,
            patch.object(self.aws, "client", return_value=sts),
            Stubber(sts) as stub,
            patch("deploy.kubectl") as kube,
        ):
            self.run.path = Path(tmp)
            stub.add_response(
                "assume_role",
                {"Credentials": credentials},
                {"RoleArn": role, "RoleSessionName": self.run.name, "DurationSeconds": 3600},
            )
            main.main("renew")
            check.assert_called_once_with(self.run)
            stub.assert_no_pending_responses()
        apply, restart, status = kube.call_args_list
        secret = json.loads(apply.kwargs["stdin"])
        self.assertEqual(
            secret["metadata"], {"name": "controller-aws", "namespace": "nektar-system"}
        )
        self.assertEqual(b64decode(secret["data"]["AWS_SESSION_TOKEN"]), b"test-token")
        self.assertEqual(restart.args[-2:], ("restart", "deployment/nektar-controller"))
        self.assertEqual(
            status.args[-3:], ("status", "deployment/nektar-controller", "--timeout=3m")
        )
        self.assertNotIn("test-token", str(self.run.record.mock_calls))

    def test_upgrade_before_failover(self):
        state = {
            "version": "previous",
            "network": {"client": {"attachment": "client"}, "allowed": "a", "excluded": "b"},
        }
        bundle = ("current", "chart", "archive", "sha")
        versions = []
        with (
            tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp,
            patch("scenarios.setup"),
            patch("scenarios.continuous"),
            patch("scenarios.traffic", side_effect=lambda _, run: versions.append(run["version"])),
            patch("scenarios.convergence"),
            patch("deploy.kubectl") as kube,
            patch("deploy.local") as helm,
            patch("scenarios.failures", side_effect=RuntimeError("failover")),
            self.assertRaisesRegex(RuntimeError, "failover"),
        ):
            self.run.path = Path(tmp)
            scenarios.run(self.run, state, bundle)
        self.assertEqual(versions, ["previous", "current"])
        helm.assert_called_once()
        self.assertEqual(
            json.loads(helm.call_args.kwargs["stdin"])["agent"]["image"]["tag"], "current"
        )
        self.assertEqual(state["version"], "current")
        self.assertFalse(any("restart" in c.args for c in kube.call_args_list))

    def test_failed_monitor_stop_cancels_the_ssm_command(self):
        ssm = self.aws.client("ssm")
        cmd = "0" * 36
        with (
            patch.object(self.aws, "client", return_value=ssm),
            patch("scenarios.command", side_effect=[None, None, TimeoutError("stop")]),
            Stubber(ssm) as stub,
        ):
            stub.add_response("send_command", {"Command": {"CommandId": cmd}})
            stub.add_response("cancel_command", {}, {"CommandId": cmd})
            with (
                self.assertRaisesRegex(TimeoutError, "stop"),
                scenarios.continuous(self.run, {"client": "i-12345678"}),
            ):
                pass
            stub.assert_no_pending_responses()

    def peering(self):
        neighbors = [["169.254.1.2", "169.254.1.3"], ["169.254.2.2", "169.254.2.3"]]
        bgp = [
            {"node": f"n{i}", "established": ips, "routesMatched": False}
            for i, ips in enumerate(neighbors)
        ]
        peers = [
            {
                "State": "available",
                "TransitGatewayConnectPeerId": f"peer{i}",
                "ConnectPeerConfiguration": {
                    "PeerAddress": f"10.10.0.{i + 1}",
                    "BgpConfigurations": [
                        {"TransitGatewayAddress": ip, "BgpStatus": "up"} for ip in ips
                    ],
                },
            }
            for i, ips in enumerate(neighbors)
        ]

        tunnels = [
            {
                "spec": {
                    "nodeRef": {"name": f"n{i}"},
                    "aws": {
                        "connectPeerID": f"peer{i}",
                        "applianceOuterAddress": f"10.10.0.{i + 1}",
                    },
                    "gre": {"remoteAddresses": ips},
                }
            }
            for i, ips in enumerate(neighbors)
        ]
        return tunnels, peers, bgp

    def test_sessions_must_match_each_worker_and_disabled_neighbor(self):
        workers = {"n0": "i-1", "n1": "i-2"}
        tunnels, peers, bgp = self.peering()
        swapped = [bgp[0] | {"node": "n1"}, bgp[1] | {"node": "n0"}]
        self.assertFalse(scenarios.sessions_match(workers, tunnels, peers, swapped, set()))

        peers[0]["ConnectPeerConfiguration"]["BgpConfigurations"][0]["BgpStatus"] = "down"
        bgp[0]["established"] = ["169.254.1.3"]
        self.assertTrue(scenarios.sessions_match(workers, tunnels, peers, bgp, {"169.254.1.2"}))
        self.assertFalse(scenarios.sessions_match(workers, tunnels, peers, bgp, {"169.254.1.3"}))

    def test_stale_cilium_counts_require_external_route_proof(self):
        state = {
            "workers": {"n0": "i-1", "n1": "i-2"},
            "network": {
                "client": {"attachment": "client"},
                "allowed": "a",
                "excluded": "b",
                "return": "r",
            },
        }
        tunnels, peers, bgp = self.peering()
        gateway = {
            "metadata": {"uid": "gateway", "generation": 1},
            "status": {
                "observedGeneration": 1,
                "attachments": [{"id": "connect", "association": "r", "propagation": ["a"]}],
                "bgp": bgp,
                "services": [{"name": "echo", "configuredPaths": 2, "ipv4": [scenarios.VIP]}],
            },
        }
        attachment = {
            "TransitGatewayAttachmentId": "connect",
            "State": "available",
            "Tags": [{"Key": "nektar.dvzr.io/gateway-uid", "Value": "gateway"}],
        }

        def route(cidr, *targets):
            return {
                "Routes": [
                    {
                        "DestinationCidrBlock": cidr,
                        "State": "active",
                        "Type": "propagated",
                        "TransitGatewayAttachments": [
                            {"TransitGatewayAttachmentId": target} for target in targets
                        ],
                    }
                ]
            }

        with (
            patch(
                "scenarios.get",
                side_effect=lambda _, kind: (
                    gateway if kind == scenarios.GATEWAY else {"items": tunnels}
                ),
            ),
            patch("cleanup.connect", return_value=([attachment], peers)),
            patch("cleanup.owned"),
            Stubber(self.run.ec2) as stub,
        ):
            for leak in (False, True):
                empty = {"Routes": []}
                for table, match, value, result in [
                    (
                        "a",
                        "exact-match",
                        "10.250.0.10/32",
                        route("10.250.0.10/32", "connect", "connect"),
                    ),
                    ("r", "exact-match", "10.20.0.0/16", route("10.20.0.0/16", "client")),
                    (
                        "b",
                        "longest-prefix-match",
                        "10.250.0.10",
                        route("10.250.0.0/24", "connect") if leak else empty,
                    ),
                ]:
                    stub.add_response(
                        "search_transit_gateway_routes",
                        result,
                        expected_params={
                            "TransitGatewayRouteTableId": table,
                            "Filters": [{"Name": "route-search." + match, "Values": [value]}],
                        },
                    )
                if leak:
                    with self.assertRaisesRegex(RuntimeError, "Leaked"):
                        scenarios.convergence(self.run, state)
                else:
                    scenarios.convergence(self.run, state)
            stub.assert_no_pending_responses()
