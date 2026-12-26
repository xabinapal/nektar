#!/bin/sh
set -eu

export KUBECONFIG="$PWD/.local/kubeconfig"
export KIND_EXPERIMENTAL_PROVIDER=docker
export KIND_EXPERIMENTAL_DOCKER_NETWORK=nektar

run_kind() {
    go run sigs.k8s.io/kind@v0.33.0 "$@"
}

# Never adopt or tear down another checkout's cluster.
network=$(docker network ls --filter 'name=^nektar$' --format '{{.Name}}')
if [ -n "$network" ]; then
    owner=$(docker network inspect nektar -f '{{index .Labels "nektar.checkout"}}')
    [ "$owner" = "$PWD" ] || { echo "Docker network nektar belongs to another checkout" >&2; exit 1; }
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
        if ! docker container inspect nektar-control-plane >/dev/null 2>&1; then
            run_kind create cluster --name nektar --config dev/kind/cluster.yaml \
                --image kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed
        else
            run_kind export kubeconfig --name nektar
        fi
        gateway=$(docker inspect -f '{{.NetworkSettings.Networks.nektar.IPAddress}}' nektar-control-plane)
        helm upgrade --install cilium oci://quay.io/cilium/charts/cilium \
            --version 1.20.6 --namespace kube-system --values dev/cilium/values.yaml \
            --set k8sServiceHost="$gateway" --wait --timeout 5m
        kubectl wait --for=condition=Ready nodes --all --timeout=2m
        kubectl -n kube-system rollout status deployment/coredns --timeout=2m
        ;;
    status)
        [ -s "$KUBECONFIG" ] || { echo "Run make dev-up first" >&2; exit 1; }
        kubectl get nodes -o wide
        kubectl -n kube-system get pods -o wide
        ;;
    down)
        run_kind delete cluster --name nektar
        docker network rm nektar
        ;;
esac
