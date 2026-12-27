import base64
import io
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

from botocore.stub import Stubber

import compute
import eks
import kubeadm
from lab import ROOT, Lab
from test_lab import ACCOUNT, offline


@patch.dict(
    os.environ,
    {
        "ACCEPTANCE_ACCOUNT": ACCOUNT,
        "ACCEPTANCE_RUNNER_IP": "8.8.8.8",
    },
)
class ComputeTest(unittest.TestCase):
    def setUp(self):
        self.aws = offline()
        self.run = Lab.new(self.aws, "eks")

    def test_api_allowlist(self):
        self.assertEqual(compute.runner(), "8.8.8.8/32")
        for value in ("0.0.0.0/0", "10.0.0.1", ""):
            with patch.dict(os.environ, ACCEPTANCE_RUNNER_IP=value), self.assertRaises(ValueError):
                compute.runner()

    def test_managed_cluster_boots_before_cni(self):
        lab = self.run
        lab.record = Mock()
        lab.ec2 = Mock()
        lab.ec2.run_instances.return_value = {"Instances": [{"InstanceId": "client"}]}
        lab.ec2.create_launch_template.return_value = {
            "LaunchTemplate": {"LaunchTemplateId": "lt-01"}
        }
        api = Mock()
        api.describe_cluster.return_value = {
            "cluster": {
                "endpoint": "https://api.eks.test",
                "resourcesVpcConfig": {"clusterSecurityGroupId": "sg-01"},
            }
        }
        ssm = Mock()
        ssm.get_parameter.return_value = {"Parameter": {"Value": "ami-test"}}
        workers = [
            {
                "InstanceId": f"i-{n}",
                "PrivateIpAddress": f"10.0.0.{n}",
                "Tags": lab.spec("instance", "worker")[0]["Tags"],
            }
            for n in (1, 2)
        ]
        managed = Mock()
        managed.attach_mock(api, "eks")
        with (
            patch.object(self.aws, "client", side_effect={"ssm": ssm, "eks": api}.__getitem__),
            patch("eks.local"),
            patch("eks.ready", return_value=workers),
            patch("compute.command", return_value=["ens5", "ens5"]),
            patch("compute.local") as helm,
            patch("compute.kubectl") as kube,
            patch("compute.register", return_value={"one": "i-1", "two": "i-2"}),
        ):
            managed.attach_mock(helm, "helm")
            managed.attach_mock(kube, "kubectl")
            compute.bootstrap(lab, {"nodes": {"subnets": ["a", "b"]}, "client": {"subnets": ["c"]}})
        cluster = api.create_cluster.call_args.kwargs
        self.assertNotIn("clientRequestToken", cluster)
        self.assertIs(cluster["bootstrapSelfManagedAddons"], False)
        self.assertEqual(cluster["resourcesVpcConfig"]["publicAccessCidrs"], ["8.8.8.8/32"])
        self.assertEqual(cluster["roleArn"], f"arn:aws:iam::{ACCOUNT}:role/{lab.name}-cluster")
        group = api.create_nodegroup.call_args.kwargs
        self.assertTrue(group["nodeRole"].endswith(lab.name + "-nodes"))
        self.assertEqual(group["launchTemplate"], {"id": "lt-01", "version": "1"})
        data = lab.ec2.create_launch_template.call_args.kwargs["LaunchTemplateData"]
        self.assertIn(lab.spec("instance", "worker")[0], data["TagSpecifications"])
        self.assertEqual(api.create_addon.call_args.kwargs["addonName"], "coredns")
        values = json.loads(helm.call_args.kwargs["stdin"])
        self.assertEqual(values["ipam"]["mode"], "eni")
        self.assertEqual(values["cluster"]["name"], lab.id)
        self.assertEqual(values["eni"]["gcTags"], lab.tags | {compute.ROLE: "cilium"})
        self.assertTrue(values["kubeProxyReplacement"])
        self.assertEqual(values["k8sServiceHost"], "api.eks.test")
        steps = [c[0] for c in managed.mock_calls]
        self.assertLess(steps.index("eks.create_nodegroup"), steps.index("helm"))
        self.assertLess(steps.index("kubectl"), steps.index("helm"))
        self.assertEqual(
            kube.call_args_list[0].args[1:7],
            ("auth", "can-i", "watch", "deployments.apps", "-n", "kube-system"),
        )
        self.assertLess(steps.index("helm"), steps.index("eks.create_addon"))

    def test_refuse_foreign_cluster(self):
        api = self.aws.client("eks")
        with Stubber(api) as stub, patch.object(self.aws, "client", return_value=api):
            stub.add_response("describe_cluster", {"cluster": {"status": "ACTIVE", "tags": {}}})
            with self.assertRaisesRegex(ValueError, "ownership"):
                eks.destroy(self.run)

    def test_kubeadm_bootstrap(self):
        self.run.platform = "kubeadm"
        with (
            Stubber(self.run.ec2) as stub,
            patch("kubeadm.configure"),
            patch(
                "kubeadm.ready",
                return_value=[
                    {
                        "InstanceId": "master",
                        "PublicIpAddress": "8.8.8.8",
                        "PrivateIpAddress": "10.10.0.2",
                    }
                ],
            ),
            patch("kubeadm.command") as cmd,
        ):
            stub.add_response(
                "describe_security_groups", {"SecurityGroups": [{"GroupId": "sg-01"}]}
            )
            stub.add_response("authorize_security_group_ingress", {})
            for name in ("master", "w1", "w2"):
                stub.add_response("run_instances", {"Instances": [{"InstanceId": name}]})
            cmd.side_effect = [
                [],
                [],
                [
                    "kubeadm join 10.10.0.2:6443 --token abcdef.1234567890123456 --discovery-token-ca-cert-hash sha256:"
                    + "a" * 64
                ],
                [],
                [],
            ]
            _, host, port = kubeadm.start(
                self.run, {"subnets": ["a", "b"], "vpc": "vpc-1"}, "ubuntu"
            )
            self.assertEqual((host, port), ("10.10.0.2", 6443))
            self.assertIn("--skip-phases=addon/kube-proxy", cmd.call_args_list[1].args[2])
            for call in cmd.call_args_list:
                subprocess.run(["sh", "-n"], input=call.args[2], text=True, check=True)
            stub.assert_no_pending_responses()

    def test_kubeadm_client_key_stays_local(self):
        (ROOT / ".local").mkdir(exist_ok=True)
        with tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp:
            self.run.path = Path(tmp)
            subprocess.run(
                [
                    "openssl",
                    "req",
                    "-new",
                    "-x509",
                    "-newkey",
                    "ec",
                    "-pkeyopt",
                    "ec_paramgen_curve:prime256v1",
                    "-nodes",
                    "-keyout",
                    "ca.key",
                    "-out",
                    "ca.crt",
                    "-subj",
                    "/CN=test",
                ],
                cwd=tmp,
                check=True,
            )

            def sign(_, ids, script):
                self.assertNotIn("PRIVATE KEY", script)
                script = (
                    script.replace("cd /etc/kubernetes/pki", "")
                    .replace("base64 -w0 ca.crt", "openssl base64 -A -in ca.crt")
                    .replace("base64 -w0", "openssl base64 -A")
                )
                return [subprocess.check_output(["sh", "-ec", script], cwd=tmp, text=True)]

            with patch("kubeadm.command", side_effect=sign):
                kubeadm.configure(self.run, "master", "8.8.8.8")
            self.assertEqual(compute.kubectl(self.run, "config", "current-context").strip(), "lab")
            data = compute.kubectl(
                self.run,
                "config",
                "view",
                "--raw",
                "-o",
                "jsonpath={.users[0].user.client-certificate-data}",
            )

            subprocess.run(
                ["openssl", "verify", "-CAfile", "ca.crt"],
                input=base64.b64decode(data),
                check=True,
                cwd=tmp,
            )

    def test_ssm_checks_each_node(self):
        ssm = self.aws.client("ssm")
        cmd = "0" * 36
        ids = ["i-00000001", "i-00000002"]
        with (
            Stubber(ssm) as stub,
            patch.object(self.aws, "client", return_value=ssm),
            patch("lab.time.sleep"),
            patch("sys.stderr", new_callable=io.StringIO) as stderr,
        ):
            stub.add_response("send_command", {"Command": {"CommandId": cmd}})
            stub.add_client_error("get_command_invocation", "InvocationDoesNotExist")
            stub.add_response(
                "get_command_invocation", {"Status": "Success", "StandardOutputContent": "ok"}
            )
            reason = "cannot create /etc/containerd/config.toml: Directory nonexistent"
            stub.add_response(
                "get_command_invocation",
                {
                    "Status": "Failed",
                    "ResponseCode": 2,
                    "StandardErrorContent": reason + "\n--token abcdef.1234567890123456",
                    "StandardOutputContent": "private output",
                },
            )
            with self.assertRaisesRegex(RuntimeError, ids[0] + " returned Failed"):
                compute.command(self.run, ids, "true")
            output = stderr.getvalue()
            self.assertIn(ids[0], output)
            self.assertIn("exit 2", output)
            self.assertIn(reason, output)
            self.assertNotIn("abcdef.1234567890123456", output)
            self.assertNotIn("private output", output)
            stub.assert_no_pending_responses()

    def test_bootstrap_diagnostics_keep_reachable_nodes_when_api_and_worker_fail(self):
        (ROOT / ".local").mkdir(exist_ok=True)
        lab = self.run
        lab.record = Mock()
        nodes = [
            {
                "InstanceId": role,
                "State": {"Name": "running"},
                "Tags": lab.spec("instance", role)[0]["Tags"],
            }
            for role in ("control", "worker-0", "client")
        ]
        ssm = Mock()
        ssm.send_command.return_value = {"Command": {"CommandId": "network"}}
        ssm.get_command_invocation.side_effect = [
            {"Status": "Success", "StandardOutputContent": "default via 10.10.0.1"},
            {"Status": "InProgress"},
        ]
        with (
            tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp,
            patch("compute.kubectl", side_effect=TimeoutError("API offline")),
            patch("compute.instances", return_value=nodes),
            patch.object(lab.aws, "client", return_value=ssm),
            patch("lab.time.monotonic", side_effect=[0, 60]),
            patch("sys.stderr", new_callable=io.StringIO) as stderr,
        ):
            lab.path = Path(tmp)
            (lab.path / "kubeconfig").touch()
            compute.diagnose(lab)
        self.assertIn("API offline", stderr.getvalue())
        self.assertEqual(ssm.send_command.call_args.kwargs["InstanceIds"], ["control", "worker-0"])
        lab.record.assert_called_once_with(
            "node network", instance="control", output="default via 10.10.0.1"
        )

    def test_eks_failure_still_terminates_client(self):
        self.run.ec2 = Mock()
        errors = []
        client = {
            "InstanceId": "client",
            "State": {"Name": "running"},
            "Tags": self.run.spec("instance", "client")[0]["Tags"],
        }
        with (
            patch("compute.instances", side_effect=[[client], []]),
            patch("lab.time.sleep"),
            patch("eks.destroy", side_effect=TimeoutError),
        ):
            self.assertFalse(compute.destroy(self.run, errors))
        self.run.ec2.terminate_instances.assert_called_once_with(InstanceIds=["client"])
        self.assertEqual(len(errors), 1)

    def test_replacement_checks_worker_and_terminates_before_approval(self):
        lab = self.run
        lab.record = Mock()
        lab.ec2 = Mock()
        state = {"workers": {"a": "i-old", "b": "i-keep"}}
        worker = {
            "PrivateIpAddress": "10.0.0.1",
            "InstanceId": "i-old",
            "Tags": lab.spec("instance", "worker")[0]["Tags"],
        }
        new = worker | {"PrivateIpAddress": "10.0.0.3", "InstanceId": "i-new"}
        node = {
            "metadata": {"uid": "old"},
            "status": {"addresses": [{"type": "InternalIP", "address": "10.0.0.1"}]},
        }
        lease = {"metadata": {"uid": "exact", "name": "lease"}, "spec": {"nodeRef": {"uid": "old"}}}
        (ROOT / ".local").mkdir(exist_ok=True)
        with (
            tempfile.TemporaryDirectory(dir=ROOT / ".local") as tmp,
            patch("compute.instances", return_value=[worker, worker | {"InstanceId": "i-keep"}]),
            patch("compute.get") as get,
            patch("compute.ready", return_value=[new]),
            patch("compute.register", return_value={"c": "i-new"}),
            patch("compute.kubectl") as kube,
        ):
            lab.path = Path(tmp)
            waiter = lab.ec2.get_waiter.return_value
            get.side_effect = [node, {"items": [lease]}]
            waiter.wait.side_effect = TimeoutError
            with self.assertRaises(TimeoutError):
                compute.replace(lab, state, "a")
            kube.assert_not_called()
            lab.ec2.reset_mock()
            waiter.wait.side_effect = None
            get.side_effect = [node, {"items": [lease]}, {"items": [node]}]
            self.assertEqual(compute.replace(lab, state, "a"), {"c": "i-new"})
            lab.ec2.terminate_instances.assert_called_once_with(InstanceIds=["i-old"])
            lab.ec2.get_waiter.assert_called_once_with("instance_terminated")
            waiter.wait.assert_called_once_with(InstanceIds=["i-old"])
            delete = kube.call_args_list[0]
            self.assertEqual(delete.args[1:], ("delete", "--raw", "/api/v1/nodes/a", "-f", "-"))
            self.assertEqual(json.loads(delete.kwargs["stdin"])["preconditions"], {"uid": "old"})
            self.assertEqual(kube.call_args.args[-1], "nektar.dvzr.io/abandon-node=exact")
            self.assertEqual(
                json.loads((lab.path / "state.json").read_text())["workers"],
                {"b": "i-keep", "c": "i-new"},
            )
            for observed in ([], [{"metadata": {"uid": "new"}}]):
                kube.reset_mock()
                get.side_effect = [node, {"items": [lease]}, {"items": observed}]
                compute.replace(lab, {"workers": {"a": "i-old", "b": "i-keep"}}, "a")
                kube.assert_called_once()
                self.assertEqual(kube.call_args.args[1], "annotate")
