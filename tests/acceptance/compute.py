"""Private node management with Systems Manager."""

import re
import subprocess
import sys
from contextlib import suppress
from ipaddress import IPv4Address

from botocore.exceptions import ClientError

from lab import ROLE, ROOT, RUN, filters, pages, remove, required, tags, wait
from network import SIDES

K8S = "1.36"
METADATA = {"HttpTokens": "required", "HttpPutResponseHopLimit": 2}
KUBEADM_USER_DATA = """#cloud-config
updates:
  network:
    when: [boot-new-instance]
"""


def local(*args, timeout=600, capture=True, **kwargs):
    return subprocess.run(
        args,
        cwd=ROOT,
        text=True,
        check=True,
        stdout=subprocess.PIPE if capture else None,
        timeout=timeout,
        **kwargs,
    ).stdout


def runner():
    ip = IPv4Address(required("ACCEPTANCE_RUNNER_IP"))
    if not ip.is_global or ip.is_multicast:
        raise ValueError("Expected a single public runner IPv4 address")
    return f"{ip}/32"


def command(lab, ids, script, timeout=300):
    """Dispatch together, then wait for every invocation."""
    cmd = submit(lab.ssm, ids, script, timeout)
    responses = collect(lab.ssm, ids, cmd, timeout + 60)
    return [output(cmd, i, responses[i]) for i in ids]


def submit(ssm, ids, script, timeout):
    return ssm.send_command(
        DocumentName="AWS-RunShellScript",
        InstanceIds=ids,
        Parameters={"commands": ["set -eu\n" + script], "executionTimeout": [str(timeout)]},
        TimeoutSeconds=timeout,
        MaxErrors="100%",
    )["Command"]["CommandId"]


def collect(ssm, ids, cmd, timeout, *, diagnostics=None):
    """Return terminal responses so callers can distinguish failure from a lost reply."""
    results = {}

    def finished():
        for instance in ids:
            if instance in results:
                continue
            try:
                response = ssm.get_command_invocation(CommandId=cmd, InstanceId=instance)
            except ssm.exceptions.InvocationDoesNotExist:
                continue
            if response["Status"] in ("Pending", "InProgress", "Delayed", "Cancelling"):
                continue
            results[instance] = response
            if response["Status"] != "Success":
                # Show failures before teardown. kubeadm can return join tokens on stdout.
                error = response.get("StandardErrorContent", "").strip()
                error = re.sub(r"\b[a-z0-9]{6}\.[a-z0-9]{16}\b", "[redacted]", error)
                code = response.get("ResponseCode", -1)
                message = f"SSM {cmd} on {instance} (exit {code})\n{error}"
                with suppress(OSError):
                    print(message, file=sys.stderr, flush=True)
            elif diagnostics:
                # Save each reachable node even if another node never replies.
                diagnostics.record(
                    "node network",
                    instance=instance,
                    output=response["StandardOutputContent"].strip(),
                )
        return len(results) == len(ids)

    wait(f"SSM {cmd}", finished, timeout=timeout, interval=2)
    return results


def output(cmd, instance, response):
    if response["Status"] != "Success":
        raise RuntimeError(f"SSM command {cmd} on {instance} returned {response['Status']}")
    return response["StandardOutputContent"].strip()


def launch(lab, role_name, subnet, image):
    client = role_name.startswith("client-")
    disk = {
        "VolumeSize": 12 if client else 24,
        "VolumeType": "gp3",
        "DeleteOnTermination": True,
        "Encrypted": True,
    }
    request = {
        "ImageId": image,
        "InstanceType": "t3.micro" if client else "t3.medium",
        "MinCount": 1,
        "MaxCount": 1,
        "SubnetId": subnet,
        "BlockDeviceMappings": [{"DeviceName": "/dev/sda1", "Ebs": disk}],
        "IamInstanceProfile": {"Name": lab.name + ("-client" if client else "-nodes")},
        "MetadataOptions": METADATA,
        "ClientToken": f"{lab.id}-{role_name}",
        "TagSpecifications": lab.spec("instance", role_name) + lab.spec("volume", role_name),
    }
    if not client:
        request["UserData"] = KUBEADM_USER_DATA

    def start():
        try:
            return lab.ec2.run_instances(**request)["Instances"][0]["InstanceId"]
        except ClientError as error:
            # EC2 may not see a newly created IAM profile yet.
            detail = error.response["Error"]
            if (
                detail["Code"] != "InvalidParameterValue"
                or "instance profile" not in detail["Message"].lower()
            ):
                raise

    return wait("EC2 instance profile propagation", start, timeout=90)


def instances(lab):
    reservations = pages(
        lab.ec2.describe_instances,
        "Reservations",
        Filters=filters(**{"tag:" + RUN: lab.id}),
    )
    return [
        i
        for r in reservations
        for i in r["Instances"]
        if lab.tags.items() <= tags(i).items() and i["State"]["Name"] != "terminated"
    ]


def instance_by_id(lab, ident):
    """Confirm a saved identity independently of tag discovery."""
    try:
        rows = lab.ec2.describe_instances(InstanceIds=[ident])["Reservations"]
    except ClientError as error:
        if error.response["Error"]["Code"] == "InvalidInstanceID.NotFound":
            return None
        raise
    (instance,) = (i for row in rows for i in row["Instances"])
    if instance["InstanceId"] != ident:
        raise ValueError("Unexpected EC2 instance")
    return instance


def role(instance):
    # EKS tags the group as worker. kubeadm gives each worker a unique suffix.
    name = tags(instance).get(ROLE, "")
    return "worker" if name.startswith("worker-") else name


def ready(lab):
    roles = ["client-" + name for name in SIDES] + ["worker", "worker"]
    if lab.platform == "kubeadm":
        roles.append("control")
    expected = sorted(roles)

    def online():
        nodes = instances(lab)
        if sorted(map(role, nodes)) != expected:
            return False
        if any(i["State"]["Name"] != "running" for i in nodes):
            return False
        zones = {i["Placement"]["AvailabilityZone"] for i in nodes if role(i) == "worker"}
        if len(zones) != 2:
            raise RuntimeError("The two workers must be in different availability zones")
        ids = sorted(i["InstanceId"] for i in nodes)
        managed = lab.ssm.describe_instance_information(
            Filters=[{"Key": "InstanceIds", "Values": ids}]
        )["InstanceInformationList"]
        if sorted(i["InstanceId"] for i in managed if i["PingStatus"] == "Online") == ids:
            return nodes

    lab.step("waiting for EC2 instances to come online in SSM", expected=len(roles))
    return wait("instances online in SSM", online, timeout=720, interval=10)


def ingress(lab, group, api=False):
    rules = [
        {"IpProtocol": "47", "IpRanges": [{"CidrIp": side["outer"]} for side in SIDES.values()]}
    ]
    if api:
        rules.append(
            {
                "IpProtocol": "tcp",
                "FromPort": 6443,
                "ToPort": 6443,
                "IpRanges": [{"CidrIp": runner()}],
            }
        )
    lab.ec2.authorize_security_group_ingress(GroupId=group, IpPermissions=rules)


def volumes(lab):
    def gone():
        volumes = lab.owned(lab.ec2.describe_volumes, "Volumes")
        for volume in volumes:
            if volume["State"] == "available":
                remove(lab.ec2.delete_volume, VolumeId=volume["VolumeId"])
        return not volumes

    lab.step("checking EBS volume deletion")
    wait("EBS volume deletion", gone)
