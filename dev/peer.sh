#!/bin/sh
set -eu

image=nicolaka/netshoot:v0.14@sha256:7f08c4aff13ff61a35d30e30c5c1ea8396eac6ab4ce19fd02d5a4b3b5d0d09a2

start() {
    name=$1
    shift
    if [ -z "$(docker ps -q --filter "name=^/$name$" --filter "label=nektar.checkout=$PWD")" ]; then
        docker run -d --rm --name "$name" --label "nektar.checkout=$PWD" --cap-add NET_ADMIN \
            "$@" "$image" sleep infinity
    fi
}

# The transit gateway outer address lives on the router loopback.
# Reach it via the Docker underlay without routing clients through Docker.
suffix=$1
clients=$2
outer=$3
router=nektar-router$suffix
client=nektar-client$suffix
network=nektar-clients$suffix
docker network create --subnet "$clients.0/24" --label "nektar.checkout=$PWD" "$network"

# Hash on transport ports so a single client can exercise both paths.
start "$router" --network nektar --network "name=$network,ip=$clients.2" \
    --sysctl net.ipv4.ip_forward=1 --sysctl net.ipv4.fib_multipath_hash_policy=1
start "$client" --network "$network" --ip "$clients.3"
docker exec "$router" ip route flush default
docker exec "$router" ip addr add "$outer.10/32" dev lo
docker exec "$client" ip route replace default via "$clients.2"
via=$(docker inspect -f '{{.NetworkSettings.Networks.nektar.IPAddress}}' "$router")
for node in $(kubectl get nodes -o name); do
    docker exec "${node#node/}" ip route add "$outer.0/24" via "$via"
done
# A fresh client advertises the Ethernet MSS before it learns the GRE MTU.
# Bound replies from remote backends at this simulated network edge only.
docker exec "$router" sh -ec '
    set -- FORWARD -o gre+ -p tcp --tcp-flags SYN,RST SYN -j TCPMSS --clamp-mss-to-pmtu
    iptables -t mangle -C "$@" 2>/dev/null || iptables -t mangle -A "$@"
'
