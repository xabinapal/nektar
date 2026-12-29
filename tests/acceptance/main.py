"""Local entry points for make acceptance*."""

import fcntl
import os
import shutil
import signal
import sys
from contextlib import contextmanager, nullcontext

import cleanup
import cluster
import compute
import deploy
import iam
import network
import scenarios
from lab import RUNS, Lab, discover, on_exit, required, session


@contextmanager
def lock():
    RUNS.mkdir(parents=True, exist_ok=True, mode=0o700)
    with (RUNS / "lock").open("a") as file:
        fcntl.flock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
        yield


def create(aws, platform, keep):
    lab = Lab.new(aws, platform)
    compute.runner()
    platform_tool = "aws" if platform == "eks" else "openssl"
    for name in ("make", "docker", "helm", "kubectl", "jq", "git", platform_tool):
        if not shutil.which(name):
            raise ValueError(f"Missing {name}")
    ready = False

    def teardown():
        if not ready and lab.gateways:
            cleanup.down(lab)

    with lab.report_progress(), on_exit(teardown):
        bundle = deploy.build(lab)
        lab.step("creating Transit Gateways and VPCs")
        net = network.create(lab)
        lab.step("creating IAM roles and instance profiles")
        runner = iam.create(lab)
        try:
            lab.step("launching cluster and clients", platform=lab.platform)
            state = cluster.bootstrap(lab, net)
        except Exception:
            lab.step("collecting cluster diagnostics")
            cluster.diagnose(lab)
            raise
        state["network"] = net
        state["runner"] = runner
        deploy.prepare(lab, state)
        deploy.install(lab, state, bundle)
        if keep:
            lab.record("ready")
            ready = True
        else:
            scenarios.run(lab, state, bundle)
            lab.record("scenarios passed")


def main(action):
    if os.getenv("CI") or os.getenv("GITHUB_ACTIONS"):
        raise ValueError("AWS acceptance is local only")
    if action in ("up", "acceptance"):
        platform = required("PLATFORM")
        if platform not in ("kubeadm", "eks"):
            raise ValueError("Use PLATFORM=kubeadm or PLATFORM=eks")
        with lock():
            aws = session()
            if discover(aws):
                raise ValueError("An AWS lab already exists. Run make acceptance-down first.")
            create(aws, platform, action == "up")
        return
    lab = discover(session())
    if action == "list":
        if lab:
            print(lab.id, lab.platform, lab.gateways)
        return
    if not lab:
        raise ValueError("No AWS lab found")
    if action == "status":
        print(lab.id, lab.platform, lab.gateways)
        print({k: len(v) for k, v in network.inventory(lab).items()})
        print([(i["InstanceId"], i["State"]["Name"]) for i in compute.instances(lab)])
        if (lab.path / "kubeconfig").exists():
            cluster.kubectl(
                lab, "get", "nodes,nektargateways,nektartunnels", "-o", "wide", capture=False
            )
        return
    with lock(), lab.report_progress():
        if action == "down":
            cleanup.down(lab)
            return
        lab.step("checking lab identities")
        state = cleanup.load_state(lab)
        cleanup.clear_fault(lab, state)
        if action == "test":
            scenarios.run(lab, state)
            lab.record("scenarios passed")
        elif action == "renew":
            deploy.renew(lab, state)
        elif action == "deploy":
            bundle = deploy.build(lab)
            deploy.ensure_session(lab, state, 25)
            running = cluster.kubectl(lab, "get", "nektargateways", "-o", "name")
            with scenarios.continuous(lab, state, shared_fault=True) if running else nullcontext():
                deploy.install(lab, state, bundle)
                if running:
                    scenarios.convergence(lab, state)
                    scenarios.traffic(lab, state)
        else:
            raise ValueError(action)


def interrupt(signum, frame):
    raise SystemExit(128 + signum)


if __name__ == "__main__":
    os.umask(0o077)
    signal.signal(signal.SIGTERM, interrupt)
    main(sys.argv[1])
