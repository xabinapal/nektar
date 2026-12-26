# Nektar

Nektar is a Kubernetes operator in development for AWS Transit Gateway
Connect. Its goal is to use Cilium BGP to advertise the same Service IP
from multiple gateway nodes for equal-cost multipath routing (ECMP).

The Controller matches a [Gateway](dev/scenarios/gateway.yaml) to existing
Connect peers and creates a Tunnel assignment per node. The Agent reports
observed GRE links and routes. Both use Kubernetes for state. Neither
changes AWS resources, host networking or Cilium configuration.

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

Run `make dev-up` to start a two-node Kind cluster with Cilium and install
the Nektar chart. This requires Docker with Linux GRE and BPF support,
kubectl, Helm 4, jq and several GiB for images and Go build caches.
Go runs the pinned Kind version. The cluster uses `.local/kubeconfig`.
Use `make dev-status` to inspect the lab and `make dev-down` to remove it.

The lab includes an echo Service, a router with a GRE tunnel to each node
and a client on a separate Docker network. Keep `203.0.113.0/24` available
for the client network. Run `make test-kind` to exercise Controller
failover, Agent restart, ownership and simulator outages. The simulator
serves only the two Connect describe operations with local test credentials.
The lab scripts set up the GRE links and Cilium BGP resources.

Each node advertises the same VIP to BIRD over two BGP sessions. The test
checks TCP and UDP flows on both paths, session loss, route withdrawal
and recovery. It runs locally without AWS.

[Apache License 2.0](LICENSE)
