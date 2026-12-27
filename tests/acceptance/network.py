"""Two public-subnet VPCs. Only the test prefixes traverse the transit gateway."""

from ipaddress import ip_network

from botocore.config import Config
from botocore.exceptions import ClientError, HTTPClientError

from lab import ROLE, discover, filters, pages, remove, tags, wait

NODES = "10.10.0.0/16"
CLIENT = "10.20.0.0/16"
GRE = "10.30.0.0/24"
SERVICES = "10.250.0.0/24"
TERMINAL_ATTACHMENTS = {"failed", "rejected", "deleted"}


def vpc(lab, role, cidr, zones):
    ec2 = lab.ec2
    vid = ec2.create_vpc(CidrBlock=cidr, TagSpecifications=lab.spec("vpc", role))["Vpc"]["VpcId"]
    ec2.get_waiter("vpc_available").wait(VpcIds=[vid])
    ec2.modify_vpc_attribute(VpcId=vid, EnableDnsHostnames={"Value": True})
    igw = ec2.create_internet_gateway(TagSpecifications=lab.spec("internet-gateway", role))[
        "InternetGateway"
    ]["InternetGatewayId"]
    ec2.attach_internet_gateway(InternetGatewayId=igw, VpcId=vid)
    table = ec2.describe_route_tables(
        Filters=filters(**{"vpc-id": vid, "association.main": "true"})
    )["RouteTables"][0]["RouteTableId"]
    ec2.create_route(RouteTableId=table, DestinationCidrBlock="0.0.0.0/0", GatewayId=igw)
    subnets = []
    for az, block in zip(zones, ip_network(cidr).subnets(new_prefix=24), strict=False):
        subnet = ec2.create_subnet(
            VpcId=vid,
            AvailabilityZone=az,
            CidrBlock=str(block),
            TagSpecifications=lab.spec("subnet", role),
        )["Subnet"]["SubnetId"]
        ec2.modify_subnet_attribute(SubnetId=subnet, MapPublicIpOnLaunch={"Value": True})
        subnets.append(subnet)
    return {"vpc": vid, "subnets": subnets, "table": table}


def associate(lab, attachment, table):
    lab.ec2.associate_transit_gateway_route_table(
        TransitGatewayRouteTableId=table, TransitGatewayAttachmentId=attachment
    )

    def ready():
        item = lab.ec2.describe_transit_gateway_attachments(
            TransitGatewayAttachmentIds=[attachment]
        )["TransitGatewayAttachments"][0]
        state = item.get("Association", {})
        return state.get("State") == "associated" and state["TransitGatewayRouteTableId"] == table

    wait(f"association to {table}", ready)


def attachment_ready(ec2, attachment):
    state = ec2.describe_transit_gateway_vpc_attachments(TransitGatewayAttachmentIds=[attachment])[
        "TransitGatewayVpcAttachments"
    ][0]["State"]
    if state in TERMINAL_ATTACHMENTS:
        raise RuntimeError(f"VPC attachment {attachment} is {state}")
    return state == "available"


def create(lab):
    ec2 = lab.ec2
    zones = sorted(
        az["ZoneName"]
        for az in ec2.describe_availability_zones(
            Filters=filters(**{"zone-type": "availability-zone", "state": "available"})
        )["AvailabilityZones"]
    )
    if len(zones) < 2:
        raise ValueError("Two availability zones required")
    # CreateTransitGateway has no client token. A retry could create a second gateway.
    once = lab.aws.client("ec2", config=Config(retries={"total_max_attempts": 1}))
    try:
        lab.tgw = once.create_transit_gateway(
            Options={
                "AmazonSideAsn": 64512,
                "TransitGatewayCidrBlocks": [GRE],
                "DefaultRouteTableAssociation": "disable",
                "DefaultRouteTablePropagation": "disable",
            },
            TagSpecifications=lab.spec("transit-gateway", "gateway"),
        )["TransitGateway"]["TransitGatewayId"]
    except (HTTPClientError, ClientError, TimeoutError, KeyboardInterrupt, SystemExit) as error:
        if (
            isinstance(error, ClientError)
            and error.response["ResponseMetadata"]["HTTPStatusCode"] < 500
        ):
            raise

        # A lost response can leave the first billable resource without a local ID.
        def created():
            gateway = discover(lab.aws)
            return gateway if gateway and gateway.tags == lab.tags else None

        gateway = wait("interrupted run, check make acceptance-list", created, timeout=30)
        delete_gateway(gateway)
        raise
    lab.record("gateway", id=lab.tgw, platform=lab.platform)
    net = {
        "nodes": vpc(lab, "nodes", NODES, zones[:2]),
        "client": vpc(lab, "client", CLIENT, zones[:1]),
    }
    wait(
        "TGW available",
        lambda: (
            ec2.describe_transit_gateways(TransitGatewayIds=[lab.tgw])["TransitGateways"][0][
                "State"
            ]
            == "available"
        ),
    )
    for role in ("nodes", "client"):
        v = net[role]
        v["attachment"] = ec2.create_transit_gateway_vpc_attachment(
            TransitGatewayId=lab.tgw,
            VpcId=v["vpc"],
            SubnetIds=v["subnets"],
            TagSpecifications=lab.spec("transit-gateway-attachment", role),
        )["TransitGatewayVpcAttachment"]["TransitGatewayAttachmentId"]
    for role in ("allowed", "excluded", "return"):
        net[role] = ec2.create_transit_gateway_route_table(
            TransitGatewayId=lab.tgw,
            TagSpecifications=lab.spec("transit-gateway-route-table", role),
        )["TransitGatewayRouteTable"]["TransitGatewayRouteTableId"]
    for role, destination, table in (("nodes", GRE, "excluded"), ("client", SERVICES, "allowed")):
        v = net[role]
        wait("VPC attachment", lambda v=v: attachment_ready(ec2, v["attachment"]))
        ec2.create_route(
            RouteTableId=v["table"], DestinationCidrBlock=destination, TransitGatewayId=lab.tgw
        )
        associate(lab, v["attachment"], net[table])
    ec2.enable_transit_gateway_route_table_propagation(
        TransitGatewayRouteTableId=net["return"],
        TransitGatewayAttachmentId=net["client"]["attachment"],
    )
    return net


def inventory(lab):
    ec2 = lab.ec2
    vpcs = lab.owned(ec2.describe_vpcs, "Vpcs")
    nodes = {v["VpcId"] for v in vpcs if tags(v).get(ROLE) == "nodes"}
    return {
        "attachments": [
            r
            for r in lab.owned(
                ec2.describe_transit_gateway_vpc_attachments, "TransitGatewayVpcAttachments"
            )
            if r["State"] not in TERMINAL_ATTACHMENTS and r["TransitGatewayId"] == lab.tgw
        ],
        "tables": [
            r
            for r in lab.owned(
                ec2.describe_transit_gateway_route_tables, "TransitGatewayRouteTables"
            )
            if r["State"] != "deleted" and r["TransitGatewayId"] == lab.tgw
        ],
        "subnets": lab.owned(ec2.describe_subnets, "Subnets"),
        "internet": lab.owned(ec2.describe_internet_gateways, "InternetGateways"),
        "vpcs": vpcs,
        "interfaces": [
            eni
            for eni in lab.owned(ec2.describe_network_interfaces, "NetworkInterfaces")
            if eni["VpcId"] in nodes and tags(eni).get(ROLE) == "cilium"
        ]
        if nodes
        else [],
    }


def destroy(lab, client_only=False):
    ec2 = lab.ec2

    def drain():
        resources = inventory(lab)
        if client_only:
            resources = {
                k: [item for item in items if tags(item).get(ROLE) == "client"]
                for k, items in resources.items()
            }
        if not any(resources.values()):
            return True
        for item in resources["attachments"]:
            if item["State"] == "available":
                remove(
                    ec2.delete_transit_gateway_vpc_attachment,
                    TransitGatewayAttachmentId=item["TransitGatewayAttachmentId"],
                )
        if resources["attachments"]:
            return False
        for item in resources["tables"]:
            if item["State"] == "available":
                remove(
                    ec2.delete_transit_gateway_route_table,
                    TransitGatewayRouteTableId=item["TransitGatewayRouteTableId"],
                )
        vpcs = {v["VpcId"] for v in resources["vpcs"]}
        for eni in resources["interfaces"]:
            if (
                eni["Status"] == "available"
                and not eni.get("Attachment")
                and not eni.get("RequesterManaged")
            ):
                remove(ec2.delete_network_interface, NetworkInterfaceId=eni["NetworkInterfaceId"])
        for subnet in resources["subnets"]:
            if subnet["VpcId"] in vpcs:
                remove(ec2.delete_subnet, SubnetId=subnet["SubnetId"])
        for igw in resources["internet"]:
            for a in igw["Attachments"]:
                if a["VpcId"] in vpcs:
                    remove(
                        ec2.detach_internet_gateway,
                        InternetGatewayId=igw["InternetGatewayId"],
                        VpcId=a["VpcId"],
                    )
            remove(ec2.delete_internet_gateway, InternetGatewayId=igw["InternetGatewayId"])
        for vid in vpcs:
            remove(ec2.delete_vpc, VpcId=vid)
        return False

    wait("network resources still present", drain, timeout=600, interval=10)


def delete_gateway(lab):
    ec2 = lab.ec2

    def deleted():
        remaining = list(
            pages(
                ec2.describe_transit_gateways,
                "TransitGateways",
                Filters=filters(**{"transit-gateway-id": lab.tgw}),
            )
        )
        if not remaining or remaining[0]["State"] == "deleted":
            return True
        if (
            not lab.tags.items() <= tags(remaining[0]).items()
            or tags(remaining[0]).get(ROLE) != "gateway"
        ):
            raise ValueError("Gateway ownership changed")
        if remaining[0]["State"] == "available":
            remove(ec2.delete_transit_gateway, TransitGatewayId=lab.tgw)
        return False

    wait("transit gateway deletion", deleted, timeout=600, interval=10)
