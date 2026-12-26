# Sourced by dev/cluster.sh with the isolated kubeconfig and wait_for.
system() {
    kubectl -n nektar-system "$@"
}

cleanup() {
    system delete nektargateway lab --ignore-not-found --timeout=45s
    kubectl delete nektartunnel stale --ignore-not-found
    system delete pod/connect service/connect --ignore-not-found
}

agent=system:serviceaccount:nektar-system:nektar-agent
controller=system:serviceaccount:nektar-system:nektar-controller
allowed() {
    kubectl auth can-i --all-namespaces --as "$@"
}
allowed "$agent" update nektartunnels --subresource=status
allowed "$controller" create nektartunnels
[ "$(allowed "$agent" update nektartunnels)" = no ]
[ "$(allowed "$agent" create nektartunnels)" = no ]
[ "$(allowed "$agent" get nektargateways)" = no ]
[ "$(allowed "$agent" get secrets)" = no ]
[ "$(allowed "$controller" update nektartunnels --subresource=status)" = no ]

cleanup
kubectl create -f dev/scenarios/gateway.yaml
system wait --for=condition=AssignmentsResolved=Unknown nektargateway/lab --timeout=45s
expect_empty() {
    output=$("$@") || return 1
    [ -z "$output" ]
}

expect_empty kubectl get nektartunnels -o name

fixture=$(kubectl get nodes -o json | jq -ce \
    --arg cluster "$(kubectl get namespace kube-system -o jsonpath='{.metadata.uid}')" \
    --arg gateway "$(kubectl -n nektar-system get nektargateway lab -o jsonpath='{.metadata.uid}')" \
    --arg router "$(docker inspect -f '{{.NetworkSettings.Networks.nektar.IPAddress}}' nektar-router)" -f dev/simulator/peers.jq)
start_simulator() {
    system run connect --image=nektar-tgw-simulator:dev --image-pull-policy=Never \
        --restart=Never --port=8080 --env="NEKTAR_FIXTURE=$fixture" "$@"
    system wait --for=condition=HostsObserved nektargateway/lab --timeout=60s
}

assignments() {
    kubectl get nektartunnels -o json | jq -ce '
        [.items[] | select(.metadata.name != "stale") |
            {uid: .metadata.uid, spec: .spec}] | sort_by(.uid)'
}

start_simulator --expose
kubectl get nektartunnels -o json | jq -e '
    (.items | length == 2) and
    ([.items[].spec.nodeRef.uid] | unique | length == 2) and
    ([.items[].spec.aws.connectPeerID] | unique | length == 2) and
    all(.items[];
        .status.nodeUID == .spec.nodeRef.uid and
        .status.observedGeneration == .metadata.generation and
        .status.assignmentGeneration == .spec.assignmentGeneration and
        .status.interface == "gre1" and .status.mtu > 0 and
        .status.routes == ["203.0.113.0/24"] and
        (.spec.gre.remoteAddresses | length == 2))
' >/dev/null
before=$(assignments)

# Same names, different UIDs. Neither Agent may report on this object,
# and the Controller must leave it alone on Gateway deletion.
kubectl get nektartunnels -o json | jq '
    .items[0] | {apiVersion,kind,metadata:{name:"stale"},spec} |
    .spec.nodeRef.uid = "previous-node" | .spec.gatewayRef.uid = "previous-gateway"
' | kubectl create -f -

leader() {
    system get lease controller.nektar.dvzr.io -o jsonpath='{.spec.holderIdentity}'
}
leader_pod() {
    # Host-networked controllers use the node hostname in their Lease identity.
    system get pods -l app.kubernetes.io/name=nektar-controller \
        --field-selector "spec.nodeName=${1%%_*}" -o jsonpath='{.items[0].metadata.name}'
}
changed_leader() {
    current=$(leader)
    [ -n "$current" ] && [ "$current" != "$previous" ]
}

previous=$(leader)
system delete pod "$(leader_pod "$previous")"
wait_for changed_leader
system rollout status deployment/nektar-controller --timeout=90s

# A new leader must re-read inventory, retain assignments while disconnected,
# and converge on the same objects once the endpoint comes back.
system delete pod connect
system wait --for=condition=AssignmentsResolved=Unknown nektargateway/lab --timeout=60s
[ "$(assignments)" = "$before" ]
start_simulator

system rollout restart daemonset/nektar-agent
system rollout status daemonset/nektar-agent --timeout=90s
worker=$(kubectl get nektartunnels --field-selector spec.nodeRef.name=nektar-worker -o json |
    jq -er '.items[] | select(.metadata.name != "stale") | .metadata.name')
mtu=$(docker exec nektar-worker ip -j link show dev gre1 | jq -er '.[0].mtu')
trap 'docker exec nektar-worker ip link set gre1 mtu "$mtu"' EXIT
docker exec nektar-worker ip link set gre1 mtu "$((mtu - 8))"
kubectl wait --for=jsonpath='{.status.mtu}'="$((mtu - 8))" "nektartunnel/$worker" --timeout=40s
docker exec nektar-worker ip link set gre1 mtu "$mtu"
trap - EXIT
kubectl wait --for=jsonpath='{.status.mtu}'="$mtu" "nektartunnel/$worker" --timeout=40s
[ "$(assignments)" = "$before" ]
expect_empty kubectl get nektartunnel stale -o jsonpath='{.status}'

system delete nektargateway lab --timeout=45s
[ "$(kubectl get nektartunnels -o name)" = nektartunnel.nektar.dvzr.io/stale ]
kubectl create -f dev/scenarios/gateway.yaml
system wait --for=condition=AssignmentsResolved=Unknown nektargateway/lab --timeout=45s
[ "$(kubectl get nektartunnels -o name)" = nektartunnel.nektar.dvzr.io/stale ]
cleanup
echo "Verified leader failover, agent restart, inventory loss and owner isolation"
