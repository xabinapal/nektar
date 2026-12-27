"""One Ubuntu control plane and a worker in each availability zone."""

import json
import re

from compute import K8S, command, ingress, launch, local, ready
from lab import filters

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
    nodes = ready(lab, 4)
    control = next(i for i in nodes if i["InstanceId"] == master)
    public = control["PublicIpAddress"]
    private = control["PrivateIpAddress"]
    command(lab, [master, *workers], INSTALL, timeout=600)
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
    instruction = command(lab, [master], "kubeadm token create --ttl 10m --print-join-command")[0]
    if not re.fullmatch(
        r"kubeadm join [0-9.]+:6443 --token [a-z0-9.]+\s+--discovery-token-ca-cert-hash sha256:[0-9a-f]{64}",
        instruction,
    ):
        raise RuntimeError("Unexpected kubeadm join command")
    try:
        command(lab, workers, instruction)
    finally:
        command(lab, [master], "kubeadm token delete " + instruction.split()[4])


def configure(lab, master, public):
    # Only public material crosses SSM. The private key stays in the per-run directory.
    csr = local(
        "openssl",
        "req",
        "-new",
        "-newkey",
        "ec",
        "-pkeyopt",
        "ec_paramgen_curve:prime256v1",
        "-nodes",
        "-keyout",
        lab.path / "client.key",
        "-subj",
        "/CN=acceptance/O=kubeadm:cluster-admins",
    )
    ca, cert = command(
        lab,
        [master],
        f"""
cd /etc/kubernetes/pki
base64 -w0 ca.crt
echo
openssl x509 -req -CA ca.crt -CAkey ca.key -set_serial 0x{lab.id} -days 1 <<'CSR' | base64 -w0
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
    (lab.path / "kubeconfig").write_text(json.dumps(config))
