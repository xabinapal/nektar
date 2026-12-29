"""One Ubuntu control plane and a worker in each availability zone."""

import json
import re
import shlex
import subprocess
from base64 import b64decode
from uuid import uuid4

from compute import K8S, command, ingress, instances, launch, local, ready, role
from lab import filters, on_exit

INSTALL = f"""
cloud-init status --wait >/dev/null
export DEBIAN_FRONTEND=noninteractive
modprobe overlay
modprobe br_netfilter
sysctl -qw net.ipv4.ip_forward=1
apt-get -qq update
apt-get -qq install -y containerd gpg tcpdump
mkdir -p /etc/containerd
containerd config default >/etc/containerd/config.toml
sed -i 's/SystemdCgroup = false/SystemdCgroup = true/' /etc/containerd/config.toml
systemctl restart containerd
repo=https://pkgs.k8s.io/core:/stable:/v{K8S}/deb/
curl -fsSL "${{repo}}Release.key" | gpg --dearmor -o /etc/apt/keyrings/kubernetes.gpg
echo "deb [signed-by=/etc/apt/keyrings/kubernetes.gpg] $repo /" >/etc/apt/sources.list.d/kubernetes.list
apt-get -qq update
apt-get -qq install -y kubelet kubeadm
systemctl enable kubelet
"""


def start(lab, net, ubuntu):
    sg = lab.ec2.describe_security_groups(
        Filters=filters(**{"vpc-id": net["vpc"], "group-name": "default"})
    )["SecurityGroups"][0]["GroupId"]
    ingress(lab, sg, api=True)
    master = launch(lab, "control", net["subnets"][0], ubuntu)
    workers = [
        launch(lab, f"worker-{i}", subnet, ubuntu) for i, subnet in enumerate(net["subnets"])
    ]
    nodes = ready(lab)
    control = next(i for i in nodes if i["InstanceId"] == master)
    public = control["PublicIpAddress"]
    private = control["PrivateIpAddress"]
    lab.step("installing kubeadm and containerd")
    command(lab, [master, *workers], INSTALL, timeout=600)
    lab.step("initializing kubeadm control plane", instance=master)
    command(
        lab,
        [master],
        f"""
kubeadm init --apiserver-cert-extra-sans={public} --skip-phases=addon/kube-proxy \
    --kubernetes-version="$(kubeadm version -o short)" --skip-token-print
""",
        timeout=600,
    )
    configure(lab, master, public)
    join(lab, master, workers)
    return nodes, private, 6443


def join(lab, master, workers):
    lab.step("joining kubeadm workers", instances=workers)
    instruction = command(lab, [master], "kubeadm token create --ttl 10m --print-join-command")[0]
    if not re.fullmatch(
        r"kubeadm join [0-9.]+:6443 --token [a-z0-9.]+\s+--discovery-token-ca-cert-hash sha256:[0-9a-f]{64}",
        instruction,
    ):
        raise RuntimeError("Unexpected kubeadm join command")
    with on_exit(command, lab, [master], "kubeadm token delete " + instruction.split()[4]):
        command(lab, workers, instruction)


def ensure_access(lab, state):
    config = json.loads((lab.path / "kubeconfig").read_text())
    certificate = config["users"][0]["user"]["client-certificate-data"]
    try:
        local(
            "openssl", "x509", "-noout", "-checkend", "3600", input=b64decode(certificate).decode()
        )
        return
    except subprocess.CalledProcessError:
        pass
    controls = [i for i in instances(lab) if role(i) == "control"]
    if (
        len(controls) != 1
        or controls[0]["InstanceId"] != state["control"]
        or controls[0]["VpcId"] != state["network"]["nodes"]["vpc"]
    ):
        raise ValueError("Unexpected kubeadm control plane")
    ca = config["clusters"][0]["cluster"]["certificate-authority-data"]
    configure(lab, state["control"], controls[0]["PublicIpAddress"], ca)


def configure(lab, master, public, expected_ca=None):
    # Only public material crosses SSM. The private key stays in the per-run directory.
    key = lab.path / "client.key"
    if expected_ca is None:
        args = [
            "-newkey",
            "ec",
            "-pkeyopt",
            "ec_paramgen_curve:prime256v1",
            "-nodes",
            "-keyout",
            key,
        ]
        check_ca = ""
    else:
        args = ["-key", key]
        check_ca = f'test "$ca" = {shlex.quote(expected_ca)} || {{ echo "Kubeadm CA changed" >&2; exit 1; }}'
    csr = local("openssl", "req", "-new", *args, "-subj", "/CN=acceptance/O=kubeadm:cluster-admins")
    ca, cert = command(
        lab,
        [master],
        f"""
cd /etc/kubernetes/pki
ca=$(base64 -w0 ca.crt)
{check_ca}
echo "$ca"
openssl x509 -req -CA ca.crt -CAkey ca.key -set_serial 0x{uuid4().hex} -days 1 <<'CSR' | base64 -w0
{csr.strip()}
CSR
""",
    )[0].splitlines()
    config = {
        "kind": "Config",
        "apiVersion": "v1",
        "current-context": "lab",
        "clusters": [
            {
                "name": "lab",
                "cluster": {"server": f"https://{public}:6443", "certificate-authority-data": ca},
            }
        ],
        "users": [
            {
                "name": "runner",
                "user": {"client-certificate-data": cert, "client-key": "client.key"},
            }
        ],
        "contexts": [{"name": "lab", "context": {"cluster": "lab", "user": "runner"}}],
    }
    tmp = lab.path / "kubeconfig.tmp"
    tmp.write_text(json.dumps(config))
    tmp.replace(lab.path / "kubeconfig")
