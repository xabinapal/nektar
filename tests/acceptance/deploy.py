"""Build the checkout once, import into containerd and install the packaged chart."""

import gzip
import hashlib
import json
import shutil
import subprocess
from base64 import b64encode
from datetime import UTC, datetime, timedelta
from shlex import quote
from uuid import uuid4

import iam
from cluster import get, install_chart, kubectl
from compute import command, local
from lab import PREFIX, ROOT, on_exit

NAMESPACE = "nektar-system"
COMPONENTS = ("controller", "agent")
CREDENTIALS = {
    "AWS_ACCESS_KEY_ID": "AccessKeyId",
    "AWS_SECRET_ACCESS_KEY": "SecretAccessKey",
    "AWS_SESSION_TOKEN": "SessionToken",
}


def build(lab, platform="linux/amd64"):
    lab.step("building images and chart", platform=platform)
    revision = local("git", "rev-parse", "HEAD").strip()
    version = f"dev-{revision[:10]}-{uuid4().hex[:8]}"
    date = datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
    images = [f"nektar-{component}:{version}" for component in COMPONENTS]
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
        # A failed build may have loaded only one tag.
        subprocess.run(["docker", "image", "rm", *images], check=exported)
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


def transfer(lab, name, archive, sha):
    # kubectl can exit successfully after a truncated stdin stream.
    args = ("exec", "-i", name, "--", "sh", "-ec", "cat > /archive && sha256sum /archive")
    for _ in range(3):
        try:
            with archive.open("rb") as stream:
                sent = kubectl(lab, *args, stdin=stream, timeout=150)
        except subprocess.CalledProcessError:
            continue
        if sent.split() == [sha, "/archive"]:
            return
    raise RuntimeError(f"Image transfer failed in pod {name}")


def load(lab, workers, bundle):
    version, _, archive, sha = bundle
    for node, instance in workers.items():
        lab.step("loading images on worker", node=node)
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
            with on_exit(
                kubectl, lab, "delete", "pod", name, "--ignore-not-found", "--timeout=30s"
            ):
                kubectl(lab, "create", "-f", "-", input=json.dumps(pod))
                kubectl(lab, "wait", "--for=condition=Ready", "pod/" + name, "--timeout=2m")
                transfer(lab, name, archive, sha)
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


def prepare(lab, state):
    uid = get(lab, "namespace", "kube-system")["metadata"]["uid"]
    lab.ec2.create_tags(
        Resources=list(lab.gateways.values()), Tags=[{"Key": PREFIX + "cluster-uid", "Value": uid}]
    )
    state["cluster"] = uid
    lab.save(state)
    iam.put_controller_policy(lab, uid, state["network"])
    namespace = {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": NAMESPACE}}
    kubectl(lab, "apply", "--server-side", "-f", "-", input=json.dumps(namespace))
    state["controllerExpires"] = controller_session(lab)
    lab.save(state)


def controller_session(lab):
    credentials = iam.assume_controller(lab)
    secret = {
        "apiVersion": "v1",
        "kind": "Secret",
        "metadata": {"name": "controller-aws", "namespace": NAMESPACE},
        "data": {k: b64encode(credentials[v].encode()).decode() for k, v in CREDENTIALS.items()},
    }
    kubectl(lab, "apply", "--server-side", "-f", "-", input=json.dumps(secret))
    expires = credentials["Expiration"].isoformat()
    lab.record("controller session", expires=expires)
    return expires


def renew(lab, state):
    if lab.aws.client("sts").get_caller_identity()["UserId"] != state["runner"]:
        raise ValueError("Use the original AWS identity and role session name to renew")
    expires = controller_session(lab)
    workload = "deployment/nektar-controller"
    lab.step("rolling out controller credentials")
    kubectl(lab, "-n", NAMESPACE, "rollout", "restart", workload)
    kubectl(lab, "-n", NAMESPACE, "rollout", "status", workload, "--timeout=3m")
    state["controllerExpires"] = expires
    lab.save(state)


def ensure_session(lab, state, minutes):
    if datetime.fromisoformat(state["controllerExpires"]) < datetime.now(UTC) + timedelta(
        minutes=minutes
    ):
        renew(lab, state)


def install(lab, state, bundle):
    version, chart, _, _ = bundle
    load(lab, state["workers"], bundle)
    install_chart(
        lab, "nektar", chart, NAMESPACE, values(version, lab.aws.region_name), timeout="3m"
    )
    state["version"] = version
    state.pop("controllerStopped", None)
    lab.save(state)
    lab.record("deployed", version=version)
