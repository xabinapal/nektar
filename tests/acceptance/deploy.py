"""Build the checkout once, import into containerd and install the packaged chart."""

import gzip
import hashlib
import json
import shutil
import subprocess
from base64 import b64encode
from datetime import UTC, datetime
from shlex import quote
from uuid import uuid4

import iam
from compute import command, get, kubectl, local
from lab import PREFIX, ROOT

NAMESPACE = "nektar-system"
COMPONENTS = ("controller", "agent")
CREDENTIALS = {
    "AWS_ACCESS_KEY_ID": "AccessKeyId",
    "AWS_SECRET_ACCESS_KEY": "SecretAccessKey",
    "AWS_SESSION_TOKEN": "SessionToken",
}


def build(lab, platform="linux/amd64", previous=None):
    revision = local("git", "rev-parse", "HEAD").strip()
    version = f"dev-{revision[:10]}-{uuid4().hex[:8]}"
    date = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    created = [f"nektar-{component}:{version}" for component in COMPONENTS]
    exported = False
    try:
        local(
            "make",
            "image-check",
            "chart",
            f"VERSION={version}",
            f"COMMIT={revision}",
            f"BUILD_DATE={date}",
            f"IMAGE_PLATFORMS={platform}",
            timeout=1200,
            capture=False,
        )
        images = created.copy()
        if previous:
            images.extend(f"nektar-{component}:{previous}" for component in COMPONENTS)
        ids = local("docker", "image", "inspect", "--format", "{{.Id}}", *images).splitlines()
        lab.path.mkdir(parents=True, exist_ok=True, mode=0o700)
        path = lab.path / "images.tar.gz"
        with (
            subprocess.Popen(
                ["docker", "image", "save", "--platform", platform, *images], stdout=subprocess.PIPE
            ) as proc,
            gzip.open(path, "wb", compresslevel=1) as archive,
        ):
            shutil.copyfileobj(proc.stdout, archive)
            if proc.wait():
                raise RuntimeError("Docker image export failed")
        exported = True
    finally:
        # A failed build may have loaded only one tag. Never remove PREVIOUS_TAG.
        subprocess.run(["docker", "image", "rm", *created], check=exported)
    manifest = json.loads((ROOT / "charts/release-please-manifest.json").read_text())
    chart = ROOT / f"dist/charts/nektar-{manifest['charts/nektar']}.tgz"
    with path.open("rb") as src:
        sha = hashlib.file_digest(src, "sha256").hexdigest()
    lab.record(
        "build",
        revision=revision,
        platform=platform,
        images=dict(zip(images, ids, strict=True)),
        archive=sha,
        chart=hashlib.sha256(chart.read_bytes()).hexdigest(),
    )
    return version, chart, path, sha


def import_script(file, sha, version):
    return f"""
file={quote(str(file))}
trap 'rm -f "$file"' EXIT
echo "{sha}  $file" | sha256sum -c -
gzip -dc "$file" | ctr -n k8s.io images import -
for image in nektar-controller nektar-agent; do
    ctr -n k8s.io images ls -q | grep -Fx "docker.io/library/$image:{version}"
done
"""


def load(lab, workers, bundle):
    version, _, archive, sha = bundle
    for node, instance in workers.items():
        name = "import-" + uuid4().hex[:12]
        file = f"/var/tmp/{lab.name}-{name}.gz"
        pod = {
            "apiVersion": "v1",
            "kind": "Pod",
            "metadata": {"name": name},
            "spec": {
                "nodeName": node,
                "automountServiceAccountToken": False,
                "restartPolicy": "Never",
                "terminationGracePeriodSeconds": 0,
                "activeDeadlineSeconds": 300,
                "volumes": [
                    {"name": "archive", "hostPath": {"type": "FileOrCreate", "path": file}}
                ],
                "containers": [
                    {
                        "name": "transfer",
                        "image": "docker.io/library/busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028",
                        "command": ["sleep", "300"],
                        "securityContext": {
                            "allowPrivilegeEscalation": False,
                            "readOnlyRootFilesystem": True,
                            "capabilities": {"drop": ["ALL"]},
                        },
                        "volumeMounts": [{"name": "archive", "mountPath": "/archive"}],
                    }
                ],
            },
        }
        try:
            try:
                kubectl(lab, "create", "-f", "-", stdin=json.dumps(pod))
                kubectl(lab, "wait", "--for=condition=Ready", "pod/" + name, "--timeout=2m")
                # kubectl can exit successfully after a truncated stdin stream.
                for _ in range(3):
                    with archive.open("rb") as stream:
                        sent = subprocess.run(
                            [
                                "kubectl",
                                "--kubeconfig",
                                lab.path / "kubeconfig",
                                "exec",
                                "-i",
                                name,
                                "--",
                                "sh",
                                "-ec",
                                "cat > /archive && sha256sum /archive",
                            ],
                            check=False,
                            stdin=stream,
                            timeout=150,
                            stdout=subprocess.PIPE,
                            text=True,
                        )
                    if sent.returncode == 0 and sent.stdout.split() == [sha, "/archive"]:
                        break
                else:
                    raise RuntimeError(f"Image transfer failed on {node}")
            finally:
                kubectl(lab, "delete", "pod", name, "--ignore-not-found", "--timeout=30s")
        except BaseException:
            command(lab, [instance], "rm -f " + file)
            raise
        command(lab, [instance], import_script(file, sha, version))


def values(version, region):
    result = {"imagePullPolicy": "Never"}
    for component in COMPONENTS:
        result[component] = {"image": {"repository": f"nektar-{component}", "tag": version}}
    result["controller"]["env"] = [
        {"name": "AWS_REGION", "value": region},
        {"name": "AWS_EC2_METADATA_DISABLED", "value": "true"},
        *[
            {"name": key, "valueFrom": {"secretKeyRef": {"name": "controller-aws", "key": key}}}
            for key in CREDENTIALS
        ],
    ]
    return result


def prepare(lab, net):
    uid = get(lab, "namespace", "kube-system")["metadata"]["uid"]
    lab.ec2.create_tags(Resources=[lab.tgw], Tags=[{"Key": PREFIX + "cluster-uid", "Value": uid}])
    iam.put_controller_policy(lab, uid, net)
    namespace = {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": NAMESPACE}}
    kubectl(lab, "apply", "--server-side", "-f", "-", stdin=json.dumps(namespace))
    controller_session(lab)


def controller_session(lab):
    credentials = iam.assume_controller(lab)
    secret = {
        "apiVersion": "v1",
        "kind": "Secret",
        "metadata": {"name": "controller-aws", "namespace": NAMESPACE},
        "data": {k: b64encode(credentials[v].encode()).decode() for k, v in CREDENTIALS.items()},
    }
    kubectl(lab, "apply", "--server-side", "-f", "-", stdin=json.dumps(secret))
    lab.record("controller session", expires=credentials["Expiration"].isoformat())


def rollout(lab, workload, *, restart):
    if restart:
        kubectl(lab, "-n", NAMESPACE, "rollout", "restart", workload)
    kubectl(lab, "-n", NAMESPACE, "rollout", "status", workload, "--timeout=3m")


def install(lab, state, bundle, previous=None):
    version, chart, _, _ = bundle
    load(lab, state["workers"], bundle)
    release(lab, state, chart, previous or version)


def release(lab, state, chart, version):
    local(
        "helm",
        "upgrade",
        "--install",
        "nektar",
        chart,
        "--kubeconfig",
        lab.path / "kubeconfig",
        "-n",
        NAMESPACE,
        "-f",
        "-",
        "--wait",
        "--timeout",
        "3m",
        stdin=json.dumps(values(version, lab.aws.region_name)),
        capture=False,
    )
    state["version"] = version
    (lab.path / "state.json").write_text(json.dumps(state))
    lab.record("deployed", version=version)
