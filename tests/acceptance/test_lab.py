import os
import unittest
from unittest.mock import Mock, patch

import boto3
from botocore.exceptions import ReadTimeoutError
from botocore.stub import Stubber

import lab
import network

ACCOUNT = "123456789012"


def offline():
    session = boto3.Session(
        region_name="eu-west-1", aws_access_key_id="offline", aws_secret_access_key="offline"
    )

    def reject(**kwargs):
        raise AssertionError("Unexpected AWS request")

    session.events.register("before-send.*.*", reject)
    return session


@patch.dict(os.environ, {"ACCEPTANCE_ACCOUNT": ACCOUNT, "AWS_REGION": "eu-west-1"})
class LabTest(unittest.TestCase):
    def setUp(self):
        self.aws = offline()
        self.run = lab.Lab.new(self.aws, "eks")
        self.run.record = Mock()

    def test_wrong_account(self):
        with (
            patch("boto3.Session", return_value=self.aws),
            patch.object(self.aws, "client") as client,
        ):
            client.return_value.get_caller_identity.return_value = {"Account": "999999999999"}
            with self.assertRaisesRegex(ValueError, "account differs"):
                lab.session()
            client.assert_called_once_with("sts")

    def test_discovery_skips_incomplete_foreign_and_deleted(self):
        gateway = {
            "TransitGatewayId": "tgw-01",
            "State": "available",
            "OwnerId": ACCOUNT,
            "Tags": self.run.spec("transit-gateway", "gateway")[0]["Tags"],
        }
        with (
            Stubber(self.run.ec2) as stub,
            patch.object(self.aws, "client", return_value=self.run.ec2),
        ):
            stub.add_response(
                "describe_transit_gateways",
                {
                    "TransitGateways": [
                        gateway | {"Tags": gateway["Tags"][:-1]},
                        gateway | {"OwnerId": "other"},
                        gateway | {"State": "deleted"},
                    ],
                    "NextToken": "page",
                },
            )
            stub.add_response("describe_transit_gateways", {"TransitGateways": [gateway]})
            self.assertEqual(lab.discover(self.aws).id, self.run.id)
            stub.assert_no_pending_responses()

    def test_transport_routes_and_propagation(self):
        # Botocore validates request and response shapes even without credentials.
        with (
            Stubber(self.run.ec2) as stub,
            patch.object(self.aws, "client", return_value=self.run.ec2) as client,
        ):

            def add(name, **response):
                stub.add_response(name, response)

            add(
                "describe_availability_zones",
                AvailabilityZones=[{"ZoneName": z} for z in ("a", "b")],
            )
            add("create_transit_gateway", TransitGateway={"TransitGatewayId": "tgw-1"})
            for role, count in (("nodes", 2), ("client", 1)):
                add("create_vpc", Vpc={"VpcId": role})
                add("describe_vpcs", Vpcs=[{"State": "available"}])
                add("modify_vpc_attribute")
                add("create_internet_gateway", InternetGateway={"InternetGatewayId": "igw"})
                add("attach_internet_gateway")
                add("describe_route_tables", RouteTables=[{"RouteTableId": role}])
                add("create_route", Return=True)
                for i in range(count):
                    add("create_subnet", Subnet={"SubnetId": role + str(i)})
                    add("modify_subnet_attribute")
            add("describe_transit_gateways", TransitGateways=[{"State": "available"}])
            for role, subnets in (("nodes", ["nodes0", "nodes1"]), ("client", ["client0"])):
                stub.add_response(
                    "create_transit_gateway_vpc_attachment",
                    {"TransitGatewayVpcAttachment": {"TransitGatewayAttachmentId": role}},
                    {
                        "TransitGatewayId": "tgw-1",
                        "VpcId": role,
                        "SubnetIds": subnets,
                        "TagSpecifications": self.run.spec("transit-gateway-attachment", role),
                    },
                )
            for table in ("allowed", "excluded", "return"):
                add(
                    "create_transit_gateway_route_table",
                    TransitGatewayRouteTable={"TransitGatewayRouteTableId": table},
                )
            for role, destination in (("nodes", network.GRE), ("client", network.SERVICES)):
                stub.add_response(
                    "describe_transit_gateway_vpc_attachments",
                    {"TransitGatewayVpcAttachments": [{"State": "available"}]},
                    {"TransitGatewayAttachmentIds": [role]},
                )
                stub.add_response(
                    "create_route",
                    {"Return": True},
                    {
                        "RouteTableId": role,
                        "DestinationCidrBlock": destination,
                        "TransitGatewayId": "tgw-1",
                    },
                )
                table = "excluded" if role == "nodes" else "allowed"
                stub.add_response(
                    "associate_transit_gateway_route_table",
                    {},
                    {"TransitGatewayRouteTableId": table, "TransitGatewayAttachmentId": role},
                )
                association = {"State": "associated", "TransitGatewayRouteTableId": table}
                stub.add_response(
                    "describe_transit_gateway_attachments",
                    {"TransitGatewayAttachments": [{"Association": association}]},
                    {"TransitGatewayAttachmentIds": [role]},
                )
            stub.add_response(
                "enable_transit_gateway_route_table_propagation",
                {},
                {"TransitGatewayRouteTableId": "return", "TransitGatewayAttachmentId": "client"},
            )
            network.create(self.run)
            self.assertEqual(client.call_args.kwargs["config"].retries["total_max_attempts"], 1)
            stub.assert_no_pending_responses()

    def test_lost_create_response_recovers_only_this_runs_gateway(self):
        other = lab.Lab.new(self.aws, "eks")
        recovered = lab.Lab(self.aws, self.run.id, "eks", "tgw-01")
        self.run.ec2 = Mock()
        self.run.ec2.describe_availability_zones.return_value = {
            "AvailabilityZones": [{"ZoneName": "a"}, {"ZoneName": "b"}]
        }
        self.run.ec2.create_transit_gateway.side_effect = ReadTimeoutError(endpoint_url="offline")
        with (
            patch.object(self.aws, "client", return_value=self.run.ec2),
            patch("network.discover", side_effect=[other, recovered]),
            patch("lab.time.sleep"),
            patch("network.delete_gateway") as delete,
            self.assertRaises(ReadTimeoutError),
        ):
            network.create(self.run)
        delete.assert_called_once_with(recovered)
        self.run.ec2.create_vpc.assert_not_called()

    def test_failed_attachment_stops_setup_immediately(self):
        with Stubber(self.run.ec2) as stub:
            stub.add_response(
                "describe_transit_gateway_vpc_attachments",
                {"TransitGatewayVpcAttachments": [{"State": "failed"}]},
            )
            with self.assertRaisesRegex(RuntimeError, "failed"):
                network.attachment_ready(self.run.ec2, "failed-id")

    def test_partial_cleanup_deletes_only_owned_resources_before_gateway(self):
        self.run.tgw = "tgw-1"
        with Stubber(self.run.ec2) as stub, patch("lab.time.sleep"):
            foreign = {"VpcId": "foreign", "Tags": self.run.spec("vpc", "client")[0]["Tags"][:-3]}
            failed = {
                "TransitGatewayId": "tgw-1",
                "State": "failed",
                "Tags": self.run.spec("transit-gateway-attachment", "nodes")[0]["Tags"],
            }
            eni = {
                "NetworkInterfaceId": "eni-ours",
                "VpcId": "mine",
                "Status": "available",
                "TagSet": self.run.spec("network-interface", "cilium")[0]["Tags"],
            }
            for vpcs in [
                [foreign, {"VpcId": "mine", "Tags": self.run.spec("vpc", "nodes")[0]["Tags"]}],
                [foreign],
            ]:
                stub.add_response("describe_vpcs", {"Vpcs": vpcs})
                stub.add_response(
                    "describe_transit_gateway_vpc_attachments",
                    {"TransitGatewayVpcAttachments": [failed]},
                )
                stub.add_response(
                    "describe_transit_gateway_route_tables", {"TransitGatewayRouteTables": []}
                )
                stub.add_response("describe_subnets", {"Subnets": []})
                stub.add_response("describe_internet_gateways", {"InternetGateways": []})
                if len(vpcs) > 1:
                    stub.add_response(
                        "describe_network_interfaces",
                        {
                            "NetworkInterfaces": [
                                eni,
                                eni | {"NetworkInterfaceId": "eni-foreign", "TagSet": []},
                                eni | {"NetworkInterfaceId": "eni-wrong-vpc", "VpcId": "other"},
                                eni
                                | {
                                    "NetworkInterfaceId": "eni-used",
                                    "Status": "in-use",
                                    "Attachment": {"Status": "attached"},
                                },
                                eni
                                | {"NetworkInterfaceId": "eni-managed", "RequesterManaged": True},
                            ]
                        },
                    )
                    stub.add_response(
                        "delete_network_interface", {}, {"NetworkInterfaceId": "eni-ours"}
                    )
                    stub.add_response("delete_vpc", {}, {"VpcId": "mine"})
            stub.add_response(
                "describe_transit_gateways",
                {
                    "TransitGateways": [
                        {
                            "State": "available",
                            "Tags": self.run.spec("transit-gateway", "gateway")[0]["Tags"],
                        }
                    ]
                },
            )
            stub.add_response("delete_transit_gateway", {}, {"TransitGatewayId": "tgw-1"})
            stub.add_response("describe_transit_gateways", {"TransitGateways": []})
            network.destroy(self.run)
            network.delete_gateway(self.run)
            stub.assert_no_pending_responses()
