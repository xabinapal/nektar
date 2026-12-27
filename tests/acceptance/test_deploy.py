import io
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import cleanup
import deploy
from lab import PREFIX, ROOT, Lab
from test_lab import offline


class DeploymentTest(unittest.TestCase):
    def setUp(self):
        (ROOT / ".local").mkdir(exist_ok=True)
        self.run = Lab.new(offline(), "kubeadm")
        self.run.tgw = "tgw-01"
        self.run.record = Mock()

    def test_only_generated_image_tags_are_removed_even_after_partial_build(self):
        for failed in (False, True):
            with (
                self.subTest(failed=failed),
                tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp,
                patch("deploy.uuid4", return_value=Mock(hex="12345678")),
                patch("deploy.local") as local,
                patch("deploy.subprocess.Popen") as save,
                patch("deploy.subprocess.run") as remove,
                patch.object(Path, "read_bytes", return_value=b"chart"),
            ):
                self.run.path = Path(tmp)
                local.side_effect = ["revision", TimeoutError if failed else None, "a\nb\nc\nd"]
                proc = save.return_value.__enter__.return_value
                proc.stdout = io.BytesIO(b"archive")
                proc.wait.return_value = 0
                if failed:
                    with self.assertRaises(TimeoutError):
                        deploy.build(self.run, previous="stable")
                else:
                    deploy.build(self.run, previous="stable")
                    self.assertEqual(save.call_args.args[0][3:5], ["--platform", "linux/amd64"])
                    self.assertIn("nektar-agent:stable", save.call_args.args[0])
                remove.assert_called_once_with(
                    [
                        "docker",
                        "image",
                        "rm",
                        "nektar-controller:dev-revision-12345678",
                        "nektar-agent:dev-revision-12345678",
                    ],
                    check=not failed,
                )

    def test_chart(self):
        rendered = subprocess.check_output(
            ["helm", "template", "nektar", "charts/nektar", "-n", deploy.NAMESPACE, "-f", "-"],
            input=json.dumps(deploy.values("dev-test", "eu-west-1")),
            text=True,
            cwd=ROOT,
        )
        docs = rendered.split("\n---\n")
        for component, kind, port in (
            ("agent", "DaemonSet", 9081),
            ("controller", "Deployment", 9082),
        ):
            (workload,) = (doc for doc in docs if f"\nkind: {kind}\n" in doc)
            self.assertIn(f"nektar-{component}:dev-test", workload)
            self.assertIn("imagePullPolicy: Never", workload)
            self.assertIn("hostNetwork: true", workload)
            self.assertIn("dnsPolicy: ClusterFirstWithHostNet", workload)
            self.assertIn(f"hostPort: {port}", workload)
            self.assertIn(f"containerPort: {port}", workload)
            if component == "agent":
                self.assertNotIn("secretKeyRef:", workload)
            else:
                self.assertEqual(workload.count("secretKeyRef:"), 3)
                self.assertEqual(workload.count("name: controller-aws"), 3)
                for key in ("AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"):
                    self.assertIn(f"key: {key}", workload)
        self.assertNotIn("simulator", rendered)

    def test_import_digest_failure(self):
        with tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp:
            archive = Path(tmp) / "bad"
            archive.write_text("invalid")
            script = deploy.import_script(archive, "f" * 64, "test")
            result = subprocess.run(
                ["sh", "-ec", script], check=False, capture_output=True, text=True
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("FAILED", result.stdout)

    def test_recovery_checks_all_owners_before_deleting(self):
        lab = self.run
        lab.ec2 = Mock()
        lab.ec2.describe_transit_gateways.return_value = {
            "TransitGateways": [
                {
                    "Tags": lab.spec("transit-gateway", "gateway")[0]["Tags"]
                    + [{"Key": PREFIX + "cluster-uid", "Value": "cluster"}]
                }
            ]
        }
        lab.ec2.describe_transit_gateway_vpc_attachments.return_value = {
            "TransitGatewayVpcAttachments": [
                {
                    "Tags": lab.spec("transit-gateway-attachment", "nodes")[0]["Tags"],
                    "TransitGatewayId": lab.tgw,
                    "TransitGatewayAttachmentId": "transport",
                }
            ]
        }
        tags = [
            {"Key": PREFIX + k, "Value": v}
            for k, v in {
                "managed": "true",
                "cluster-uid": "cluster",
                "gateway-uid": "gateway",
                "spec-hash": "hash",
            }.items()
        ]
        attachment = {
            "TransitGatewayId": lab.tgw,
            "TransportTransitGatewayAttachmentId": "transport",
            "TransitGatewayAttachmentId": "connect",
            "State": "available",
            "Tags": tags,
        }
        peer = {
            "TransitGatewayAttachmentId": "connect",
            "TransitGatewayConnectPeerId": "p1",
            "State": "available",
            "Tags": tags,
        }
        with patch(
            "cleanup.connect", return_value=([attachment], [peer, peer | {"Tags": []}])
        ) as inventory:
            with self.assertRaisesRegex(ValueError, "ownership"):
                cleanup.recover(lab)
            lab.ec2.delete_transit_gateway_connect_peer.assert_not_called()
            inventory.return_value = ([attachment], [peer])
            self.assertFalse(cleanup.recover(lab))
            lab.ec2.delete_transit_gateway_connect_peer.assert_called_once_with(
                TransitGatewayConnectPeerId="p1"
            )
            lab.ec2.delete_transit_gateway_connect.assert_not_called()
            inventory.return_value = ([attachment], [])
            self.assertFalse(cleanup.recover(lab))
            lab.ec2.delete_transit_gateway_connect.assert_called_once_with(
                TransitGatewayAttachmentId="connect"
            )

    def test_finalizer_failure_still_destroys_infrastructure_and_fails_test(self):
        with (
            tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp,
            patch("cleanup.load_state", return_value={}),
            patch("cleanup.uninstall", side_effect=TimeoutError),
            patch("compute.destroy") as machines,
            patch("cleanup.connect", return_value=([], [])),
            patch("network.destroy") as network,
            patch("network.delete_gateway") as gateway,
            patch("iam.destroy"),
            patch("compute.volumes"),
        ):
            self.run.path = Path(tmp)
            (self.run.path / "state.json").write_text("{}")
            (self.run.path / "kubeconfig").touch()
            with self.assertRaises(ExceptionGroup):
                cleanup.down(self.run)
            machines.assert_called_once()
            network.assert_called_once()
            gateway.assert_called_once()

    def test_error_does_not_skip_other_cleanup_or_lose_anchor(self):
        with (
            patch("compute.destroy", return_value=True),
            patch("compute.volumes", side_effect=TimeoutError),
            patch("cleanup.connect", return_value=([], [])) as connect,
            patch("network.destroy") as network,
            patch("network.delete_gateway") as gateway,
            patch("iam.destroy", side_effect=ValueError),
            self.assertRaises(ExceptionGroup) as raised,
        ):
            cleanup.down(self.run)
        connect.assert_called_once()
        network.assert_called_once()
        gateway.assert_not_called()
        self.assertEqual(len(raised.exception.exceptions), 2)

    def test_template_failure_after_eks_termination_keeps_only_the_anchor(self):
        self.run.platform = "eks"
        with (
            patch("compute.instances", return_value=[]),
            patch("eks.destroy"),
            patch("eks.destroy_templates", side_effect=PermissionError),
            patch("compute.volumes") as volumes,
            patch("cleanup.connect", return_value=([], [])) as connect,
            patch("iam.destroy") as roles,
            patch("network.destroy") as network,
            patch("network.delete_gateway") as gateway,
            self.assertRaises(ExceptionGroup),
        ):
            cleanup.down(self.run)
        volumes.assert_called_once()
        connect.assert_called_once()
        network.assert_called_once_with(self.run, client_only=False)
        self.assertFalse(roles.call_args.kwargs["client_only"])
        gateway.assert_not_called()

    def test_live_cluster_protects_its_transport_but_releases_client(self):
        def running(lab, errors):
            with cleanup.attempt(errors, "cluster"):
                raise TimeoutError
            return False

        with (
            patch("compute.destroy", side_effect=running),
            patch("cleanup.connect") as connect,
            patch("network.destroy") as network,
            patch("network.delete_gateway") as gateway,
            patch("iam.destroy") as identities,
            self.assertRaises(ExceptionGroup),
        ):
            cleanup.down(self.run)
        connect.assert_not_called()
        network.assert_called_once_with(self.run, client_only=True)
        self.assertTrue(identities.call_args.kwargs["client_only"])
        gateway.assert_not_called()

    def test_short_successful_stream_must_retry_before_import(self):
        with (
            tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp,
            patch("deploy.kubectl"),
            patch("deploy.command") as cmd,
            patch(
                "subprocess.run",
                side_effect=[
                    Mock(returncode=0, stdout=d + "  /archive") for d in ("short", "digest")
                ],
            ) as stream,
        ):
            path = Path(tmp) / "images"
            path.touch()
            deploy.load(self.run, {"a": "i-1"}, ("dev", None, path, "digest"))
            self.assertEqual(stream.call_count, 2)
            cmd.assert_called_once()
            self.assertIn("digest", cmd.call_args.args[-1])

    def test_failed_transfer_removes_only_the_temporary_pod_and_file(self):
        with (
            tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp,
            patch("deploy.kubectl") as kube,
            patch("deploy.command") as cmd,
            patch("subprocess.run", side_effect=TimeoutError),
            self.assertRaises(TimeoutError),
        ):
            path = Path(tmp) / "images"
            path.touch()
            deploy.load(self.run, {"a": "i-1"}, ("dev", None, path, "sha"))
        pod = json.loads(kube.call_args_list[0].kwargs["stdin"])
        self.assertEqual(pod["spec"]["nodeName"], "a")
        self.assertFalse(pod["spec"]["automountServiceAccountToken"])
        (mount,) = pod["spec"]["volumes"]
        self.assertEqual(mount["hostPath"]["type"], "FileOrCreate")
        self.assertEqual(kube.call_args.args[1:4], ("delete", "pod", pod["metadata"]["name"]))
        cmd.assert_called_once_with(self.run, ["i-1"], "rm -f " + mount["hostPath"]["path"])
