start_bgp initial
wait_for sessions 3
wait_for coverage 1 3
initial_routes() {
    router birdc show route count | grep -q '^2 of 2 routes for 1 networks '
}
wait_for initial_routes
# Persist the enabled session across routing-table reconfiguration.
router sed -i '/protocol bgp peer1_3 /s/ disabled;//' /etc/bird.conf
router birdc configure

# Check the full BGP table before BIRD's kernel export filter can hide a leak.
advertised() {
    sessions "$1" || return 1
    router birdc show route count | grep -q "^$1 of $1 routes for 1 networks " || return 1
    if [ "$1" -eq 2 ]; then
        router ip -j route show exact "$vip/32" | jq -e '
            length == 1 and .[0].protocol == "bird" and
            .[0].dev == "gre2" and .[0].gateway == "169.254.100.9"
        ' >/dev/null
    else
        ecmp
    fi
}

withdrawn() {
    router birdc show route count | grep -q '^0 of 0 routes ' &&
        router ip -j route show exact "$vip/32" | jq -e 'length == 0' >/dev/null
}

wait_for advertised 4
wait_for coverage 2 4
isolation 2
wait_for advertised 4
traffic 2

trap 'router birdc enable peer1_2; router birdc enable peer1_3' EXIT
router birdc disable peer1_2
wait_for advertised 3
wait_for coverage 2 3
traffic 2
router birdc disable peer1_3
wait_for advertised 2
wait_for coverage 1 2
traffic 1
router birdc enable peer1_2
router birdc enable peer1_3
trap - EXIT
wait_for advertised 4

# A foreign object at the expected name must never be adopted or deleted.
ad=$(kubectl get ciliumbgpadvertisement -o jsonpath='{.items[0].metadata.name}')
# The Service keeps its allocated VIP when it loses the advertisement label.
trap 'kubectl label service echo expose=nektar --overwrite' EXIT
kubectl label service echo expose-
wait_for withdrawn
sessions 4
[ "$(kubectl get service echo -o jsonpath='{.status.loadBalancer.ingress[0].ip}')" = "$vip" ]
kubectl wait --for=delete ciliumbgpadvertisement --all --timeout=60s
jq -cn --arg name "$ad" '{apiVersion:"cilium.io/v2",kind:"CiliumBGPAdvertisement",
    metadata:{name:$name},spec:{advertisements:[]}}' | kubectl create -f -
kubectl label service echo expose=nektar
trap - EXIT
kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=BGPConflict nektargateway/lab --timeout=60s
kubectl get "ciliumbgpadvertisement/$ad" -o json | jq -e '
    .spec.advertisements == [] and .metadata.ownerReferences == null' >/dev/null
kubectl delete "ciliumbgpadvertisement/$ad"
wait_for advertised 4
traffic 2
