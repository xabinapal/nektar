"""Bootstrap, replace workers and tear down the kubeadm or EKS cluster."""

import json
import subprocess
import sys
from uuid import uuid4

import compute
import eks
import kubeadm
from lab import PREFIX, ROLE, attempt, remove, wait
from network import NODES, vpc_records

CILIUM = "1.20.6"
CANDIDATE = PREFIX + "gateway-candidate"
PRIMARY_DEVICE = r"""ip -4 route show default | sed -n '1s/.* dev \([^ ]*\).*/\1/p'"""


def kubectl(lab, *args, **kwargs):
    return compute.local("kubectl", "--kubeconfig", lab.path / "kubeconfig", *args, **kwargs)


def get(lab, *args):
    return json.loads(kubectl(lab, "get", *args, "-o", "json"))


def install_chart(lab, release, chart, namespace, values, *, timeout, version=None):
    args = ["helm", "upgrade", "--install", release, chart, "-n", namespace]
    if version:
        args.extend(["--version", version])
    args.extend(["--kubeconfig", lab.path / "kubeconfig", "--wait", "--timeout", timeout])
    lab.step("installing Helm release", release=release, timeout=timeout)
    compute.local(*args, "-f", "-", input=json.dumps(values), capture=False)


def delete_uid(lab, path, uid):
    options = {"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": {"uid": uid}}
    kubectl(lab, "delete", "--raw", path, "-f", "-", input=json.dumps(options))


def bootstrap(lab, net):
    ubuntu = lab.ssm.get_parameter(
        Name="/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id"
    )["Parameter"]["Value"]
    clients = {
        name: compute.launch(lab, "client-" + name, side["client"]["subnets"][0], ubuntu)
        for name, side in net["sides"].items()
    }
    module = eks if lab.platform == "eks" else kubeadm
    nodes, host, port = module.start(lab, net["nodes"], ubuntu)
    workers = {i["PrivateIpAddress"]: i["InstanceId"] for i in nodes if compute.role(i) == "worker"}
    if len(workers) != 2:
        raise RuntimeError("Expected two workers")
    watch = ("auth", "can-i", "watch", "deployments.apps", "-n", "kube-system")
    print("Checking access to watch deployments in kube-system", flush=True)
    kubectl(lab, *watch, "--request-timeout=10s", timeout=20, capture=False)
    devices = compute.command(lab, list(workers.values()), PRIMARY_DEVICE)
    if not all(d and d.isalnum() for d in devices):
        raise RuntimeError("Cannot identify primary devices")
    values = cilium(lab, host, port, devices)
    chart = "oci://quay.io/cilium/charts/cilium"
    install_chart(lab, "cilium", chart, "kube-system", values, version=CILIUM, timeout="9m")
    if lab.platform == "eks":
        eks.finish(lab)
    lab.step("waiting for CoreDNS rollout")
    kubectl(lab, "-n", "kube-system", "rollout", "status", "deployment/coredns", "--timeout=3m")
    selected = register(lab, workers)
    for name in selected:
        label(lab, name)
    lab.record("cluster", workers=selected, cilium=values)
    addresses = {i["InstanceId"]: i["PrivateIpAddress"] for i in nodes}
    return {
        "clients": clients,
        "control": next((i["InstanceId"] for i in nodes if compute.role(i) == "control"), None),
        "workers": selected,
        "sources": {name: addresses[instance] for name, instance in clients.items()},
    }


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
            for i in compute.instances(lab)
            if i["State"]["Name"] == "running" and not compute.role(i).startswith("client-")
        ]
        if ids:
            script = """
ip -br -4 address
ip -4 rule
ip -4 route show table all
networkctl --no-pager list || true
systemctl is-active kubelet || true
"""
            cmd = compute.submit(lab.ssm, ids, script, timeout=30)
            compute.collect(lab.ssm, ids, cmd, timeout=15, diagnostics=lab)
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

    lab.step("preparing Kubernetes workers", instances=list(workers.values()))
    selected = wait("worker registration", registered)
    for name in selected:
        kubectl(lab, "wait", "--for=condition=Ready", "node/" + name, "--timeout=3m")
    compute.command(
        lab, list(workers.values()), "command -v tcpdump >/dev/null || dnf -qy install tcpdump"
    )
    lab.record(
        "nodes",
        workers=selected,
        versions=[n["status"]["nodeInfo"] for n in get(lab, "nodes")["items"]],
    )
    return selected


def verify_worker(lab, state, node):
    (machine,) = (
        i
        for i in compute.instances(lab)
        if i["InstanceId"] == state["workers"][node]
        and compute.role(i) == "worker"
        and i["VpcId"] == state["network"]["nodes"]["vpc"]
    )
    current = get(lab, "node", node)
    if not any(
        a["type"] == "InternalIP" and a["address"] == machine["PrivateIpAddress"]
        for a in current["status"]["addresses"]
    ):
        raise ValueError("Worker address mismatch")
    return machine, current["metadata"]["uid"]


def replace(lab, state, node):
    victim, uid = verify_worker(lab, state, node)
    old = victim["InstanceId"]
    leases = [
        item
        for item in get(lab, "nektaraddressleases")["items"]
        if item["spec"]["nodeRef"] == {"name": node, "uid": uid}
    ]
    expected = {side["uid"] for side in state["network"]["sides"].values()}
    if (
        len(leases) != 2
        or len(expected) != 2
        or {lease["spec"]["gatewayRef"]["uid"] for lease in leases} != expected
    ):
        raise ValueError("Expected one assignment from each gateway on this worker")
    # The termination reply and the waiter can both be interrupted.
    state["retiringWorker"] = {"instance": old, "node": node, "uid": uid}
    lab.save(state)
    lab.step("terminating worker for replacement", node=node, instance=old)
    lab.ec2.terminate_instances(InstanceIds=[old])
    lab.ec2.get_waiter("instance_terminated").wait(InstanceIds=[old])

    def old_node_present():
        return any(n["metadata"]["uid"] == uid for n in get(lab, "nodes")["items"])

    if old_node_present():
        try:
            delete_uid(lab, f"/api/v1/nodes/{node}", uid)
        except subprocess.SubprocessError:
            # EKS can remove the original Node between our read and delete.
            if old_node_present():
                raise
    for lease in leases:
        meta = lease["metadata"]
        kubectl(
            lab,
            "annotate",
            "nektaraddresslease",
            meta["name"],
            PREFIX + "abandon-node=" + meta["uid"],
        )
    if lab.platform == "kubeadm":
        new = compute.launch(
            lab, "worker-" + uuid4().hex[:8], victim["SubnetId"], victim["ImageId"]
        )
    nodes = compute.ready(lab)
    (worker,) = (
        i
        for i in nodes
        if compute.role(i) == "worker" and i["InstanceId"] not in state["workers"].values()
    )
    if lab.platform == "kubeadm":
        if worker["InstanceId"] != new:
            raise ValueError("Unexpected replacement instance")
        lab.step("installing kubeadm and containerd", instance=new)
        compute.command(lab, [new], kubeadm.INSTALL, timeout=600)
        kubeadm.join(lab, state["control"], [new])
    fresh = register(lab, {worker["PrivateIpAddress"]: worker["InstanceId"]})
    del state["workers"][node]
    state["workers"].update(fresh)
    del state["retiringWorker"]
    lab.save(state)
    lab.record("replaced worker", old=old, replacement=fresh)
    return fresh


def destroy(lab, errors, *, client_only=False):
    state = lab.read()
    net = state.get("network", {})
    clients = {"client-" + name: ident for name, ident in state.get("clients", {}).items()}
    workers = set(state.get("workers", {}).values())
    control = state.get("control")
    hosts = workers | {control} if control else workers
    discovered = lab.owned(lab.ec2.describe_vpcs, "Vpcs") if not net and not client_only else ()
    vpcs = vpc_records(net, discovered)

    def matches(instance):
        role = compute.role(instance)
        ident = instance["InstanceId"]
        if role.startswith("client-"):
            if ident in hosts or (clients and clients.get(role) != ident) or role not in vpcs:
                return False
            parent = vpcs[role]
        else:
            if ident in clients.values():
                return False
            if role == "control":
                if lab.platform != "kubeadm" or ident in workers or (control and control != ident):
                    return False
            elif role != "worker" or ident == control:
                return False
            parent = vpcs["nodes"]
        # EC2 can drop network details before a terminating instance disappears.
        if instance["State"]["Name"] == "shutting-down":
            return True
        return instance["VpcId"] == parent.get("vpc") and (
            "subnets" not in parent or instance.get("SubnetId") in parent["subnets"]
        )

    def terminated(client):
        remaining = [
            i for i in compute.instances(lab) if compute.role(i).startswith("client-") == client
        ]
        if client_only:
            remaining = [i for i in remaining if i["InstanceId"] in clients.values() and matches(i)]
        elif not all(matches(i) for i in remaining):
            raise ValueError("Unexpected instance identity or VPC")
        ids = [
            i["InstanceId"]
            for i in remaining
            if i["State"]["Name"] in ("running", "stopped", "pending")
        ]
        if ids:
            remove(lab.ec2.terminate_instances, InstanceIds=ids)
        if remaining:
            return False
        # A filtered scan can omit a live machine. IDs alone never authorize termination.
        saved = clients.values() if client else hosts
        for ident in saved:
            instance = compute.instance_by_id(lab, ident)
            if instance and instance["State"]["Name"] != "terminated":
                return False
        return True

    with attempt(errors, "client termination"):
        lab.step("terminating EC2 clients")
        wait("client termination", lambda: terminated(True), timeout=420, interval=10)
    if client_only:
        return False
    with attempt(errors, "cluster termination"):
        if lab.platform == "eks":
            eks.destroy(lab)
        lab.step("waiting for EC2 cluster instances to terminate")
        wait("EC2 termination", lambda: terminated(False), timeout=420, interval=10)
        if lab.platform == "eks":
            with attempt(errors, "launch templates"):
                eks.destroy_templates(lab)
        return True
    return False


def cilium(lab, host, port, devices):
    return {
        "cluster": {"name": lab.id},
        "eni": {"enabled": True, "gcTags": lab.tags | {ROLE: "cilium"}},
        "ipam": {"mode": "eni"},
        "routingMode": "native",
        "ipv4NativeRoutingCIDR": NODES,
        "kubeProxyReplacement": True,
        "bpf": {"lbExternalClusterIP": True},
        "bgpControlPlane": {"enabled": True},
        "prometheus": {"enabled": True},
        "k8sServiceHost": host,
        "k8sServicePort": port,
        "devices": sorted(set(devices)) + ["nkt+"],
    }
