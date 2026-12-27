"""Per-run identities. Deterministic names allow teardown without local state."""

import json
import os

from botocore.exceptions import ClientError

from lab import PREFIX, attempt, required, tags, wait

SSM = "AmazonSSMManagedInstanceCore"
CNI = "AmazonEKS_CNI_Policy"
POLICY = "arn:aws:iam::aws:policy/"


def roles(platform):
    specs = {"client": [SSM], "nodes": [SSM, CNI], "controller": []}
    if platform == "eks":
        specs["nodes"] += ["AmazonEKSWorkerNodePolicy", "AmazonEC2ContainerRegistryPullOnly"]
        specs["cluster"] = ["AmazonEKSClusterPolicy"]
    return specs


def arn(lab, role):
    return f"arn:aws:iam::{required('ACCEPTANCE_ACCOUNT')}:role/{lab.name}-{role}"


def profile(platform, role):
    return role == "client" or (platform == "kubeadm" and role == "nodes")


def document(*statements):
    return json.dumps({"Version": "2012-10-17", "Statement": list(statements)})


def allow(actions, resources="*", **conditions):
    statement = {"Effect": "Allow", "Action": ["ec2:" + a for a in actions], "Resource": resources}
    if conditions:
        statement["Condition"] = {"StringEquals": conditions}
    return statement


def create(lab):
    iam = lab.aws.client("iam")
    caller = lab.aws.client("sts").get_caller_identity()
    boundary = os.getenv("ACCEPTANCE_BOUNDARY")
    for role, policies in roles(lab.platform).items():
        name = f"{lab.name}-{role}"
        service = "eks" if role == "cluster" else "ec2"
        trust = {
            "Effect": "Allow",
            "Action": "sts:AssumeRole",
            "Principal": {"Service": f"{service}.amazonaws.com"},
        }
        if role == "controller":
            trust["Principal"] = {"AWS": caller["Account"]}
            trust["Condition"] = {"StringEquals": {"aws:userid": caller["UserId"]}}
        ownership = lab.spec("role", role)[0]["Tags"]
        iam.create_role(
            RoleName=name,
            AssumeRolePolicyDocument=document(trust),
            Tags=ownership,
            **({"PermissionsBoundary": boundary} if boundary else {}),
        )
        for policy in policies:
            iam.attach_role_policy(RoleName=name, PolicyArn=POLICY + policy)
        if role == "nodes":
            # Cilium also discovers VPCs and route tables for ENI IPAM.
            iam.put_role_policy(
                RoleName=name,
                PolicyName="eni",
                PolicyDocument=document(
                    allow(["DescribeVpcs", "DescribeRouteTables", "DescribeAvailabilityZones"])
                ),
            )
        if profile(lab.platform, role):
            iam.create_instance_profile(InstanceProfileName=name, Tags=ownership)
            iam.add_role_to_instance_profile(InstanceProfileName=name, RoleName=name)


def put_controller_policy(lab, uid, net):
    """Scope Connect operations to the worker transport, cluster and chosen tables."""
    prefix = f"arn:aws:ec2:{lab.aws.region_name}:{required('ACCEPTANCE_ACCOUNT')}:"
    connection = [
        prefix + "transit-gateway-" + kind + "/*" for kind in ("attachment", "connect-peer")
    ]
    owned = {"aws:ResourceTag/" + PREFIX + "cluster-uid": uid}
    routes = [
        "AssociateTransitGatewayRouteTable",
        "DisassociateTransitGatewayRouteTable",
        "EnableTransitGatewayRouteTablePropagation",
        "DisableTransitGatewayRouteTablePropagation",
    ]
    policy = document(
        allow(
            [
                "DescribeTransitGateways",
                "DescribeTransitGatewayVpcAttachments",
                "DescribeTransitGatewayRouteTables",
                "DescribeTransitGatewayAttachments",
                "DescribeTransitGatewayConnects",
                "DescribeTransitGatewayConnectPeers",
                "DescribeNetworkInterfaces",
                "GetTransitGatewayAttachmentPropagations",
            ],
            **{"aws:RequestedRegion": lab.aws.region_name},
        ),
        # EC2 also authorizes the existing transport, which has no creation request tags.
        allow(
            ["CreateTransitGatewayConnect"],
            prefix + "transit-gateway-attachment/" + net["nodes"]["attachment"],
        ),
        allow(
            ["CreateTransitGatewayConnect", "CreateTransitGatewayConnectPeer"],
            connection,
            **{"aws:RequestTag/" + PREFIX + "cluster-uid": uid},
        ),
        allow(
            ["CreateTags"],
            connection,
            **{
                "ec2:CreateAction": [
                    "CreateTransitGatewayConnect",
                    "CreateTransitGatewayConnectPeer",
                ]
            },
        ),
        allow(
            [
                "CreateTransitGatewayConnectPeer",
                "DeleteTransitGatewayConnect",
                "DeleteTransitGatewayConnectPeer",
                *routes,
            ],
            connection,
            **owned,
        ),
        allow(
            routes,
            [prefix + "transit-gateway-route-table/" + net[k] for k in ("return", "allowed")],
        ),
    )
    lab.aws.client("iam").put_role_policy(
        RoleName=lab.name + "-controller", PolicyName="connect", PolicyDocument=policy
    )


def controller(lab, uid, net):
    put_controller_policy(lab, uid, net)
    return lab.aws.client("sts").assume_role(
        RoleArn=arn(lab, "controller"), RoleSessionName=lab.name, DurationSeconds=3600
    )["Credentials"]


def destroy(lab, errors, client_only=False):
    iam = lab.aws.client("iam")

    def get(call, key, role, **args):
        try:
            item = call(**args)[key]
        except iam.exceptions.NoSuchEntityException:
            return None
        expected = tags(lab.spec("role", role)[0])
        if not expected.items() <= tags(item).items():
            raise ValueError(f"Unverified {key} ownership for {role}")
        return item

    def delete(role, policies):
        name = f"{lab.name}-{role}"
        obj = get(iam.get_role, "Role", role, RoleName=name)
        if profile(lab.platform, role):
            args = {"InstanceProfileName": name}
            group = get(iam.get_instance_profile, "InstanceProfile", role, **args)
            if group:
                for member in group["Roles"]:
                    if not obj or member["RoleId"] != obj["RoleId"]:
                        raise ValueError("Unexpected instance profile member")
                    iam.remove_role_from_instance_profile(**args, RoleName=name)
                iam.delete_instance_profile(**args)
        if obj:
            for policy in policies:
                try:
                    iam.detach_role_policy(RoleName=name, PolicyArn=POLICY + policy)
                except iam.exceptions.NoSuchEntityException:
                    pass
            if role in ("nodes", "controller"):
                try:
                    iam.delete_role_policy(
                        RoleName=name, PolicyName="eni" if role == "nodes" else "connect"
                    )
                except iam.exceptions.NoSuchEntityException:
                    pass
            iam.delete_role(RoleName=name)
        return not obj

    def drain(role, policies):
        try:
            return delete(role, policies)
        except ClientError as error:
            if error.response["Error"]["Code"] in ("DeleteConflict", "NoSuchEntity"):
                return False
            raise

    for role, policies in roles(lab.platform).items():
        if client_only and role != "client":
            continue
        with attempt(errors, "IAM " + role):
            wait(
                "IAM deletion",
                lambda role=role, policies=policies: drain(role, policies),
                timeout=90,
                interval=2,
            )
