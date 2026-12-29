"""Per-run identities. Deterministic names allow teardown without local state."""

import json
import os
from contextlib import suppress

from botocore.config import Config
from botocore.exceptions import BotoCoreError, ClientError

from lab import PREFIX, attempt, rejected, required, tags, wait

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
    once = lab.aws.client("iam", config=Config(retries={"total_max_attempts": 1}))
    state = lab.read()

    def create_once(kind, name, call, **args):
        state["pendingIAM"] = [kind, name]
        lab.save(state)
        try:
            call(**args)
        except (BotoCoreError, ClientError) as error:
            if rejected(error):
                del state["pendingIAM"]
                lab.save(state)
            raise
        del state["pendingIAM"]
        lab.save(state)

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
        ownership = lab.tag_list(role)
        create_once(
            "Role",
            name,
            once.create_role,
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
            create_once(
                "InstanceProfile",
                name,
                once.create_instance_profile,
                InstanceProfileName=name,
                Tags=ownership,
            )
            iam.add_role_to_instance_profile(InstanceProfileName=name, RoleName=name)
    return caller["UserId"]


def put_controller_policy(lab, uid, net):
    """Scope Connect operations to both node transports, the cluster and the selected tables."""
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
                "DescribeSubnets",
                "GetTransitGatewayAttachmentPropagations",
            ],
            **{"aws:RequestedRegion": lab.aws.region_name},
        ),
        # EC2 also authorizes the existing transport, which has no creation request tags.
        allow(
            ["CreateTransitGatewayConnect"],
            [
                prefix + "transit-gateway-attachment/" + s["transport"]
                for s in net["sides"].values()
            ],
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
            [
                prefix + "transit-gateway-route-table/" + s[k]
                for s in net["sides"].values()
                for k in ("return", "allowed")
            ],
        ),
    )
    lab.aws.client("iam").put_role_policy(
        RoleName=lab.name + "-controller", PolicyName="connect", PolicyDocument=policy
    )


def assume_controller(lab):
    return lab.aws.client("sts").assume_role(
        RoleArn=arn(lab, "controller"), RoleSessionName=lab.name, DurationSeconds=3600
    )["Credentials"]


def destroy(lab, errors, client_only=False):
    iam = lab.aws.client("iam")

    state = lab.read()

    def get(call, key, role, **args):
        pending = state.get("pendingIAM") == [key, f"{lab.name}-{role}"]
        try:
            item = call(**args)[key]
        except iam.exceptions.NoSuchEntityException:
            if pending:
                raise RuntimeError(f"Unconfirmed IAM {key} for {role}") from None
            return None
        if not lab.role_tags(role).items() <= tags(item).items():
            raise ValueError(f"Unverified {key} ownership for {role}")
        if pending:
            del state["pendingIAM"]
            lab.save(state)
        return item

    def delete(role, policies):
        name = f"{lab.name}-{role}"
        obj = get(iam.get_role, "Role", role, RoleName=name)
        group = None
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
                with suppress(iam.exceptions.NoSuchEntityException):
                    iam.detach_role_policy(RoleName=name, PolicyArn=POLICY + policy)
            if role in ("nodes", "controller"):
                with suppress(iam.exceptions.NoSuchEntityException):
                    iam.delete_role_policy(
                        RoleName=name, PolicyName="eni" if role == "nodes" else "connect"
                    )
            iam.delete_role(RoleName=name)
        return not obj and not group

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
