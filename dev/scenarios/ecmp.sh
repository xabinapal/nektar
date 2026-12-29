start_bgp initial
wait_for sessions 3
wait_for coverage 1 3
(paths=2; wait_for prefixes "$vip")
# Persist the enabled session across routing-table reconfiguration.
router sed -i "/protocol bgp $peer_two /s/ disabled;//" /etc/bird.conf
router birdc configure

advertised() (
    sessions "$1" && paths=$1 prefixes "$vip"
)

wait_for advertised 4
wait_for coverage 2 4
isolation 2 : echo "$vip"
wait_for advertised 4
traffic 2

trap 'router birdc enable "$peer_one"; router birdc enable "$peer_two"' EXIT
router birdc disable "$peer_one"
wait_for advertised 3
wait_for coverage 2 3
traffic 2
router birdc disable "$peer_two"
wait_for advertised 2
wait_for coverage 1 2
traffic 1
router birdc enable "$peer_one"
router birdc enable "$peer_two"
trap - EXIT
wait_for advertised 4

# A foreign object at the expected name must never be adopted or deleted.
ad=$(kubectl get ciliumbgpadvertisement -o jsonpath='{.items[0].metadata.name}')
# The Service keeps its allocated VIP when it loses the advertisement label.
trap 'kubectl label service echo expose=nektar --overwrite' EXIT
kubectl label service echo expose-
wait_for prefixes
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
