"""Prevent cross-lab deletion and unsafe recovery after interruption."""

import hashlib
import os
import tempfile
from pathlib import Path
from unittest import TestCase
from unittest.mock import Mock, patch

import cleanup
import network
from lab import PREFIX, Lab


class CleanupTest(TestCase):
    def setUp(self):
        self.lab = Lab.new(Mock(region_name="eu-west-1"), "eks")
        self.lab.gateways = {"a": "tgw-a", "b": "tgw-b"}
        self.lab.path = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.lab.record = Mock()

    def test_swapped_table_cannot_authorize_deletion(self):
        table = {
            "TransitGatewayId": "tgw-a",
            "TransitGatewayRouteTableId": "rtb-a",
            "Tags": self.lab.tag_list("allowed-b"),
        }
        with (
            patch("network.inventory", return_value={"tables": [table]}),
            self.assertRaisesRegex(ValueError, "Unexpected tables"),
        ):
            network.destroy(self.lab)
        self.lab.ec2.delete_transit_gateway_route_table.assert_not_called()

    @patch.dict(os.environ, ACCEPTANCE_ACCOUNT="123456789012")
    def test_recovery_checks_gateway_uid_before_deleting_connect(self):
        run = self.lab
        ec2 = run.ec2
        cluster_tag = {"Key": PREFIX + "cluster-uid", "Value": "cluster"}
        gateway = {
            "TransitGatewayId": "tgw-a",
            "State": "available",
            "OwnerId": "123456789012",
            "Tags": [*run.tag_list("gateway-a"), cluster_tag],
        }
        transport = {
            "TransitGatewayId": "tgw-a",
            "TransitGatewayAttachmentId": "transport",
            "VpcId": "vpc",
            "Tags": run.tag_list("transport-a"),
        }
        ec2.describe_transit_gateways.return_value = {"TransitGateways": [gateway]}
        ec2.describe_transit_gateway_vpc_attachments.return_value = {
            "TransitGatewayVpcAttachments": [transport]
        }
        side = {
            "gateway": "tgw-a",
            "transport": "transport",
            "uid": "original",
            "tokens": {"token": None},
        }
        state = {"cluster": "cluster", "network": {"nodes": {"vpc": "vpc"}, "sides": {"a": side}}}
        digest = hashlib.sha256(b"tgw-a/transport/gre/token").hexdigest()
        attachment = {
            "TransitGatewayId": "tgw-a",
            "TransitGatewayAttachmentId": "connect",
            "TransportTransitGatewayAttachmentId": "transport",
            "State": "available",
            "Options": {"Protocol": "gre"},
            "Tags": [
                cluster_tag,
                {"Key": PREFIX + "gateway-uid", "Value": "other"},
                {"Key": PREFIX + "managed", "Value": "true"},
                {"Key": PREFIX + "attachment", "Value": "token"},
                {"Key": PREFIX + "spec-hash", "Value": digest},
            ],
        }
        ec2.describe_transit_gateway_connects.return_value = {
            "TransitGatewayConnects": [attachment]
        }
        ec2.describe_transit_gateway_connect_peers.return_value = {"TransitGatewayConnectPeers": []}
        with self.assertRaisesRegex(ValueError, "ownership"):
            cleanup.recover(run, state, "a")
        ec2.delete_transit_gateway_connect.assert_not_called()
        self.assertIsNone(side["tokens"]["token"])

    def test_interrupted_replacement_verifies_survivor(self):
        state = {
            "workers": {"one": "old", "two": "live"},
            "network": {"nodes": {"vpc": "nodes"}},
            "retiringWorker": {"instance": "old", "node": "one", "uid": "uid"},
        }
        phases = {"old": "terminated", "live": "running"}

        def describe(*, InstanceIds):
            (instance,) = InstanceIds
            row = {
                "InstanceId": instance,
                "State": {"Name": phases[instance]},
                "Tags": self.lab.tag_list("worker"),
            }
            if instance == "live":
                row["VpcId"] = "nodes"
            return {"Reservations": [{"Instances": [row]}]}

        self.lab.ec2.describe_instances.side_effect = describe
        self.assertEqual(cleanup.workers_running(self.lab, state), {"live"})
        phases["old"] = "running"
        with self.assertRaises(ValueError):
            cleanup.workers_running(self.lab, state)

    def test_lost_vpc_create_survives_an_empty_scan_and_resumes_by_id(self):
        run = self.lab
        run.save({"network": {"sides": {}}, "pending": ["Vpc", "nodes"]})
        run.ec2.describe_vpcs.return_value = {"Vpcs": []}
        with patch("lab.time.sleep", side_effect=TimeoutError), self.assertRaises(TimeoutError):
            cleanup.down(run)
        run.ec2.delete_transit_gateway.assert_not_called()
        run.ec2.describe_vpcs.return_value = {
            "Vpcs": [{"VpcId": "vpc", "Tags": run.tag_list("nodes")}]
        }
        network.recover_create(run, run.read())
        self.assertEqual(run.read()["network"]["nodes"]["vpc"], "vpc")

    @patch.dict(os.environ, ACCEPTANCE_ACCOUNT="123456789012")
    def test_final_delete_loses_reply_and_confirms_by_id(self):
        ec2 = self.lab.ec2
        gateway = {
            "TransitGatewayId": "tgw-a",
            "OwnerId": "123456789012",
            "State": "available",
            "Tags": self.lab.tag_list("gateway-a"),
        }

        def describe(*, TransitGatewayIds):
            self.assertEqual(TransitGatewayIds, ["tgw-a"])
            if ec2.delete_transit_gateway.called:
                gateway["State"] = "deleted"
            return {"TransitGateways": [gateway]}

        ec2.describe_transit_gateways.side_effect = describe
        ec2.delete_transit_gateway.side_effect = TimeoutError("lost reply")
        with patch("lab.time.sleep"):
            network.delete_gateway(self.lab, "a")
        ec2.delete_transit_gateway.assert_called_once_with(TransitGatewayId="tgw-a")
        self.assertEqual(gateway["State"], "deleted")
