# Nektar

Nektar is a Kubernetes operator in development for AWS Transit Gateway
Connect. Its goal is to use Cilium BGP to advertise the same Service IP
from multiple gateway nodes for equal-cost multipath routing (ECMP).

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
  Existing peers stay in place. New choices favor less populated zones
  and use a stable per-Gateway tie break.
- `mode: All` selects all matching Ready nodes. Omit `replicas`.

Use distinct node pools for separate Gateways. Fixed placement skips nodes
reserved by another Gateway. All placement waits if a matching node is taken.

Four peers fit on one Connect attachment. Ten eligible nodes with four
replicas use one attachment. Selecting all ten creates three attachments,
with peers distributed 4/3/3 on a fresh Gateway. A /25 contains sixteen /29s.
To retire a node, narrow the Gateway selector and wait for its Tunnel to
disappear before removing the Agent label.

The Linux Agent runs as UID 0 with only `NET_ADMIN`. It reconciles keyless GRE
links and explicit return networks in the main routing table (protocol 197).
The Agent reports the effective IPv4 reverse-path filter in `status.rpFilter`
and flags strict mode when a checked reverse route uses the wrong device.
It never changes these settings. If creation stops before the ownership alias
is saved, verify the unmarked link against the assignment and other node users.
Remove it manually only after confirming provenance. The Agent refuses to adopt it.

On Gateway deletion, the Controller waits for host cleanup before deleting
peers, releasing reservations and removing empty Connect attachments. Conflicting
ownership or unconfirmed AWS writes can block cleanup. Keep the operator
running until deletion finishes.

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
The lab configures the external router and Cilium BGP. Service publication
is still a test fixture.

The test checks TCP and UDP flows to one VIP over both GRE paths, session
loss, route withdrawal and recovery. No AWS credentials are needed. To reset
an interrupted test, run `make dev-down` followed by `make dev-up`.

For the larger test, start with `make dev-up KIND_NODES=10` on a clean lab,
then run `make test-kind`. It also checks fixed and all-node placement,
named hosts, and `externalTrafficPolicy: Local`. Cilium should advertise
the VIP only on gateways with a ready local backend. The test uses three
synthetic zone labels and needs enough Docker memory and disk for ten
copies of the node and Cilium images.

[Apache License 2.0](LICENSE)
