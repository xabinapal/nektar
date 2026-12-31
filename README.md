# Nektar

Nektar is a Kubernetes operator for AWS Transit Gateway Connect. It lets clients
on private networks reach Kubernetes Services by IP without a dedicated load
balancer for each Service.

Route client traffic to Transit Gateway. Select namespaces, Service labels
and address types in a cluster-wide gateway. Nektar manages the Connect
attachments, peers and GRE tunnels. Cilium advertises a route to each
selected cluster IP or load balancer ingress IP.

Transit Gateway can distribute flows across several gateway nodes. Separate
transit gateways can share those nodes and learn different sets of routes.

## Get started

- Follow the [Quick start](https://nektar.dvzr.io/docs/quick-start/) to install
  Nektar on EKS and establish BGP sessions.
- Check the [requirements](https://nektar.dvzr.io/docs/requirements/) for
  Cilium, EC2 and Transit Gateway.
- [Publish an existing Service](https://nektar.dvzr.io/docs/services/) and
  [verify connectivity](https://nektar.dvzr.io/docs/verify/) from your network.

For contributors, see [Build from source](https://nektar.dvzr.io/docs/development/)
and [Local tests](https://nektar.dvzr.io/docs/testing/).

## License

[Apache License 2.0](LICENSE)
