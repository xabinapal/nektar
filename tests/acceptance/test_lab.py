"""Guards on provisioning, IAM permissions and recovery of billable resources."""

import json
import os
import tempfile
from pathlib import Path
from unittest import TestCase
from unittest.mock import Mock, patch

import iam
import lab
import main
import network

ACCOUNT = "123456789012"


@patch.dict(os.environ, ACCEPTANCE_ACCOUNT=ACCOUNT, AWS_REGION="eu-west-1")
class LabTest(TestCase):
    def setUp(self):
        self.lab = lab.Lab.new(Mock(region_name="eu-west-1"), "eks")
        self.lab.path = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.lab.record = Mock()

    def test_ci_cannot_access_aws(self):
        with patch.dict(os.environ, CI="true"), patch("main.session") as session:
            with self.assertRaisesRegex(ValueError, "local only"):
                main.main("acceptance")
            session.assert_not_called()

    def test_wrong_account(self):
        with patch("boto3.Session") as session:
            session.return_value.get_available_regions.return_value = ["eu-west-1"]
            session.return_value.client.return_value.get_caller_identity.return_value = {
                "Account": "999999999999"
            }
            with self.assertRaisesRegex(ValueError, "account differs"):
                lab.session()

    def test_lost_create_response_recovers_only_the_requested_side(self):
        run = self.lab
        run.gateways = {"a": "tgw-a"}
        state = {"network": {"sides": {"a": {"gateway": "tgw-a"}}}}
        run.ec2.describe_transit_gateways.return_value = {
            "TransitGateways": [
                {
                    "TransitGatewayId": "tgw-" + name,
                    "OwnerId": ACCOUNT,
                    "State": "pending",
                    "Tags": run.tag_list("gateway-" + name),
                }
                for name in ("a", "b")
            ]
        }
        create = Mock(side_effect=TimeoutError("lost reply"))
        with self.assertRaisesRegex(TimeoutError, "lost reply"):
            network.create_once(run, state, "TransitGateway", "gateway-b", create)
        create.assert_called_once()
        self.assertEqual(run.read()["network"]["sides"]["b"]["gateway"], "tgw-b")
        self.assertEqual(run.gateways, {"a": "tgw-a", "b": "tgw-b"})

    def test_controller_writes_are_limited_to_the_run(self):
        sides = {
            name: {
                role: f"{role}-{name}" for role in ("transport", "allowed", "return", "excluded")
            }
            for name in ("a", "b")
        }
        iam.put_controller_policy(self.lab, "cluster", {"sides": sides})
        request = self.lab.aws.client("iam").put_role_policy.call_args.kwargs
        policy = json.loads(request["PolicyDocument"])
        # The existing transport has no request tags. Unconditional writes must
        # stay within the lab transports and the four selected route tables.
        prefix = f"arn:aws:ec2:eu-west-1:{ACCOUNT}:transit-gateway-"
        tables = {
            prefix + "route-table/" + role + "-" + name
            for role in ("allowed", "return")
            for name in ("a", "b")
        }
        transports = {prefix + "attachment/transport-" + n for n in sides}
        grants, deletions = {}, set()
        uid = lab.PREFIX + "cluster-uid"
        for statement in policy["Statement"]:
            scope = statement.get("Condition", {}).get("StringEquals", {})
            if "aws:RequestTag/" + uid in scope:
                self.assertEqual(scope["aws:RequestTag/" + uid], "cluster")
            for action in statement["Action"]:
                if "Condition" not in statement:
                    grants.setdefault(action, set()).update(statement["Resource"])
                elif action.startswith("ec2:Delete"):
                    self.assertEqual(scope["aws:ResourceTag/" + uid], "cluster")
                    deletions.add(action)
        self.assertEqual(
            deletions, {"ec2:DeleteTransitGatewayConnect", "ec2:DeleteTransitGatewayConnectPeer"}
        )
        self.assertEqual(
            grants,
            {
                "ec2:CreateTransitGatewayConnect": transports,
                "ec2:AssociateTransitGatewayRouteTable": tables,
                "ec2:DisassociateTransitGatewayRouteTable": tables,
                "ec2:EnableTransitGatewayRouteTablePropagation": tables,
                "ec2:DisableTransitGatewayRouteTablePropagation": tables,
            },
        )

    def test_partial_cleanup_refuses_foreign_roles(self):
        client = self.lab.aws.client("iam")
        client.get_role.return_value = {"Role": {"Tags": []}}
        errors = []
        iam.destroy(self.lab, errors, client_only=True)
        self.assertIn("ownership", str(errors[0]))
        client.delete_role.assert_not_called()
        client.delete_instance_profile.assert_not_called()
