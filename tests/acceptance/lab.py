"""One disposable, account-bound AWS acceptance run."""

import json
import os
import re
import time
from contextlib import contextmanager, suppress
from dataclasses import dataclass, field
from datetime import UTC, datetime
from pathlib import Path
from threading import Condition, Thread
from uuid import uuid4

import boto3
from botocore.config import Config
from botocore.exceptions import (
    ClientError,
    ConnectTimeoutError,
    EndpointConnectionError,
    NoCredentialsError,
    ParamValidationError,
    PartialCredentialsError,
)

ROOT = Path(__file__).resolve().parents[2]
RUNS = ROOT / ".local/acceptance"
PREFIX = "nektar.dvzr.io/"
PURPOSE = PREFIX + "purpose"
RUN = PREFIX + "run"
PLATFORM = PREFIX + "platform"
ROLE = PREFIX + "role"


def required(name):
    value = os.getenv(name)
    if not value:
        raise ValueError(f"Set {name} explicitly")
    return value


def session():
    account = required("ACCEPTANCE_ACCOUNT")
    region = required("AWS_REGION")
    if not re.fullmatch(r"[0-9]{12}", account):
        raise ValueError("Expected a 12-digit ACCEPTANCE_ACCOUNT")
    aws = boto3.Session(region_name=region)
    if region not in aws.get_available_regions("ec2"):
        raise ValueError("Expected a commercial AWS region")
    if aws.client("sts").get_caller_identity()["Account"] != account:
        raise ValueError("AWS account differs from ACCEPTANCE_ACCOUNT")
    return aws


def wait(description, check, timeout=300, interval=5):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = check()
        if result:
            return result
        remaining = deadline - time.monotonic()
        if remaining > 0:
            time.sleep(min(interval, remaining))
    raise TimeoutError(description)


def filters(**values):
    return [{"Name": k, "Values": [v]} for k, v in values.items()]


def pages(call, key, **params):
    while True:
        page = call(**params)
        yield from page[key]
        if not page.get("NextToken"):
            return
        params["NextToken"] = page["NextToken"]


def tags(resource):
    # EC2 returns network interface tags as TagSet.
    return {item["Key"]: item["Value"] for item in resource.get("Tags", resource.get("TagSet", []))}


@contextmanager
def attempt(errors, step):
    """Keep independent cleanup steps running and report each failure."""
    try:
        yield
    except Exception as error:  # noqa: BLE001 - aggregate independent cleanup failures
        error.add_note(step)
        errors.append(error)


@contextmanager
def on_exit(action, *args, **kwargs):
    """Keep the original failure visible if its cleanup fails too."""
    try:
        yield
    except BaseException as failure:
        try:
            action(*args, **kwargs)
        except BaseException as cleanup:  # noqa: BLE001 - re-raise both, including interrupts
            raise BaseExceptionGroup("Operation and cleanup failed", [failure, cleanup]) from None
        raise
    action(*args, **kwargs)


def rejected(error):
    """Only for requests sent through a single-attempt client."""
    unsent = (
        NoCredentialsError,
        PartialCredentialsError,
        ParamValidationError,
        EndpointConnectionError,
        ConnectTimeoutError,
    )
    return isinstance(error, unsent) or (
        isinstance(error, ClientError)
        and error.response["ResponseMetadata"]["HTTPStatusCode"] < 500
    )


def remove(call, **params):
    """Retry dependencies on the next inventory pass. Surface real errors."""
    try:
        call(**params)
    except ClientError as error:
        code = error.response["Error"]["Code"]
        if not code.endswith(".NotFound") and code not in {
            "DependencyViolation",
            "IncorrectState",
            "InvalidState",
            "ResourceInUseException",
            "ResourceNotFoundException",
            "Gateway.NotAttached",
        }:
            raise


@dataclass
class Lab:
    aws: boto3.Session
    id: str
    platform: str
    gateways: dict[str, str] = field(default_factory=dict)

    def __post_init__(self):
        if not re.fullmatch("[0-9a-f]{32}", self.id) or self.platform not in ("kubeadm", "eks"):
            raise ValueError("Invalid run ID or platform")
        self._step_changed = Condition()
        self._step = None
        self.name = f"nektar-{self.id}"
        self.path = RUNS / self.id
        self.ec2 = self.aws.client("ec2", config=Config(retries={"mode": "standard"}))
        self.ssm = self.aws.client("ssm")
        self.tags = {PURPOSE: "acceptance", RUN: self.id, PLATFORM: self.platform}

    @classmethod
    def new(cls, aws, platform):
        return cls(aws, uuid4().hex, platform)

    def role_tags(self, role):
        return self.tags | {ROLE: role, "Name": f"{self.name}-{role}"}

    def tag_list(self, role):
        return [{"Key": k, "Value": v} for k, v in self.role_tags(role).items()]

    def spec(self, kind, role):
        return [{"ResourceType": kind, "Tags": self.tag_list(role)}]

    def owned(self, call, key):
        # These TGW APIs only document filtering by gateway ID. Check all tags locally.
        selected = filters(**{"tag:" + RUN: self.id})
        if key.startswith("TransitGateway"):
            selected = [{"Name": "transit-gateway-id", "Values": list(self.gateways.values())}]
        return [
            r for r in pages(call, key, Filters=selected) if self.tags.items() <= tags(r).items()
        ]

    def save(self, state):
        """Keep the last complete checkpoint if the local command is interrupted."""
        self.path.mkdir(parents=True, exist_ok=True, mode=0o700)
        tmp = self.path / "state.tmp"
        tmp.write_text(json.dumps(state))
        tmp.replace(self.path / "state.json")

    def read(self):
        path = self.path / "state.json"
        return json.loads(path.read_text()) if path.exists() else {}

    def step(self, event, **info):
        """Announce a new task or a change observed by an existing poll."""
        with self._step_changed:
            if self._step == (event, info):
                return
            self._step = event, info
            self._started = time.monotonic()
            self._step_changed.notify()
            with suppress(OSError):
                self.record(event, **info)

    @contextmanager
    def report_progress(self):
        """Report elapsed time even inside blocking SDK waiters and CLI calls."""
        done = False

        def heartbeat():
            with self._step_changed:
                while not done:
                    if not self._step_changed.wait(60) and self._step:
                        event, info = self._step
                        elapsed = int(time.monotonic() - self._started)
                        with suppress(OSError):
                            self.record("in progress", task=event, elapsed_seconds=elapsed, **info)

        thread = Thread(target=heartbeat, daemon=True)
        thread.start()
        try:
            yield
        finally:
            with self._step_changed:
                done = True
                self._step_changed.notify()
            thread.join()

    def record(self, event, **info):
        self.path.mkdir(parents=True, exist_ok=True, mode=0o700)
        entry = {"time": datetime.now(UTC).isoformat(), "run": self.id, "event": event, **info}
        with self._step_changed, (self.path / "events.jsonl").open("a") as out:
            print(json.dumps(entry, default=str), file=out)
            message = f"{self.id} {event}"
            print(f"{message} {info}" if info else message, flush=True)


def gateways(aws):
    for item in pages(
        aws.client("ec2").describe_transit_gateways,
        "TransitGateways",
        Filters=filters(**{"tag:" + PURPOSE: "acceptance"}),
    ):
        t = tags(item)
        if item["State"] in ("deleted", "failed") or t.get(ROLE) not in ("gateway-a", "gateway-b"):
            continue
        if item["OwnerId"] != required("ACCEPTANCE_ACCOUNT") or t.get(PURPOSE) != "acceptance":
            continue
        if t.get("Name") == f"nektar-{t.get(RUN)}-{t[ROLE]}":
            yield item


def discover(aws):
    """Gateway A is the discovery anchor. Always create it first and delete it last."""
    lab = None
    for item in gateways(aws):
        t = tags(item)
        if lab is None:
            try:
                lab = Lab(aws, t[RUN], t[PLATFORM])
            except KeyError, ValueError:
                continue
        if not lab.tags.items() <= t.items():
            continue
        side = t[ROLE][-1]
        if side in lab.gateways:
            raise ValueError(f"Duplicate gateway for {lab.id}/{side}")
        lab.gateways[side] = item["TransitGatewayId"]
    if lab and "a" not in lab.gateways:
        raise ValueError(f"Incomplete lab {lab.id}: gateway B found without gateway A")
    return lab
