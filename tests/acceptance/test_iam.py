import json
import os
import unittest
from datetime import UTC, datetime
from unittest.mock import Mock, patch

from botocore.stub import Stubber
from botocore.validate import validate_parameters

import iam
from lab import PREFIX, Lab
from test_lab import ACCOUNT, offline


@patch.dict(
    os.environ,
    ACCEPTANCE_ACCOUNT=ACCOUNT,
    ACCEPTANCE_BOUNDARY="arn:aws:iam::123456789012:policy/boundary",
)
class IdentityTest(unittest.TestCase):
    def setUp(self):
        self.aws = offline()

    def test_platform_identities_and_trust(self):
        for platform in ("kubeadm", "eks"):
            lab = Lab.new(self.aws, platform)
            api = self.aws.client("iam")
            client = Mock(spec=api)
            sts = Mock()
            sts.get_caller_identity.return_value = {"Account": ACCOUNT, "UserId": "runner"}
            with patch.object(
                self.aws, "client", side_effect={"iam": client, "sts": sts}.__getitem__
            ):
                iam.create(lab)
                profiles = {
                    c.kwargs["InstanceProfileName"]
                    for c in client.create_instance_profile.call_args_list
                }
                expected = {"client", "nodes"} if platform == "kubeadm" else {"client"}
                self.assertEqual(profiles, {lab.name + "-" + n for n in expected})
                expected = {"client", "nodes", "controller"}
                if platform == "eks":
                    expected.add("cluster")
                roles = {c.kwargs["RoleName"]: c.kwargs for c in client.create_role.call_args_list}
                self.assertEqual(set(roles), {lab.name + "-" + n for n in expected})
                for name, args in roles.items():
                    self.assertEqual(args["PermissionsBoundary"], os.environ["ACCEPTANCE_BOUNDARY"])
                    trust = json.loads(args["AssumeRolePolicyDocument"])["Statement"][0]
                    if name.endswith("-controller"):
                        self.assertEqual(trust["Condition"]["StringEquals"]["aws:userid"], "runner")
                    else:
                        service = "eks" if name.endswith("-cluster") else "ec2"
                        self.assertEqual(
                            trust["Principal"], {"Service": service + ".amazonaws.com"}
                        )
                net = {
                    "nodes": {"attachment": "tgw-attach-nodes"},
                    "client": {"attachment": "tgw-attach-client"},
                    "allowed": "rtb-a",
                    "return": "rtb-b",
                    "excluded": "rtb-c",
                }
                iam.put_controller_policy(lab, "uid", net)
                policy = client.put_role_policy.call_args.kwargs["PolicyDocument"]
                prefix = f"arn:aws:ec2:eu-west-1:{ACCOUNT}:transit-gateway-"
                resources = [prefix + k + "/*" for k in ("attachment", "connect-peer")]
                tables = [prefix + "route-table/" + k for k in ("rtb-a", "rtb-b")]
                self.assertIn("ec2:DescribeSubnets", json.loads(policy)["Statement"][0]["Action"])
                mutations = [
                    s
                    for s in json.loads(policy)["Statement"]
                    if any(not a.startswith(("ec2:Describe", "ec2:Get")) for a in s["Action"])
                ]
                transport, create, tag, owned, routing = mutations
                self.assertEqual(
                    transport,
                    {
                        "Effect": "Allow",
                        "Action": ["ec2:CreateTransitGatewayConnect"],
                        "Resource": prefix + "attachment/tgw-attach-nodes",
                    },
                )
                for stmt in (create, tag, owned):
                    self.assertCountEqual(stmt["Resource"], resources)
                for stmt, scope in [(create, "RequestTag"), (owned, "ResourceTag")]:
                    self.assertEqual(
                        stmt["Condition"],
                        {"StringEquals": {f"aws:{scope}/{PREFIX}cluster-uid": "uid"}},
                    )
                self.assertCountEqual(
                    create["Action"],
                    ["ec2:CreateTransitGatewayConnect", "ec2:CreateTransitGatewayConnectPeer"],
                )
                self.assertEqual(tag["Action"], ["ec2:CreateTags"])
                self.assertCountEqual(
                    tag["Condition"]["StringEquals"]["ec2:CreateAction"],
                    [a.removeprefix("ec2:") for a in create["Action"]],
                )
                self.assertCountEqual(routing["Resource"], tables)
                routes = [
                    "ec2:" + a
                    for a in (
                        "AssociateTransitGatewayRouteTable",
                        "DisassociateTransitGatewayRouteTable",
                        "EnableTransitGatewayRouteTablePropagation",
                        "DisableTransitGatewayRouteTablePropagation",
                    )
                ]
                self.assertCountEqual(routing["Action"], routes)
                self.assertCountEqual(
                    owned["Action"],
                    [
                        *routes,
                        "ec2:CreateTransitGatewayConnectPeer",
                        "ec2:DeleteTransitGatewayConnectPeer",
                        "ec2:DeleteTransitGatewayConnect",
                    ],
                )
                for call, args, kwargs in client.mock_calls:
                    op = api.meta.method_to_api_mapping[call]
                    validate_parameters(
                        kwargs, api.meta.service_model.operation_model(op).input_shape
                    )

    def test_partial_cleanup_refuses_foreign_roles_and_continues(self):
        lab = Lab.new(self.aws, "kubeadm")
        client = self.aws.client("iam")
        errors = []
        with (
            patch.object(self.aws, "client", return_value=client),
            Stubber(client) as stub,
            patch("lab.time.sleep"),
        ):

            def absent(op):
                stub.add_client_error(op, "NoSuchEntity")

            def role(name):
                return {
                    "RoleName": lab.name + "-" + name,
                    "RoleId": "R" * 16,
                    "Arn": iam.arn(lab, name),
                    "Path": "/",
                    "CreateDate": datetime.now(UTC),
                    "Tags": lab.spec("role", name)[0]["Tags"],
                }

            member = role("client")
            stub.add_response("get_role", {"Role": member})
            stub.add_response(
                "get_instance_profile",
                {
                    "InstanceProfile": {
                        "Path": "/",
                        "Arn": member["Arn"],
                        "InstanceProfileName": member["RoleName"],
                        "InstanceProfileId": "P" * 16,
                        "Roles": [member],
                        "CreateDate": datetime.now(UTC),
                        "Tags": member["Tags"],
                    }
                },
            )
            stub.add_response("remove_role_from_instance_profile", {})
            stub.add_response("delete_instance_profile", {})
            stub.add_response("detach_role_policy", {})
            stub.add_response("delete_role", {})
            absent("get_role")
            absent("get_instance_profile")
            stub.add_response("get_role", {"Role": role("nodes") | {"Tags": []}})
            stub.add_response("get_role", {"Role": role("controller")})
            absent("delete_role_policy")
            stub.add_response("delete_role", {})
            absent("get_role")
            iam.destroy(lab, errors)
            self.assertEqual(len(errors), 1)
            self.assertIn("ownership", str(errors[0]))
            stub.assert_no_pending_responses()
