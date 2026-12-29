# AWS acceptance tests

A live run creates billable resources. Use a dedicated test account and one
lab per account and Region. Run the commands from the repository root on
macOS or Linux. The harness refuses to provision resources in CI.

## Offline checks

Install Make, uv, Python 3.15 or later and awk. Run `make acceptance-check`
for formatting, lint and offline tests of resource ownership, interrupted
cleanup, IAM permissions, routes, BGP sessions and GRE packet evidence.
These checks do not need AWS credentials.

## Resources and permissions

Both gateways use one cluster and the same two gateway workers. Each worker
runs one GRE tunnel to each Transit Gateway. The node VPC is `10.10.0.0/16`.

| Side | Client VPC | Transit Gateway outer block | Service addresses |
| --- | --- | --- | --- |
| A | `10.20.0.0/16` | `10.30.0.0/24` | Cluster IP and `10.250.0.10` |
| B | `10.40.0.0/16` | `10.50.0.0/24` | Cluster IP only |

Allow for three VPCs, four subnets in two Availability Zones, three internet
gateways, two Transit Gateways, four VPC attachments and six Transit Gateway
route tables. Nektar creates two Connect attachments and four peers. Each
client VPC routes both test addresses to its own Transit Gateway as individual
`/32` routes. This lets the test detect a leak of the ingress address to B.

Budget for [Transit Gateway](https://aws.amazon.com/transit-gateway/pricing/),
EC2 instances, EBS volumes, public IPv4 addresses and data transfer. Both
platforms use two workers and two clients. The kubeadm lab also uses an EC2
control plane. The EKS lab uses a [managed cluster](https://aws.amazon.com/eks/pricing/)
and one managed node group. Resources remain until you remove them.

The runner needs permission to create, tag, inspect and remove these resources,
manage security groups and routes, read the Ubuntu AMI parameter, and run and
cancel Systems Manager commands. It needs to create and remove lab IAM roles,
policies and instance profiles, pass the roles to EC2 or EKS and assume the
Controller role. EKS also requires launch template, cluster, node group and
CoreDNS add-on permissions. Allow creation of service-linked roles if the
account needs them. Use [iam.py](iam.py) to review the role policies. The
Controller reads subnet and network interface details to check both transports.
It can create Connect attachments on the two node transports and change routing
on the selected return and allowed tables.

## Live runs

Install Git, Helm 4, jq, kubectl and Docker with API 1.48 or later, Buildx and
Linux amd64 support. Install OpenSSL for kubeadm. Use the AWS CLI v2 to
verify the caller and to access EKS. The harness imports local images into
containerd on each worker.

Set AWS credentials, `AWS_REGION`, `ACCEPTANCE_ACCOUNT` (12 digits) and
`ACCEPTANCE_RUNNER_IP` (your public IPv4 address without a mask). Set
`ACCEPTANCE_BOUNDARY` if the account requires an IAM permissions boundary.
Check the account and Region before you start. If you assume a role, set a
fixed role session name. Use the same identity and session name for every
command, including renewal and teardown. The Controller role trusts the
runner's exact AWS user ID.

```sh
aws sts get-caller-identity
make acceptance-list
```

Choose `PLATFORM=kubeadm` or `PLATFORM=eks`. A full run **terminates and
replaces one worker**. Once both gateways regain two paths, the clients keep
sending traffic for five minutes before the next packet capture. The run then
removes gateway A while B serves traffic and attempts teardown on exit.

```sh
make acceptance PLATFORM=kubeadm
```

For an interactive lab, run these steps separately.

```sh
make acceptance-up PLATFORM=eks
make acceptance-status
make acceptance-test
make acceptance-deploy  # Rebuild and install local changes.
make acceptance-renew   # Refresh the Controller session manually.
make acceptance-down
```

`make acceptance-test` keeps both gateways and workers for another run.
Both `make acceptance` and `make acceptance-test` allow up to 30 minutes for
BGP sessions and routes to converge on both gateways. They then wait five
minutes for forwarding to settle before the first packet capture.

The tests check all six route tables and match TCP and UDP replies on the
expected devices. They disable one BGP session, then both sessions on one
A peer. They wait five minutes after peer withdrawal and again after
restoration. B must keep both paths and serve new and persistent connections
throughout the fault.

The terminal and `events.jsonl` show the current task. Each minute without
a change, an `in progress` entry shows the elapsed time in seconds. During
cleanup, check the EKS node group and cluster states, the remaining network
resource counts and the ID of each Transit Gateway being deleted.

During convergence, the log shows changes in gateway conditions, BGP
sessions and path counts. On timeout, it lists the Connect attachments,
peers and routes in each table. If a probe fails, the log keeps the GRE
counters from each capture that could be read.

Keep the runner credentials valid through teardown. The harness refreshes
the Controller's one-hour session between phases when necessary. This does
not renew your runner credentials. For kubeadm, the harness reissues the
local client certificate through the original control plane when less than
one hour remains. Keep the local key and kubeconfig until teardown succeeds.

## Cleanup

Run `make acceptance-down` after interactive use, even if a test fails. Keep
`.local/acceptance/<run-id>/` until cleanup succeeds. Its state file records
the gateway, attachment and peer identities used for recovery. If runner
credentials expire, refresh them and retry teardown from the same checkout.

If worker replacement stops after termination, cleanup stops the Controller
and saves its pending operations before it recovers Connect resources.
If finalization or ownership checks fail, cleanup keeps the cluster, node
transports and operator access for a retry. The clients can already be
gone. Resolve the unverified checks in `events.jsonl`, then run
`make acceptance-down` again. Resources can incur charges until removed.

Inspect `events.jsonl` for the finalizer result, cleanup errors and remaining
resources. In the VPC console check both gateway IDs, their attachments, peers
and tables. Use the `nektar.dvzr.io/run` tag to check VPCs, subnets, network
interfaces, internet gateways, EC2 instances, volumes and launch templates.
Check the EKS cluster and node group if applicable. Confirm the
`nektar-<run-id>-` roles and profiles are gone in IAM. Gateway A is removed
last. Confirm `make acceptance-list` prints nothing before starting another run.
