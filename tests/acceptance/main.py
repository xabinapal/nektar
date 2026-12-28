"""Local entry points for make acceptance*."""

import fcntl
import os
import shutil
import signal
import sys
from contextlib import contextmanager, nullcontext

import cleanup
import compute
import deploy
import iam
import network
import scenarios
from lab import RUNS, Lab, discover, required, session


@contextmanager
def lock():
    RUNS.mkdir(parents=True, exist_ok=True, mode=0o700)
    with (RUNS / "lock").open("a") as file:
        fcntl.flock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
        yield


def create(aws, platform, keep):
    lab = Lab.new(aws, platform)
    compute.runner()
    tools = [
        "make",
        "docker",
        "helm",
        "kubectl",
        "jq",
        "git",
        "aws" if platform == "eks" else "openssl",
    ]
    for name in tools:
        if not shutil.which(name):
            raise ValueError(f"Missing {name}")
    previous = os.getenv("PREVIOUS_TAG") if not keep else None
    bundle = deploy.build(lab, previous=previous)
    ready = False
    try:
        net = network.create(lab)
        iam.create(lab)
        try:
            state = compute.bootstrap(lab, net)
        except Exception:
            compute.diagnose(lab)
            raise
        state["network"] = net
        deploy.prepare(lab, net)
        deploy.install(lab, state, bundle, previous)
        if keep:
            lab.record("ready")
            ready = True
        else:
            scenarios.run(lab, state, bundle)
            lab.record("scenarios passed")
    finally:
        if not ready and lab.tgw:
            cleanup.down(lab)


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
            print(lab.id, lab.platform, lab.tgw)
        return
    if not lab:
        raise ValueError("No AWS lab found")
    if action == "status":
        print(lab.id, lab.platform, lab.tgw)
        print({k: len(v) for k, v in network.inventory(lab).items()})
        print([(i["InstanceId"], i["State"]["Name"]) for i in compute.instances(lab)])
        if (lab.path / "kubeconfig").exists():
            compute.kubectl(
                lab, "get", "nodes,nektargateways,nektartunnels", "-o", "wide", capture=False
            )
        return
    with lock():
        if action == "down":
            cleanup.down(lab)
            return
        state = cleanup.load_state(lab)
        if action == "test":
            scenarios.run(lab, state)
            lab.record("scenarios passed")
        elif action == "renew":
            deploy.controller_session(lab)
            deploy.rollout(lab, "deployment/nektar-controller", restart=True)
        elif action == "deploy":
            bundle = deploy.build(lab)
            running = compute.kubectl(
                lab, "get", scenarios.GATEWAY, "--ignore-not-found", "-o", "name"
            )
            with scenarios.continuous(lab, state) if running else nullcontext():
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
