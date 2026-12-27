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

# Hash on transport ports so a single client can exercise both paths.
start nektar-router --network nektar --network name=nektar-clients,ip=203.0.113.2 \
    --sysctl net.ipv4.ip_forward=1 --sysctl net.ipv4.fib_multipath_hash_policy=1
start nektar-client --network nektar-clients --ip 203.0.113.3
docker exec nektar-router ip route flush default
docker exec nektar-client ip route replace default via 203.0.113.2
