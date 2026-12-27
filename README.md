# Nektar

Nektar is a Kubernetes operator in development for AWS Transit Gateway
Connect. It uses Cilium BGP to advertise the same Service IP from multiple
gateway nodes for equal-cost multipath routing (ECMP).

Supply the existing transit gateway and its same-account VPC attachment in
[spec.aws](dev/scenarios/gateway.yaml). The Controller creates and removes
the Connect attachments and peers. It leaves the transport and external
attachments alone. Only the Controller needs AWS access via the standard
SDK credential chain.

Both workloads use the host network and cluster DNS. The Controller reaches
the EC2 API through the node's network. Use a dedicated workload identity
for it. Only the Agent needs `NET_ADMIN`. Reserve TCP 9082 for Controller
health probes and 9081 for Agent probes. Each Controller replica needs a
separate schedulable node. The chart defaults to two replicas.

Each peer uses one /29. Omit `insidePool` to allocate from `169.254.0.0/16`.
The Controller skips AWS exclusions, discovered peers across the TGW and
local leases. It retries confirmed subnet collisions. For exclusive ranges,
set a disjoint pool per cluster.

Omit `routeTables` to keep AWS routing. Each Connect attachment needs an
association and at least one propagation. To manage these relationships,
set `routeTables.association` to the existing table for return traffic and
`routeTables.propagation` to the exact list of tables that should learn
Service routes. The Controller verifies every table on the TGW and repairs
drift on its own attachments. Check `status.attachments` for observed IDs.
AWS settings and the local BGP ASN are immutable. Create a replacement Gateway
to change them.

Allow `ec2:DescribeTransitGatewayAttachments` and
`ec2:GetTransitGatewayAttachmentPropagations` for observation. Explicit
routing also needs `ec2:DescribeTransitGatewayRouteTables`,
`ec2:AssociateTransitGatewayRouteTable`, `ec2:DisassociateTransitGatewayRouteTable`,
`ec2:EnableTransitGatewayRouteTablePropagation` and
`ec2:DisableTransitGatewayRouteTablePropagation`.

Label candidate nodes with `nektar.dvzr.io/gateway-candidate=true` (the
chart's `agent.nodeSelector`). The Gateway's `spec.placement.nodeSelector`
narrows that pool. For specific hosts, use a `kubernetes.io/hostname`
`In` expression with their names.

- `mode: Fixed` selects `replicas` Ready nodes (default three, minimum two).
  It prioritizes reaching each Local Service, then a second path per
  Service, zone spread and keeping existing peers. Ties are stable per
  Gateway. The search is bounded for large node pools. A move of a healthy
  fixed set must stay preferred for 30 seconds before replacing peers.
  Allow one spare /29 for rolling replacement. The Controller can create
  another Connect attachment if all peer slots are occupied. A committed
  drain finishes even if the original placement is requested again.
- `mode: All` selects all matching Ready nodes. Omit `replicas`. Prefer
  this for Local Services whose endpoints move frequently.

Use distinct node pools for separate Gateways. Fixed placement skips nodes
reserved by another Gateway. All placement waits if a matching node is taken.

Four peers fit on one Connect attachment. Ten eligible nodes with four
replicas use one attachment. Selecting all ten creates three attachments,
with peers distributed 4/3/3 on a fresh Gateway. A /25 contains sixteen /29s.
Removing nodes from the selector withdraws their advertisements immediately.
Switching directly between disjoint pools can interrupt traffic. For a planned
move, include both pools and temporarily raise replicas to cover the union.
Allow enough peer slots and subnets, verify the new routes and traffic, then
narrow the selector and reduce replicas together. Wait for old Tunnels to
disappear before removing the Agent label.

Size the client path for GRE. In the Kind lab, a 1,500-byte underlay
carries 1,476-byte IPv4 packets through GRE. A fresh client advertising
MSS 1,460 can stall on a large reply from a remote backend. The lab router
clamps TCP MSS on SYNs entering GRE to the path MTU (MSS 1,436 here).
Verify the effective MTU, ICMP feedback and large responses on your own
network. Nektar does not change host firewall rules.

For Cilium upgrades, replace the Cilium Pod on one gateway node at a time.
Pod readiness can precede route recovery. Verify both BGP sessions on the
upgraded gateway, the expected next hops on the external router and a real
Service response through each path. ECMP changes can reset established
connections even when new requests succeed.

## Recovery

Cordon keeps an existing gateway in service and prevents new placements.
An unready gateway loses publication. After 30 seconds of observed
unavailability, Fixed placement can restore capacity on spare candidates.
All placement uses the remaining eligible nodes. Check
`status.unavailableNodes`. The original peer, slot and /29 stay reserved
until cleanup completes. Allow spare capacity for concurrent failures.
The Agent refreshes Tunnel `status.lastChecked` every 30 seconds. The
Controller withdraws stale observations after 90 seconds on reconciliation.
A stalled Agent on a Ready node also enters the replacement grace period.
While placement is blocked, verified surviving peers can resume publication
even when too few nodes remain to provision a new Gateway.

Older Agents without a heartbeat rely on node and host conditions. For a
first upgrade, roll the Controller before the Agents. To roll back across
the heartbeat change, **roll back the Controller first**, confirm the old
leader is active, then roll back the Agents. Keep the current CRDs. An old
Agent cannot refresh a stored heartbeat, so rolling it back alone can
withdraw working paths. When upgrading again after rollback, restore the
Agents and verify fresh `lastChecked` values before the Controller.

Check the `AssignmentsResolved` reason before intervening. Denials,
throttling and quota failures appear as `AWSAccessDenied`, `AWSRateLimited`
and `CapacityBlocked`. Prefer restoring permissions or adding capacity.
For exceptional recovery, inspect the cluster-scoped NektarAddressLease,
including its node UID, Gateway, peer ID and subnet. Both overrides require
the current **lease UID** as the annotation value.

- For `DisruptionRequired`, annotating the named lease with
  `nektar.dvzr.io/allow-disruption` allows its normal drain before a
  successor is ready. This can interrupt traffic.
- Only after fencing a permanently lost machine, annotate its lease with
  `nektar.dvzr.io/abandon-node` to skip route and host confirmation.
  The original Node must be gone or have a different UID. Verify the old
  host cannot forward traffic again. The Controller still checks ownership
  and confirms peer removal before freeing the subnet.

The active Controller exposes EC2 operation counts, assignment recovery
time, blocked Gateways and minimum configured paths on loopback port 8080
at `/metrics`. Use a Pod port-forward to inspect them.

## Service publication

Use Cilium with native routing, kube-proxy replacement, the BGP control
plane and status reporting. Include `nkt+` alongside existing Cilium
devices. The tested Cilium 1.20.6 profile uses TCX. The Agent checks both
link pins under `/sys/fs/bpf/cilium/devices` through a read-only mount.
Enable Cilium agent metrics (`prometheus.enabled=true`) and allow the
Controller to read `/metrics` on TCP 9962 at each gateway's internal IP.
No Prometheus server is required.

Publication waits for verified attachment routing. If a mismatch is observed,
the Controller withdraws advertisements on the affected attachment until
routing matches again. All Services on one Gateway share a routing policy.
Use separate Gateways for different audiences.

Set `spec.services.selector.matchLabels` to opt in LoadBalancer Services
in the Gateway namespace. The Gateway example selects `expose: nektar`.
Leave `services` unset to keep BGP sessions without publishing Services.
Nektar uses allocated IPv4 VIPs and requires a ready IPv4 endpoint.
With `externalTrafficPolicy: Local`, only gateways with a ready local
endpoint can publish. Nektar never expands the node selector to find one.

Both neighbors must establish before a peer starts advertising. One
surviving session can maintain an existing path. Check `status.services`
for eligible nodes, configured paths and uncovered Services. Two sessions
on one node count as one path. `status.bgp` compares Cilium's reported
IPv4 counts with expectations. Counts can lag and cannot identify prefixes.
Verify installed routes and traffic from the client network.

Before retiring a working path, the Controller checks live IPv4 route
counts on the replacements. After withdrawing a published path it requires
zero routes on both neighbors before removing the BGP instance.
`WaitingForRoutes` holds the drain while counts disagree, the endpoint
is unreachable or a session is down. Restore both sessions and metrics
access to resume. Revoking a Service still takes effect when placement
or capacity blocks provisioning.

The Linux Agent runs as UID 0 with only `NET_ADMIN`. It reconciles keyless GRE
links and explicit return networks in the main routing table (protocol 197).
The Agent reports the effective IPv4 reverse-path filter in `status.rpFilter`
and flags strict mode when a checked reverse route uses the wrong device.
It never changes these settings. If creation stops before the ownership alias
is saved, verify the unmarked link against the assignment and other node users.
Remove it manually only after confirming provenance. The Agent refuses to adopt it.

Return networks must be disjoint and exclude gateway node addresses,
the inside pool and Transit Gateway CIDR blocks.
On Gateway deletion, the Controller removes advertisements and waits for
Cilium to release each BGP instance before requesting host cleanup. It then
deletes peers, releases reservations and removes empty attachments. Conflicting
ownership or unconfirmed AWS writes can block cleanup. Keep the operator
running until deletion finishes.

## Development

Run `make bootstrap` and `make verify` with Go 1.27.5. On Linux, the race
detector requires cgo and a C compiler. Integration tests download a local
API server and etcd. Run `make generate` after API changes to regenerate
deep copies and the chart CRDs. Both binaries support `--version`.

Run `make -C simulator verify` for the development-only EC2 Query simulator.

## Releases

Run `make release-image-check` and `make chart` to rehearse packaging locally.
Release Please manages two release PRs. Application tags (`vX.Y.Z`) publish
the Controller and Agent together. Chart tags (`chart-vX.Y.Z`) publish
`oci://ghcr.io/dvzrio/charts/nektar`. Review and set `appVersion` manually
when the chart is ready to target a different application release.

## Local environment

Run `make dev-down` before rebuilding an existing lab so images, CRDs and node
counts are fresh. Run `make dev-up` to start a two-node Kind cluster with Cilium and install
the Nektar chart. This requires Docker with Linux GRE and BPF support,
kubectl, Helm 4, jq and several GiB for images and Go build caches.
Go runs the pinned Kind version. The cluster uses `.local/kubeconfig`.
Use `make dev-status` to inspect the lab and `make dev-down` to remove it.

Keep `203.0.113.0/24` available for the external client network. Run
`make test-kind` to provision a Gateway against the local EC2 simulator,
exercise lost responses, failover and host drift, and verify safe cleanup.
The lab configures the external router from the simulator inventory.
It checks TCP and UDP from four isolated Linux routing tables and exercises
a competing /29 reservation. The ten-node run also changes propagation on
one attachment under continuous traffic.
The Controller manages Cilium BGP and Service publication.

The test checks TCP and UDP flows to one VIP over both GRE paths, session
loss, route withdrawal and recovery. No AWS credentials are needed. To reset
an interrupted test, run `make dev-down` followed by `make dev-up`.

For the larger test, start with `make dev-up KIND_NODES=10` on a clean lab,
then run `make test-kind`. It also checks fixed and all-node placement,
named hosts, and `externalTrafficPolicy: Local`. Cilium should advertise
the VIP only on gateways with a ready local backend. The test moves all
backends off the initial gateways and keeps TCP and UDP requests running
against a second Service during replacement and a mid-drain rollback.
It also checks five disjoint Services competing for four gateways. The lab uses three
synthetic zone labels and needs enough Docker memory and disk for ten
copies of the node and Cilium images.

On the disposable ten-node lab, run `make test-reliability` separately.
It pauses workers and the API server, stops an Agent on a Ready node,
replaces a Node, restarts Cilium and injects EC2 failures. It checks fresh
TCP, persistent TCP and UDP traffic continuously, requires ten consecutive
responses per allowed flow after recovery and verifies the excluded tables.
It reports client-side HTTP payload throughput and latency.
Set `SOAK_SECONDS` to extend the leader restart
test. For skew and rollback, preload compatible `nektar-controller` and
`nektar-agent` images on every node and set `PREVIOUS_TAG` to their tag.
Keep the current CRDs installed. Run `go test ./internal/controller
-bench BenchmarkLocalPlacement -benchmem` to measure endpoint processing
and placement at 10, 100 and 1,000 Services.

## Local AWS acceptance

Run `make acceptance-check` for offline validation. See the
[AWS acceptance guide](tests/acceptance/) before starting a billable
kubeadm or EKS run.

[Apache License 2.0](LICENSE)
