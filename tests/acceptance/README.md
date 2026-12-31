# AWS acceptance tests

Run from the repository root on macOS or Linux. The harness rejects live
runs in CI. See the [acceptance guide](https://nektar.dvzr.io/docs/aws-acceptance/)
for permissions, AWS resources, scenarios and expected results.

## Prerequisites

- For `make acceptance-check`, install Make, uv, Python 3.15 or later and awk.
  This offline check requires no AWS credentials.
- Live runs also need Git, Helm 4, kubectl, jq, AWS CLI v2 and Docker with
  Buildx, API 1.48 or later and Linux amd64 support. Install OpenSSL for kubeadm.
- Use a dedicated test account and a Region with two Availability Zones.
  Export AWS credentials, `AWS_REGION`, `ACCEPTANCE_ACCOUNT` (12 digits)
  and `ACCEPTANCE_RUNNER_IP` (your public IPv4 address without a mask).
  Set `ACCEPTANCE_BOUNDARY` if the account requires an IAM permissions boundary.

## Run

**AWS charges apply until cleanup finishes.** Check the identity and confirm
that `make acceptance-list` returns no lab before starting one.

```sh
aws sts get-caller-identity
make acceptance-list
```

Choose `PLATFORM=kubeadm` or `PLATFORM=eks`. A full run replaces a lab worker,
retires one gateway and attempts teardown on exit.

```sh
make acceptance PLATFORM=kubeadm
```

An interactive lab stays up until you remove it.

```sh
make acceptance-up PLATFORM=eks
make acceptance-status
make acceptance-test
```

Use `make acceptance-deploy` to install a new build and `make acceptance-renew`
to refresh the Controller session manually.

## Cleanup

After interactive use or interrupted teardown, keep the same checkout,
account, Region, AWS identity and role session name. Refresh expired runner
credentials. Keep `.local/acceptance/<run-id>/` intact until cleanup succeeds.

```sh
make acceptance-down
make acceptance-list
```

Check the final `cleanup` entry in `events.jsonl`. Expect empty `remaining`,
`unverified` and `errors` lists and no discoverable lab. If cleanup stopped,
resolve the reported error and retry `make acceptance-down`. Check the recorded
transit gateway IDs, resources tagged `nektar.dvzr.io/run` and the run’s IAM
roles and instance profiles in AWS.
