"""One node VPC and two independent Transit Gateway and client networks."""

from ipaddress import ip_network

from botocore.config import Config
from botocore.exceptions import BotoCoreError, ClientError, HTTPClientError

from lab import ROLE, filters, gateways, rejected, remove, required, tags, wait

NODES = "10.10.0.0/16"
SIDES = {
    "a": {"clientCIDR": "10.20.0.0/16", "outer": "10.30.0.0/24"},
    "b": {"clientCIDR": "10.40.0.0/16", "outer": "10.50.0.0/24"},
}
TERMINAL_ATTACHMENTS = {"failed", "rejected", "deleted"}
TABLES = ("allowed", "excluded", "return")


def vpc(lab, state, once, role, cidr, zones):
    ec2 = lab.ec2
    vid = create_once(lab, state, "Vpc", role, once.create_vpc, CidrBlock=cidr)
    lab.step("preparing VPC", role=role, vpc=vid)
    ec2.get_waiter("vpc_available").wait(VpcIds=[vid])
    ec2.modify_vpc_attribute(VpcId=vid, EnableDnsHostnames={"Value": True})
    igw = create_once(lab, state, "InternetGateway", role, once.create_internet_gateway)
    ec2.attach_internet_gateway(InternetGatewayId=igw, VpcId=vid)
    table = ec2.describe_route_tables(
        Filters=filters(**{"vpc-id": vid, "association.main": "true"})
    )["RouteTables"][0]["RouteTableId"]
    ec2.create_route(RouteTableId=table, DestinationCidrBlock="0.0.0.0/0", GatewayId=igw)
    subnets = []
    for az, block in zip(zones, ip_network(cidr).subnets(new_prefix=24), strict=False):
        subnet = once.create_subnet(
            VpcId=vid,
            AvailabilityZone=az,
            CidrBlock=str(block),
            TagSpecifications=lab.spec("subnet", role),
        )["Subnet"]["SubnetId"]
        ec2.modify_subnet_attribute(SubnetId=subnet, MapPublicIpOnLaunch={"Value": True})
        subnets.append(subnet)
    return {"vpc": vid, "internet": igw, "subnets": subnets, "table": table}


def associate(lab, attachment, table):
    lab.step("associating VPC attachment", attachment=attachment, table=table)
    wait("VPC attachment", lambda: attachment_ready(lab.ec2, attachment))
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


def remember(lab, state, value):
    kind, role = state["pending"]
    net = state["network"]
    if kind == "TransitGateway":
        name = role.removeprefix("gateway-")
        lab.gateways[name] = value
        net["sides"][name] = SIDES[name] | {"gateway": value}
    else:
        if role == "nodes":
            target = net.setdefault("nodes", {})
        else:
            target = net["sides"][role.removeprefix("client-")].setdefault("client", {})
        target["vpc" if kind == "Vpc" else "internet"] = value
    del state["pending"]
    lab.save(state)
    lab.record("created", kind=kind, role=role, id=value)


def recover_create(lab, state):
    kind, role = state["pending"]

    def created():
        if kind == "TransitGateway":
            rows = gateways(lab.aws)
        elif kind == "Vpc":
            rows = lab.owned(lab.ec2.describe_vpcs, "Vpcs")
        else:
            rows = lab.owned(lab.ec2.describe_internet_gateways, "InternetGateways")
        matches = [
            row[kind + "Id"]
            for row in rows
            if lab.tags.items() <= tags(row).items() and tags(row).get(ROLE) == role
        ]
        if len(matches) > 1:
            raise ValueError(f"Ambiguous {kind} for {role}")
        return matches and matches[0]

    lab.step("recovering AWS resource after lost reply", kind=kind, role=role)
    remember(lab, state, wait(f"Unconfirmed {kind} for {role}", created, timeout=90))


def create_once(lab, state, kind, role, create, **args):
    """These independent resources have no client token or parent to block deletion."""
    state["pending"] = [kind, role]
    lab.save(state)
    resource = {
        "TransitGateway": "transit-gateway",
        "Vpc": "vpc",
        "InternetGateway": "internet-gateway",
    }
    try:
        value = create(TagSpecifications=lab.spec(resource[kind], role), **args)[kind][kind + "Id"]
    except (BotoCoreError, ClientError, TimeoutError, KeyboardInterrupt, SystemExit) as error:
        if rejected(error):
            del state["pending"]
            lab.save(state)
        else:
            recover_create(lab, state)
        raise
    remember(lab, state, value)
    return value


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
    once = lab.aws.client("ec2", config=Config(retries={"total_max_attempts": 1}))
    net = {"sides": {}}
    state = {"network": net}
    for name, plan in SIDES.items():
        create_once(
            lab,
            state,
            "TransitGateway",
            "gateway-" + name,
            once.create_transit_gateway,
            Options={
                "AmazonSideAsn": 64512,
                "TransitGatewayCidrBlocks": [plan["outer"]],
                "DefaultRouteTableAssociation": "disable",
                "DefaultRouteTablePropagation": "disable",
            },
        )
    net["nodes"] = vpc(lab, state, once, "nodes", NODES, zones[:2])
    for name, side in net["sides"].items():
        side["client"] = vpc(lab, state, once, "client-" + name, side["clientCIDR"], zones[:1])
        lab.save(state)
        lab.step("waiting for Transit Gateway", side=name, gateway=side["gateway"])
        wait(
            "TGW available",
            lambda gateway=side["gateway"]: (
                (gateway_by_id(lab, gateway) or {}).get("State") == "available"
            ),
        )
        for role, v in (("transport", net["nodes"]), ("attachment", side["client"])):
            side[role] = once.create_transit_gateway_vpc_attachment(
                TransitGatewayId=side["gateway"],
                VpcId=v["vpc"],
                SubnetIds=v["subnets"],
                TagSpecifications=lab.spec("transit-gateway-attachment", role + "-" + name),
            )["TransitGatewayVpcAttachment"]["TransitGatewayAttachmentId"]
            lab.save(state)
        for role in TABLES:
            side[role] = once.create_transit_gateway_route_table(
                TransitGatewayId=side["gateway"],
                TagSpecifications=lab.spec("transit-gateway-route-table", role + "-" + name),
            )["TransitGatewayRouteTable"]["TransitGatewayRouteTableId"]
            lab.save(state)
    for side in net["sides"].values():
        for role, table in (("transport", "excluded"), ("attachment", "allowed")):
            associate(lab, side[role], side[table])
        ec2.create_route(
            RouteTableId=net["nodes"]["table"],
            DestinationCidrBlock=side["outer"],
            TransitGatewayId=side["gateway"],
        )
        ec2.enable_transit_gateway_route_table_propagation(
            TransitGatewayRouteTableId=side["return"], TransitGatewayAttachmentId=side["attachment"]
        )
    return net


def service_routes(lab, side, addresses):
    """Use a host route on both clients, including the negative ingress test."""
    ec2 = lab.ec2
    table = side["client"]["table"]

    def ready(create=False):
        (row,) = ec2.describe_route_tables(RouteTableIds=[table])["RouteTables"]
        if row["VpcId"] != side["client"]["vpc"]:
            raise ValueError("Unexpected client route table")
        current = {r.get("DestinationCidrBlock"): r for r in row["Routes"]}
        active = True
        for ip in addresses:
            cidr = ip + "/32"
            route = current.get(cidr)
            if route and route.get("TransitGatewayId") != side["gateway"]:
                raise ValueError(f"Unexpected client route for {cidr}")
            if not route and create:
                ec2.create_route(
                    RouteTableId=table, DestinationCidrBlock=cidr, TransitGatewayId=side["gateway"]
                )
            if not route or route["State"] != "active":
                active = False
        return active

    if not ready(create=True):
        wait(f"Client routes on {table}", ready)


def routing_inventory(lab):
    ec2 = lab.ec2
    return {
        "attachments": [
            r
            for r in lab.owned(
                ec2.describe_transit_gateway_vpc_attachments, "TransitGatewayVpcAttachments"
            )
            if r["State"] not in TERMINAL_ATTACHMENTS
            and r["TransitGatewayId"] in lab.gateways.values()
        ],
        "tables": [
            r
            for r in lab.owned(
                ec2.describe_transit_gateway_route_tables, "TransitGatewayRouteTables"
            )
            if r["State"] != "deleted" and r["TransitGatewayId"] in lab.gateways.values()
        ],
    }


def inventory(lab):
    ec2 = lab.ec2
    vpcs = lab.owned(ec2.describe_vpcs, "Vpcs")
    nodes = {v["VpcId"] for v in vpcs if tags(v).get(ROLE) == "nodes"}
    return {
        **routing_inventory(lab),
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


def vpc_records(net, discovered=()):
    """Use tagged VPCs for partial setup without replacing a recorded ID."""
    records = {"nodes": net.get("nodes", {})}
    for name in SIDES:
        records["client-" + name] = net.get("sides", {}).get(name, {}).get("client", {})
    for vpc in discovered:
        role = tags(vpc).get(ROLE)
        if role not in records or records[role].get("vpc", vpc["VpcId"]) != vpc["VpcId"]:
            raise ValueError(f"Unexpected VPC for {role}")
        records[role] = records[role] | {"vpc": vpc["VpcId"]}
    ids = [r["vpc"] for r in records.values() if "vpc" in r]
    if len(set(ids)) != len(ids):
        raise ValueError("Unexpected VPC shared by different roles")
    return records


def destroy(lab, client_only=False):
    ec2 = lab.ec2
    net = lab.read().get("network", {})

    def expected(record, key, value):
        # A partial setup can lack a saved ID. Client-only cleanup always
        # requires the exact recorded target.
        return record[key] == value if key in record else not client_only

    def matches(group, item, vpcs):
        label = tags(item).get(ROLE, "")
        role, _, name = label.rpartition("-")
        side = net.get("sides", {}).get(name, {})
        if group in ("attachments", "tables"):
            if name not in lab.gateways or item["TransitGatewayId"] != lab.gateways[name]:
                return False
            if group == "tables":
                return role in TABLES and expected(side, role, item["TransitGatewayRouteTableId"])
            if role not in ("transport", "attachment") or not expected(
                side, role, item["TransitGatewayAttachmentId"]
            ):
                return False
            label = "nodes" if role == "transport" else "client-" + name
        elif group == "interfaces":
            label = "nodes"
        parent = vpcs.get(label, {})
        vpc = parent.get("vpc")
        if not vpc:
            return False
        if group == "internet":
            return expected(parent, "internet", item["InternetGatewayId"]) and all(
                a["VpcId"] == vpc for a in item["Attachments"]
            )
        if (
            group == "subnets"
            and (client_only or "subnets" in parent)
            and item["SubnetId"] not in parent.get("subnets", ())
        ):
            return False
        return item["VpcId"] == vpc

    def drain():
        resources = inventory(lab)
        vpcs = vpc_records(net, [] if client_only else resources.get("vpcs", []))
        for group, items in resources.items():
            if client_only:
                resources[group] = [
                    item
                    for item in items
                    if tags(item).get(ROLE, "").startswith(("client-", "attachment-"))
                    and matches(group, item, vpcs)
                ]
            elif not all(matches(group, item, vpcs) for item in items):
                raise ValueError(f"Unexpected {group} identity or parent")
        if not any(resources.values()):
            return True
        lab.step(
            "deleting network resources", remaining={k: len(v) for k, v in resources.items() if v}
        )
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


def by_id(call, key, field, value):
    """Confirm absence by the recorded ID even after an empty filtered scan."""
    try:
        rows = call(**{field + "s": [value]})[key]
    except ClientError as error:
        if error.response["Error"]["Code"].endswith(".NotFound"):
            return None
        raise
    if len(rows) != 1 or rows[0][field] != value:
        raise ValueError(f"Unverified {field} {value}")
    return rows[0]


def gateway_by_id(lab, gateway):
    item = by_id(lab.ec2.describe_transit_gateways, "TransitGateways", "TransitGatewayId", gateway)
    if item and item["State"] not in ("deleted", "failed"):
        return item
    return None


def owned_gateway(lab, name):
    item = gateway_by_id(lab, lab.gateways[name])
    expected = lab.role_tags("gateway-" + name)
    if item and (
        item["OwnerId"] != required("ACCEPTANCE_ACCOUNT")
        or not expected.items() <= tags(item).items()
    ):
        raise ValueError("Gateway ownership changed")
    return item


def delete_gateway(lab, name):
    def deleted():
        item = owned_gateway(lab, name)
        if not item:
            return True
        lab.step(
            "deleting Transit Gateway", side=name, gateway=lab.gateways[name], state=item["State"]
        )
        if item["State"] == "available":
            try:
                remove(lab.ec2.delete_transit_gateway, TransitGatewayId=lab.gateways[name])
            except (HTTPClientError, ClientError, TimeoutError) as error:
                # On a lost reply the next poll verifies the ID before retrying.
                if isinstance(error, ClientError) and rejected(error):
                    raise
        return False

    wait("transit gateway deletion", deleted, timeout=600, interval=10)
