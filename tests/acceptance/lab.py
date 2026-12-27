"""One disposable, account-bound AWS acceptance run."""

import json
import os
import re
import time
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import UTC, datetime
from pathlib import Path
from uuid import uuid4

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError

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
    while True:
        result = check()
        if result:
            return result
        if time.monotonic() >= deadline:
            raise TimeoutError(description)
        time.sleep(interval)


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
    tgw: str = ""

    def __post_init__(self):
        if not re.fullmatch("[0-9a-f]{32}", self.id) or self.platform not in ("kubeadm", "eks"):
            raise ValueError("Invalid run ID or platform")
        self.name = f"nektar-{self.id}"
        self.path = RUNS / self.id
        self.ec2 = self.aws.client("ec2", config=Config(retries={"mode": "standard"}))
        self.tags = {PURPOSE: "acceptance", RUN: self.id, PLATFORM: self.platform}

    @classmethod
    def new(cls, aws, platform):
        return cls(aws, uuid4().hex, platform)

    def spec(self, kind, role):
        pairs = self.tags | {ROLE: role, "Name": f"{self.name}-{role}"}
        return [{"ResourceType": kind, "Tags": [{"Key": k, "Value": v} for k, v in pairs.items()]}]

    def owned(self, call, key):
        # These TGW APIs only document filtering by gateway ID. Check all tags locally.
        selected = filters(
            **{"transit-gateway-id": self.tgw}
            if key.startswith("TransitGateway")
            else {"tag:" + RUN: self.id}
        )
        return [
            r for r in pages(call, key, Filters=selected) if self.tags.items() <= tags(r).items()
        ]

    def record(self, event, **info):
        self.path.mkdir(parents=True, exist_ok=True, mode=0o700)
        entry = {"time": datetime.now(UTC).isoformat(), "run": self.id, "event": event, **info}
        with (self.path / "events.jsonl").open("a") as out:
            print(json.dumps(entry, default=str), file=out)
        print(self.id, event, info, flush=True)


def discover(aws):
    """The TGW is always created first and removed last, including on partial failures."""
    for tgw in pages(
        aws.client("ec2").describe_transit_gateways,
        "TransitGateways",
        Filters=filters(**{"tag:" + PURPOSE: "acceptance"}),
    ):
        t = tags(tgw)
        if tgw["State"] in ("deleted", "failed") or t.get(ROLE) != "gateway":
            continue
        if tgw["OwnerId"] != required("ACCEPTANCE_ACCOUNT") or t.get(PURPOSE) != "acceptance":
            continue
        try:
            lab = Lab(aws, t[RUN], t[PLATFORM], tgw["TransitGatewayId"])
            if t.get("Name") == lab.name + "-gateway":
                return lab
        except (KeyError, ValueError):
            continue
    return None
