# Nektar

Nektar is a Kubernetes operator for AWS Transit Gateway Connect. It lets clients
on private networks reach Kubernetes Services by IP without a dedicated load
balancer for each Service.

Route a block of Service IPs to Transit Gateway from each client VPC. Nektar
manages the Connect attachments, peers and GRE tunnels. Each cluster-wide
gateway selects namespaces, Service labels and address types. Cilium advertises
the selected cluster IPs or load balancer ingress IPs. Transit Gateway
can then distribute new connections across the gateway nodes using equal-cost
multipath routing (ECMP).

## Get started

- Follow the [Quick start](https://nektar.dvzr.io/docs/quick-start/) to send
  TCP and UDP traffic through a local kind cluster without an AWS account.
- Check the [AWS requirements](https://nektar.dvzr.io/docs/requirements/)
  before you install Nektar.
- Use the [documentation](https://nektar.dvzr.io/docs/) to configure a gateway,
  publish Services and verify connectivity.

## Development

Install Make and the Go version in [go.mod](go.mod). On Linux, install a C
compiler and enable cgo for the race detector. Run these commands from the
repository root.

```sh
make bootstrap
make verify
```

See [Build from source](https://nektar.dvzr.io/docs/development/) for the
Controller, Agent and simulator checks. Run `make -C website dev` to preview
the [website](website/).

## License

[Apache License 2.0](LICENSE)
