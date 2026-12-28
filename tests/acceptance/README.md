# AWS acceptance tests

**AWS charges for live labs until you remove them.** Use a dedicated test
account and one lab per account and Region. Run commands from the repository
root on macOS or Linux. The harness refuses to run in CI.

## Offline checks

Install Make, uv, Python 3.15 or later, Helm 4, kubectl, OpenSSL and GNU
coreutils. Run `make acceptance-check` for formatting checks, lint and tests
against local AWS service models. No AWS credentials are needed.

## Live runs

Follow the [AWS acceptance guide](https://nektar.dvzr.io/docs/aws-acceptance/)
for IAM permissions, network quotas, the test sequence and cleanup checks.
Install Git, jq and Docker with API 1.48 or later, Buildx and Linux amd64
support. Use the AWS CLI v2 to check your identity and to access EKS.

Use AWS credentials that stay valid through teardown. Set `AWS_REGION`,
`ACCEPTANCE_ACCOUNT` (12 digits) and `ACCEPTANCE_RUNNER_IP` (your public IPv4
address without a mask). Set `ACCEPTANCE_BOUNDARY` if you use an IAM permissions
boundary. Run `make acceptance-list` to check for an existing lab.

Choose `PLATFORM=kubeadm` or `PLATFORM=eks`. A full run **terminates and
replaces one worker** and attempts teardown on exit.

```sh
make acceptance PLATFORM=kubeadm
```

For an interactive lab, run these commands as needed.

```sh
make acceptance-up PLATFORM=eks
make acceptance-status
make acceptance-test
make acceptance-deploy  # Rebuild and install local changes.
make acceptance-renew   # Refresh the Controller's one-hour AWS session.
```

## Cleanup

Run `make acceptance-down` after interactive use, even if a test fails.

After either run, expect `make acceptance-list` to print nothing. If cleanup
fails, check `.local/acceptance/<run-id>/events.jsonl`. Refresh expired AWS
credentials and repeat `make acceptance-down` if the lab remains.
