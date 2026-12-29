#!/bin/sh
set -eu

export KUBECONFIG="$PWD/.local/kubeconfig"
export KIND_EXPERIMENTAL_PROVIDER=docker
export KIND_EXPERIMENTAL_DOCKER_NETWORK=nektar
vip=198.51.100.10

run_kind() {
    go run sigs.k8s.io/kind@v0.33.0 "$@"
}

side() {
    gw=$1
    suffix=
    client_net=203.0.113
    if [ "$gw" = partner ]; then
        suffix=-partner
        client_net=198.18.40
    fi
    edge=nektar-router$suffix
    client=nektar-client$suffix
}

side lab
router() {
    docker exec "$edge" "$@"
}

check_mtu() (
    tunnels=$(kubectl get nektartunnels -o json)
    probes=$(echo "$tunnels" | jq -er --argjson count "$1" '
        [.items[] | select(.metadata.name != "stale" and .status.mtu > 0)] |
        select(length==$count)[] | [.spec.gre.localAddress,.status.mtu] | @tsv')
    while read -r inside mtu; do
        docker exec "$client" ping -M do -s "$((mtu - 28))" -c 1 -W 2 "$inside" >/dev/null
        # Probe through any cached PMTU so a repeat run still gets the router's ICMP.
        reply=$(docker exec "$client" ping -M probe -s "$((mtu - 27))" -c 1 -W 2 "$inside" 2>&1 || true)
        echo "$reply" | grep -Fq "Frag needed and DF set (mtu = $mtu)"
        echo "Verified DF boundary at $mtu bytes via $inside"
    done <<EOF
$probes
EOF
)

check_tunnels() (
    check_mtu 2
    # Interface-bound probes work even before the router learns the VIP.
    for dev in $(echo "$active_peers" | jq -r '.[].Device'); do
        router curl -fsS --interface "if!$dev" --max-time 3 --retry 4 --retry-all-errors \
            "http://$vip:8080/hostname" | grep -Fxq echo
        printf hostname | docker exec -i "$edge" socat -t 2 - \
            "UDP4:$vip:8080,so-bindtodevice=$dev,readbytes=4" | grep -Fxq echo
    done
)

wait_for() {
    attempts=0
    until "$@"; do
        attempts=$((attempts + 1))
        [ "$attempts" -lt "${attempt_limit:-60}" ] || { echo "Timed out waiting for $*" >&2; exit 1; }
        sleep 1
    done
}

sessions() (
    protocols=$(router birdc show protocols) || return 1
    echo "$protocols" | awk -v want="$1" '
        $1=="Name" && $2=="Proto" { header=1 }
        $2=="BGP" && $6=="Established" { up++ }
        END { exit !(header && up+0==want) }'
)

if [ "$1" = up ] && ! [ "${KIND_NODES:-2}" -ge 2 ] 2>/dev/null; then
    echo "KIND_NODES must be an integer of at least two" >&2
    exit 1
fi

# Never adopt or tear down another checkout's cluster.
network=$(docker network ls --filter 'name=^nektar$' --format '{{.Name}}')
if [ -n "$network" ]; then
    owner=$(docker network inspect nektar -f '{{index .Labels "nektar.checkout"}}')
    [ "$owner" = "$PWD" ] || { echo "Docker network nektar belongs to another checkout" >&2; exit 1; }
    [ "$1" != up ] || { echo "Lab already exists. Run make dev-down before rebuilding it." >&2; exit 1; }
    # Kind selects by cluster label alone, including stopped nodes.
    bridge=$(docker network inspect nektar -f '{{.Id}}')
    nodes=$(docker ps -aq --filter label=io.x-k8s.kind.cluster=nektar)
    for node in $nodes; do
        attached=$(docker inspect -f '{{with .NetworkSettings.Networks.nektar}}{{.NetworkID}}{{end}}' "$node")
        [ -n "$bridge" ] && [ "$attached" = "$bridge" ] || {
            echo "Cannot verify Kind node $node on the checkout's network" >&2
            exit 1
        }
    done
else
    [ "$1" != down ] || exit 0
    [ "$1" = up ] || { echo "Run make dev-up first" >&2; exit 1; }
    nodes=$(docker ps -aq --filter label=io.x-k8s.kind.cluster=nektar)
    [ -z "$nodes" ] || { echo "Kind cluster nektar already exists" >&2; exit 1; }
    docker network create --label "nektar.checkout=$PWD" nektar
fi

case "$1" in
    up)
        mkdir -p .local
        awk -v nodes="${KIND_NODES:-2}" '{print} END {
            for (i=2; i<nodes; i++) print "  - role: worker"
        }' dev/kind/cluster.yaml | run_kind create cluster --name nektar --config - \
            --image kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed
        gateway=$(docker inspect -f '{{.NetworkSettings.Networks.nektar.IPAddress}}' nektar-control-plane)
        helm upgrade --install cilium oci://quay.io/cilium/charts/cilium \
            --version 1.20.6 --namespace kube-system --values dev/cilium/values.yaml \
            --set k8sServiceHost="$gateway" --wait --timeout 10m
        kubectl wait --for=condition=Ready nodes --all --timeout=2m
        kubectl -n kube-system rollout status deployment/coredns --timeout=2m
        sh dev/peer.sh "" 203.0.113 198.18.30
        kubectl apply -f dev/scenarios/echo.yaml
        kubectl wait --for=condition=Ready pod/echo --timeout=2m

        # Two host-networked Controller replicas need two schedulable nodes.
        if [ "${KIND_NODES:-2}" -eq 2 ]; then
            kubectl taint node nektar-control-plane node-role.kubernetes.io/control-plane:NoSchedule-
        fi
        platform="linux/$(docker version --format '{{.Server.Arch}}')"
        make image VERSION=dev IMAGE_PLATFORMS="$platform"
        make -C simulator image VERSION=dev IMAGE_PLATFORMS="$platform"
        run_kind load docker-image --name nektar nektar-controller:dev nektar-agent:dev nektar-tgw-simulator:dev
        kubectl label nodes --all nektar.dvzr.io/gateway-candidate=true --overwrite
        helm upgrade --install nektar charts/nektar --namespace nektar-system --create-namespace \
            --values dev/kind/values.yaml --wait --timeout 2m
        ;;
    status)
        [ -s "$KUBECONFIG" ] || { echo "Run make dev-up first" >&2; exit 1; }
        kubectl get nodes -o wide
        kubectl -n kube-system get pods -o wide
        kubectl get pod/echo service/echo-cluster -o wide
        kubectl -n nektar-system get pods,leases -o wide
        kubectl get nektargateways
        kubectl get ciliumbgpnodeconfigs,ciliumbgpadvertisements
        kubectl get nektartunnels,nektaraddressleases
        for name in lab partner; do
            side "$name"
            if ! docker ps -q --filter "name=^/$edge$" --filter "label=nektar.checkout=$PWD" | grep -q .; then continue; fi
            echo "$edge"
            router ip -br addr
            if router test -S /run/bird.ctl; then
                router birdc show protocols
                router birdc show route all
            fi
            router ip route
        done
        ;;
    test|reliability)
        . ./tests/e2e/operator.sh
        ;;
    down)
        for id in $(docker ps -q --filter 'name=^/nektar-(client|router)(-partner)?$' --filter "label=nektar.checkout=$PWD"); do
            docker rm -f "$id"
        done
        for id in $(docker network ls -q --filter 'name=^nektar-clients(-partner)?$' --filter "label=nektar.checkout=$PWD"); do
            docker network rm "$id"
        done
        if [ -n "$nodes" ]; then run_kind delete cluster --name nektar; fi
        docker network rm "$bridge"
        ;;
esac
