"""Private node management with Systems Manager."""

import json
import re
import subprocess
import sys
from ipaddress import IPv4Address
from uuid import uuid4

from botocore.exceptions import ClientError

from lab import PREFIX, ROLE, ROOT, attempt, filters, pages, remove, required, tags, wait
from network import GRE, NODES

K8S = "1.36"
CILIUM = "1.20.6"
CANDIDATE = PREFIX + "gateway-candidate"
METADATA = {"HttpTokens": "required", "HttpPutResponseHopLimit": 2}
PRIMARY_DEVICE = r"""ip -4 route show default | sed -n '1s/.* dev \([^ ]*\).*/\1/p'"""
KUBEADM_USER_DATA = """#cloud-config
updates:
  network:
    when: [boot-new-instance]
"""


def local(*args, stdin=None, timeout=600, capture=True):
    return subprocess.run(
        args,
        cwd=ROOT,
        input=stdin,
        text=True,
        check=True,
        stdout=subprocess.PIPE if capture else None,
        timeout=timeout,
    ).stdout


def kubectl(lab, *args, **kwargs):
    return local("kubectl", "--kubeconfig", lab.path / "kubeconfig", *args, **kwargs)


def get(lab, *args):
    return json.loads(kubectl(lab, "get", *args, "-o", "json"))


def runner():
    ip = IPv4Address(required("ACCEPTANCE_RUNNER_IP"))
    if not ip.is_global or ip.is_multicast:
        raise ValueError("Expected a single public runner IPv4 address")
    return f"{ip}/32"


def command(lab, ids, script, timeout=300):
    """Dispatch together, then wait for every invocation."""
    ssm = lab.aws.client("ssm")
    cmd = submit(ssm, ids, script, timeout)
    return collect(ssm, ids, cmd, timeout + 60)


def submit(ssm, ids, script, timeout):
    return ssm.send_command(
        DocumentName="AWS-RunShellScript",
        InstanceIds=ids,
        Parameters={"commands": ["set -eu\n" + script], "executionTimeout": [str(timeout)]},
        TimeoutSeconds=timeout,
        MaxErrors="100%",
    )["Command"]["CommandId"]


def collect(ssm, ids, cmd, timeout, *, diagnostics=None):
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
                print(
                    f"SSM {cmd} on {instance} (exit {response.get('ResponseCode', -1)})\n{error}",
                    file=sys.stderr,
                    flush=True,
                )
            elif diagnostics:
                # Save each reachable node even if another node never replies.
                diagnostics.record(
                    "node network",
                    instance=instance,
                    output=response["StandardOutputContent"].strip(),
                )
        return len(results) == len(ids)

    wait(f"SSM {cmd}", finished, timeout=timeout, interval=2)
    for instance, response in results.items():
        if response["Status"] != "Success":
            raise RuntimeError(f"SSM command {cmd} on {instance} returned {response['Status']}")
    return [results[i]["StandardOutputContent"].strip() for i in ids]


def launch(lab, role_name, subnet, image):
    client = role_name == "client"
    profile = lab.name + ("-client" if client else "-nodes")

    def start():
        try:
            return run_instance()
        except ClientError as error:
            # EC2 may not see a newly created IAM profile yet.
            detail = error.response["Error"]
            if (
                detail["Code"] != "InvalidParameterValue"
                or "instance profile" not in detail["Message"].lower()
            ):
                raise

    def run_instance():
        return lab.ec2.run_instances(
            ImageId=image,
            InstanceType="t3.micro" if client else "t3.medium",
            MinCount=1,
            MaxCount=1,
            SubnetId=subnet,
            BlockDeviceMappings=[
                {
                    "DeviceName": "/dev/sda1",
                    "Ebs": {
                        "VolumeSize": 12 if client else 24,
                        "VolumeType": "gp3",
                        "DeleteOnTermination": True,
                        "Encrypted": True,
                    },
                }
            ],
            IamInstanceProfile={"Name": profile},
            MetadataOptions=METADATA,
            ClientToken=f"{lab.id}-{role_name}",
            TagSpecifications=lab.spec("instance", role_name) + lab.spec("volume", role_name),
            **({} if client else {"UserData": KUBEADM_USER_DATA}),
        )["Instances"][0]["InstanceId"]

    return wait("EC2 instance profile propagation", start, timeout=90)


def instances(lab):
    reservations = pages(
        lab.ec2.describe_instances,
        "Reservations",
        Filters=filters(**{"tag:" + PREFIX + "run": lab.id}),
    )
    return [
        i
        for r in reservations
        for i in r["Instances"]
        if lab.tags.items() <= tags(i).items() and i["State"]["Name"] != "terminated"
    ]


def ready(lab, count):
    ssm = lab.aws.client("ssm")

    def online():
        nodes = instances(lab)
        if len(nodes) != count or any(i["State"]["Name"] != "running" for i in nodes):
            return False
        ids = sorted(i["InstanceId"] for i in nodes)
        managed = ssm.describe_instance_information(
            Filters=[{"Key": "InstanceIds", "Values": ids}]
        )["InstanceInformationList"]
        if sorted(i["InstanceId"] for i in managed if i["PingStatus"] == "Online") == ids:
            return nodes

    return wait("instances online in SSM", online, timeout=720, interval=10)


def ingress(lab, group, api=False):
    rules = [{"IpProtocol": "47", "IpRanges": [{"CidrIp": GRE}]}]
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


def bootstrap(lab, net):
    import eks
    import kubeadm

    ubuntu = lab.aws.client("ssm").get_parameter(
        Name="/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id"
    )["Parameter"]["Value"]
    client = launch(lab, "client", net["client"]["subnets"][0], ubuntu)
    module = eks if lab.platform == "eks" else kubeadm
    nodes, host, port = module.start(lab, net["nodes"], ubuntu)
    workers = {
        i["PrivateIpAddress"]: i["InstanceId"] for i in nodes if tags(i)[ROLE].startswith("worker")
    }
    if len(workers) != 2:
        raise RuntimeError("Expected two workers")
    watch = ("auth", "can-i", "watch", "deployments.apps", "-n", "kube-system")
    print("Checking access to watch deployments in kube-system", flush=True)
    kubectl(lab, *watch, "--request-timeout=10s", timeout=20, capture=False)
    devices = command(lab, list(workers.values()), PRIMARY_DEVICE)
    if not all(d and d.isalnum() for d in devices):
        raise RuntimeError("Cannot identify primary devices")
    values = cilium(lab, host, port, devices)
    local(
        "helm",
        "upgrade",
        "--install",
        "cilium",
        "oci://quay.io/cilium/charts/cilium",
        "--version",
        CILIUM,
        "--kubeconfig",
        lab.path / "kubeconfig",
        "-n",
        "kube-system",
        "-f",
        "-",
        "--wait",
        "--timeout",
        "9m",
        stdin=json.dumps(values),
        capture=False,
    )
    if lab.platform == "eks":
        eks.finish(lab)
    kubectl(lab, "-n", "kube-system", "rollout", "status", "deployment/coredns", "--timeout=3m")
    selected = register(lab, workers)
    for name in selected:
        label(lab, name)
    lab.record("cluster", workers=selected, cilium=values)
    return {"client": client, "workers": selected}


def diagnose(lab):
    """Keep collecting evidence if the Kubernetes API or a node goes offline."""
    errors = []
    if (lab.path / "kubeconfig").is_file():
        for args in (("get", "nodes,pods", "-o", "wide"), ("events", "--types=Warning")):
            with attempt(errors, "Kubernetes diagnostics"):
                output = kubectl(lab, "-n", "kube-system", *args, "--request-timeout=5s", timeout=8)
                lab.record("cluster diagnostics", output=output.strip())
    with attempt(errors, "node diagnostics"):
        ids = [
            i["InstanceId"]
            for i in instances(lab)
            if i["State"]["Name"] == "running" and tags(i)[ROLE] != "client"
        ]
        if ids:
            ssm = lab.aws.client("ssm")
            script = """
ip -br -4 address
ip -4 rule
ip -4 route show table all
networkctl --no-pager list || true
systemctl is-active kubelet || true
"""
            cmd = submit(ssm, ids, script, timeout=30)
            collect(ssm, ids, cmd, timeout=15, diagnostics=lab)
    for error in errors:
        print(f"Bootstrap diagnostics incomplete: {error}", file=sys.stderr)


def label(lab, name):
    kubectl(lab, "label", "node", name, CANDIDATE + "=true", "--overwrite")


def register(lab, workers):
    def registered():
        selected = {}
        for node in get(lab, "nodes")["items"]:
            for addr in node["status"]["addresses"]:
                if addr["type"] == "InternalIP" and addr["address"] in workers:
                    selected[node["metadata"]["name"]] = workers[addr["address"]]
        if len(selected) == len(workers) and set(selected.values()) == set(workers.values()):
            return selected

    selected = wait("worker registration", registered)
    for name in selected:
        kubectl(lab, "wait", "--for=condition=Ready", "node/" + name, "--timeout=3m")
    command(lab, list(workers.values()), "command -v tcpdump >/dev/null || dnf -qy install tcpdump")
    lab.record(
        "nodes",
        workers=selected,
        versions=[n["status"]["nodeInfo"] for n in get(lab, "nodes")["items"]],
    )
    return selected


def replace(lab, state, node):
    import kubeadm

    old = state["workers"][node]
    machines = instances(lab)
    (victim,) = (
        i for i in machines if i["InstanceId"] == old and tags(i)[ROLE].startswith("worker")
    )
    current = get(lab, "node", node)
    if not any(
        a["type"] == "InternalIP" and a["address"] == victim["PrivateIpAddress"]
        for a in current["status"]["addresses"]
    ):
        raise ValueError("Worker address mismatch")
    (lease,) = (
        item
        for item in get(lab, "nektaraddressleases")["items"]
        if item["spec"]["nodeRef"]["uid"] == current["metadata"]["uid"]
    )
    lab.ec2.terminate_instances(InstanceIds=[old])
    lab.ec2.get_waiter("instance_terminated").wait(InstanceIds=[old])
    # Managed groups replace terminated instances automatically. Never remove a new Node.
    observed = get(lab, "nodes")["items"]
    if any(n["metadata"]["uid"] == current["metadata"]["uid"] for n in observed):
        kubectl(
            lab,
            "delete",
            "--raw",
            f"/api/v1/nodes/{node}",
            "-f",
            "-",
            stdin=json.dumps(
                {
                    "apiVersion": "v1",
                    "kind": "DeleteOptions",
                    "preconditions": {"uid": current["metadata"]["uid"]},
                }
            ),
        )
    meta = lease["metadata"]
    kubectl(
        lab, "annotate", "nektaraddresslease", meta["name"], PREFIX + "abandon-node=" + meta["uid"]
    )
    if lab.platform == "kubeadm":
        (master,) = (i["InstanceId"] for i in machines if tags(i)[ROLE] == "control")
        new = launch(lab, "worker-" + uuid4().hex[:8], victim["SubnetId"], victim["ImageId"])
        nodes = ready(lab, 4)
        command(lab, [new], kubeadm.INSTALL, timeout=600)
        kubeadm.join(lab, master, [new])
    else:
        nodes = ready(lab, 3)
    (worker,) = (
        i
        for i in nodes
        if tags(i)[ROLE].startswith("worker") and i["InstanceId"] not in state["workers"].values()
    )
    fresh = register(lab, {worker["PrivateIpAddress"]: worker["InstanceId"]})
    del state["workers"][node]
    state["workers"].update(fresh)
    (lab.path / "state.json").write_text(json.dumps(state))
    lab.record("replaced worker", old=old, replacement=fresh)
    return fresh


def destroy(lab, errors):
    import eks

    def terminated(client):
        remaining = [i for i in instances(lab) if (tags(i)[ROLE] == "client") == client]
        ids = [
            i["InstanceId"]
            for i in remaining
            if i["State"]["Name"] in ("running", "stopped", "pending")
        ]
        if ids:
            remove(lab.ec2.terminate_instances, InstanceIds=ids)
        return not remaining

    with attempt(errors, "client termination"):
        wait("client termination", lambda: terminated(True), timeout=420, interval=10)
    with attempt(errors, "cluster termination"):
        if lab.platform == "eks":
            eks.destroy(lab)
        wait("EC2 termination", lambda: terminated(False), timeout=420, interval=10)
        if lab.platform == "eks":
            with attempt(errors, "launch templates"):
                eks.destroy_templates(lab)
        return True
    return False


def volumes(lab):
    def gone():
        volumes = lab.owned(lab.ec2.describe_volumes, "Volumes")
        for volume in volumes:
            if volume["State"] == "available":
                remove(lab.ec2.delete_volume, VolumeId=volume["VolumeId"])
        return not volumes

    wait("EBS volume deletion", gone)


def cilium(lab, host, port, devices):
    return {
        "cluster": {"name": lab.id},
        "eni": {"enabled": True, "gcTags": lab.tags | {ROLE: "cilium"}},
        "ipam": {"mode": "eni"},
        "routingMode": "native",
        "ipv4NativeRoutingCIDR": NODES,
        "kubeProxyReplacement": True,
        "bgpControlPlane": {"enabled": True},
        "prometheus": {"enabled": True},
        "k8sServiceHost": host,
        "k8sServicePort": port,
        "devices": sorted(set(devices)) + ["nkt+"],
    }
