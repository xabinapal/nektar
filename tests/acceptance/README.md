# Local AWS acceptance

Run `make acceptance-check` for offline formatting, lint and tests. Install
uv, Python 3.15 or newer, Helm, kubectl, OpenSSL and GNU coreutils. The tests
use local AWS service models and reject unexpected AWS requests.

Live runs cost money. Run them from a local macOS or Linux checkout only.
No GitHub workflow operates this environment. The harness refuses to start
when `CI` or `GITHUB_ACTIONS` is set. Use a dedicated test account with a
budget, two availability zones, available TGW and VPC quotas and Kubernetes
1.36 support. Install Docker with API 1.48 or newer, Buildx and Linux amd64
execution, Git, jq and the AWS CLI v2 for EKS.

## Account access

Use AWS credentials valid through teardown. Supply the following variables.

| Variable | Purpose |
| --- | --- |
| `ACCEPTANCE_ACCOUNT` | Explicit 12-digit account ID checked against STS |
| `AWS_REGION` | Commercial AWS region for this run |
| `ACCEPTANCE_RUNNER_IP` | Your public IPv4 address without a mask. API ingress is restricted to this /32 |
| `ACCEPTANCE_BOUNDARY` | Optional IAM permissions boundary policy ARN applied to every run role |

The harness creates, tags and removes its own IAM roles and instance profiles.
The client uses Systems Manager. Nodes also need ENI permissions for Cilium.
EKS adds a cluster role and worker permissions for EKS and ECR. Only the
controller receives temporary Connect credentials through a Kubernetes Secret.
Protect SSM Run Command history because kubeadm uses a temporary join token.

Grant the caller lifecycle and tagging permissions for test VPCs, subnets,
routes, internet gateways, security group ingress, EC2 instances and volumes,
TGWs, attachments and TGW route tables. Include EC2 Describe operations,
TGW route search, SSM public AMI parameter reads, instance discovery, Run
Command, invocation reads and `ssm:CancelCommand` for interrupted probes.
EKS runs also manage launch templates, clusters, managed node groups and
CoreDNS. Recovery needs permission to inspect and delete owned Connect
peers and attachments after cluster loss, and to delete detached Cilium
network interfaces tagged for the run in its node VPC.

Scope IAM creation, tagging, reads, policy management, profile membership
and deletion to `nektar-*` test resources. Limit managed policy attachment
to the [policies used by the harness](iam.py). Enforce a permissions boundary
in the caller policy with `iam:PermissionsBoundary` and supply the matching
`ACCEPTANCE_BOUNDARY` when delegating role creation. The caller should only
pass the client and node roles to EC2 and the cluster role to EKS. Allow
`sts:AssumeRole` on the test controller role. The account administrator
owns these guardrails.

## Run

```sh
make acceptance PLATFORM=kubeadm
make acceptance PLATFORM=eks
```

Choose one platform per run. Each command builds and checks both images
before provisioning, installs the packaged chart, runs the scenarios and
attempts teardown even on failure. The worker VPC spans two zones and a
separate VPC hosts the external client. The host-networked Controller uses
the worker's public IPv4 path to reach the EC2 API.
There is no SSH ingress or NAT gateway. kubeadm runs on three Ubuntu 24.04
instances. EKS uses two managed AL2023 workers. Cilium 1.20.6 provides
native ENI routing, Service handling and BGP. Each lab uses its run ID as
the Cilium cluster name and scopes ENI garbage collection to its own tags.
On kubeadm nodes, cloud-init configures networking only at first boot,
leaving newly attached ENIs to Cilium. Both platforms check permission to
watch Deployments in `kube-system` before installing Cilium.

A short-lived Pod on each worker receives the local image archive over
`kubectl exec -i`. It can write one temporary host file. The harness verifies
the checksum, deletes the Pod and uses SSM to verify the file again, import
it into containerd and remove it. Both workloads use `imagePullPolicy: Never`.

The test publishes one Service through two Connect peers. It checks AWS
ownership, BGP sessions, the VIP and return routes, and the absence of a
route to the VIP in the excluded table. The client stays on the allowed
table. Captures on both workers verify TCP and UDP replies over GRE.

Continuous traffic runs through failover. Losing one BGP session must leave
both paths usable. Once AWS and Cilium report both sessions down on one peer,
the test waits five minutes and checks that only the surviving path carries
new flows. It waits another five minutes after the sessions recover and
checks that both paths carry traffic again.

To test an upgrade with `make acceptance`, set `PREVIOUS_TAG` to a local
amd64 image tag shared by `nektar-controller` and `nektar-agent`. Both images
must be compatible with the current chart.
Docker checks the target platform during export before provisioning.
The suite checks connectivity on that version, then upgrades to the checkout
before testing failover. The harness removes its temporary Docker tags
after export and preserves the supplied tags.

The full run also **terminates and replaces one worker**. It
keeps the echo endpoint on the survivor, confirms instance termination
before approving cleanup of the lost lease, imports images onto the new
worker and verifies forwarding over both paths again.

## Interactive runs and recovery

```sh
make acceptance-up PLATFORM=kubeadm
make acceptance-status
make acceptance-test
make acceptance-deploy
make acceptance-down
```

`acceptance-test` checks TGW routes, forwarding and failover on the installed
version. It does not rebuild images, roll workloads or replace a worker.
Use `acceptance-deploy` to build and install changes, then repeat the test.
Always run `acceptance-down` after interactive use, including failed tests.

The controller uses a one-hour AWS session. If the session is near expiry
or has expired, run `make acceptance-renew` from the original AWS identity
before the next test, deployment or teardown. This assumes the same role,
updates the controller Secret and waits for the controller rollout. It
leaves the agents, images and network in place. Your shell's AWS credentials
must still be valid. The kubeadm client certificate lasts one day.

Use one lab per AWS account and region. Run `make acceptance-list` to see
the current lab and `make acceptance-down` to remove it at any time,
even after losing local state. Tear it down before switching platforms.
**Interactive labs keep incurring charges until you tear them down.**

Check `.local/acceptance/<id>/events.jsonl` for image IDs, checksums, node
versions, route and session observations, traffic results and cleanup.
If cluster bootstrap fails, the harness tries to record nodes, system Pods,
warning events and each reachable node's network state before teardown.
Read those snapshots with `jq -r '.output // empty' .local/acceptance/<id>/events.jsonl`.
Keep the kubeconfig and keys private. Investigate every cleanup failure.
The harness keeps the gateway for discovery while cloud cleanup is incomplete.
An operator finalizer failure still fails the test after fallback cleanup.
