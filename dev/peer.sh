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

underlay() {
    docker inspect -f '{{.NetworkSettings.Networks.nektar.IPAddress}}' "$1"
}

tunnel() {
    op=add
    if docker exec "$1" ip link show "$2" >/dev/null 2>&1; then op=change; fi
    docker exec "$1" ip tunnel "$op" "$2" mode gre local "$3" remote "$4"
    docker exec "$1" ip addr replace "$5/29" dev "$2"
    docker exec "$1" ip link set "$2" up
}

router=$(underlay nektar-router)
gateway() {
    node=$(underlay "$1")
    tunnel "$1" gre1 "$node" "$router" "$3"
    docker exec "$1" ip route replace 203.0.113.0/24 dev gre1
    tunnel nektar-router "$2" "$router" "$node" "$4"
    docker exec nektar-router ip addr replace "$5/29" dev "$2"
}

gateway nektar-control-plane gre1 169.254.100.1 169.254.100.2 169.254.100.3
gateway nektar-worker gre2 169.254.100.9 169.254.100.10 169.254.100.11

docker cp dev/bird.conf nektar-router:/etc/bird.conf
docker exec nektar-router sh -ec '
    bird -p
    if [ -S /run/bird.ctl ]; then birdc configure; else bird; fi
'
