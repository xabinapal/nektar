# Ten-node Kind scenario. Spread candidates over three synthetic zones.
i=0
for node in $nodes; do
    kubectl label node "$node" "topology.kubernetes.io/zone=zone-$((i % 3))" --overwrite
    i=$((i + 1))
done

# One backend per node, including non-gateways. Change endpoint eligibility
# independently of placement. Only the Controller manages publication.
kubectl get pod echo -o json | jq '
    {apiVersion:"apps/v1", kind:"DaemonSet", metadata:{name:"local"},
     spec:{selector:{matchLabels:{app:"local"}}, template:{
        metadata:{labels:{app:"local",receive:"yes"}},
        spec:{containers:.spec.containers,automountServiceAccountToken:false,tolerations:[{operator:"Exists"}]}}}}
' | kubectl create -f -
kubectl rollout status daemonset/local --timeout=3m
kubectl patch service echo --type=merge -p '{"spec":{"externalTrafficPolicy":"Local","selector":{"app":"local","receive":"yes"}}}'

converged() {
    kubectl get nektargateway lab -o json | jq -e --argjson count "$1" '
        .status.observedGeneration == .metadata.generation and
        .status.desired == $count and .status.observed == $count and
        any(.status.conditions[]; .type == "HostsObserved" and .status == "True")
    ' >/dev/null
}

local_paths() {
    router birdc show route count | grep -q "^$(($1 * 2)) of $(($1 * 2)) routes for 1 networks " &&
        router ip -j route show exact "$vip/32" | jq -e --argjson count "$1" '
            length == 1 and .[0].protocol == "bird" and
            (.[0].nexthops | length == $count and all(.[]; .weight == 1))
        ' >/dev/null
}

test_local() {
    if [ -n "$active_peers" ]; then sync_bgp; else start_bgp; fi
    wait_for local_paths "$1"
    wait_for coverage "$1" "$(($1 * 2))"
    gateways=$(kubectl get nektartunnels -o json | jq '[.items[].spec.nodeRef.name]')
    backends=$(kubectl get pods -l app=local -o json | jq -r --argjson nodes "$gateways" '
        .items[] | select(.spec.nodeName | IN($nodes[])) | .metadata.name' | sort)
    # Check that flows reach every selected node and preserve client identity.
    reached=$(docker exec nektar-client sh -ec '
        for i in $(seq 1 128); do
            curl -fsS --max-time 2 "http://$1:8080/hostname"
            echo
        done
    ' sh "$vip")
    [ "$(echo "$reached" | sort -u)" = "$backends" ]
    docker exec nektar-client curl -fsS --max-time 2 "http://$vip:8080/clientip" | grep -q '^203\.0\.113\.3:'
    echo "Local reached all $1 gateway backends with the original client address"

    kubectl label pod "$(echo "$backends" | head -1)" receive-
    wait_for local_paths "$(($1 - 1))"
    kubectl label pod $backends receive- >/dev/null
    wait_for withdrawn
    sessions "$(($1 * 2))"
    kubectl label pod $backends receive=yes >/dev/null
    wait_for local_paths "$1"
}

echo "$gateway" | jq '.spec.placement.replicas=4' | kubectl create -f -
wait_for converged 4
inventory | jq -e '(.Attachments | length == 1) and (.Peers | length == 4)' >/dev/null
fixed=$(assignments)
kubectl get nodes -o json | jq -e --argjson fixed "$fixed" '
    [.items[] | select(.metadata.uid | IN($fixed[].spec.nodeRef.uid)) |
        .metadata.labels["topology.kubernetes.io/zone"]] | unique | length == 3
' >/dev/null
test_local 4
[ "$(assignments)" = "$fixed" ]

# Keep a Cluster VIP busy during a Local placement change. The simulator
# updates BIRD in place, keeping unaffected sessions and routes live.
kubectl patch ciliumloadbalancerippool echo --type=json -p '[{"op":"add","path":"/spec/blocks/-","value":{"cidr":"198.51.100.11/32"}}]'
kubectl get service echo -o json | jq '
    {apiVersion,kind,metadata:{name:"steady",labels:.metadata.labels},spec} |
    del(.spec.clusterIP,.spec.clusterIPs,.spec.healthCheckNodePort) |
    .spec.selector={app:"echo"} | .spec.externalTrafficPolicy="Cluster"' | kubectl create -f -
steady_paths() {
    router ip -j route show exact 198.51.100.11/32 | jq -e '.[0].nexthops | length==4' >/dev/null
}
wait_for steady_paths
trap 'docker exec nektar-client touch /tmp/stop' EXIT
docker exec nektar-client sh -ec '
    rm -f /tmp/stop
    count=0
    while [ ! -e /tmp/stop ]; do
        [ "$(curl -fsS --max-time 2 http://198.51.100.11:8080/hostname)" = echo ]
        [ "$(printf hostname | socat -t 2 - UDP4:198.51.100.11:8080,readbytes=4)" = echo ]
        count=$((count+1))
        sleep 0.1
    done
    echo "$count consecutive TCP and UDP requests each during replacement and rollback"
    [ "$count" -ge 30 ]
' &
client_pid=$!

# Move just enough peers to reach the remaining six Local backends.
kubectl label pod $backends receive- >/dev/null
pending_move() {
    kubectl get nektargateway lab -o json | jq -e '
        any(.status.services[]; .namespace=="default" and .name=="echo" and .eligible==0) and (.status.pendingPlacement.nodes | length == 4)' >/dev/null
}
wait_for pending_move
[ "$(assignments)" = "$fixed" ]
extra_peer() {
    inventory | jq -e '[.Peers[]|select(.State=="available")]|length==5' >/dev/null
}
wait_for extra_peer
# Do not configure the new neighbor until the old paths have been checked.
steady_paths
assignments | jq -e --argjson old "$fixed" '($old - .) == []' >/dev/null
moved() {
    sync_bgp && converged 4 && kubectl get nektargateway lab -o json | jq -e '
        any(.status.services[]; .namespace=="default" and .name=="echo" and .configuredPaths==2) and .status.pendingPlacement == null' >/dev/null && steady_paths
}
wait_for moved
assignments | jq -e --argjson old "$fixed" '(. - $old) | length == 2' >/dev/null
docker exec nektar-client curl -fsS --max-time 2 "http://$vip:8080/clientip" | grep -q '^203\.0\.113\.3:'
kubectl label pod $backends receive=yes >/dev/null
echo "Recovered two Local paths after losing all four gateway endpoints"

# Hold a retirement after host removal was requested, then restore the
# original selector. Cleanup must finish before the node is selected again.
fixed=$(assignments)
retire=$(echo "$fixed" | jq -r '.[0].spec.nodeRef.name')
old=$(echo "$fixed" | jq -r '.[0].uid')
tunnel=$(kubectl get nektartunnels -o json | jq -ce --arg uid "$old" '.items[]|select(.metadata.uid==$uid)')
device=$(echo "$tunnel" | jq -r .status.interface)
name=$(echo "$tunnel" | jq -r .metadata.name)
docker exec "$retire" ip route add 192.0.2.0/24 dev "$device" proto static
select_hosts() {
    kubectl patch nektargateway lab --type=merge -p "$(jq -cn --argjson names "$1" '
        {spec:{placement:{replicas:($names|length),nodeSelector:{matchExpressions:[
            {key:"kubernetes.io/hostname",operator:"In",values:$names}]}}}}')"
}
select_hosts "$(echo "$fixed" | jq '[.[].spec.nodeRef.name]')"
select_hosts "$(echo "$fixed" | jq '[.[1:][].spec.nodeRef.name]')"
kubectl wait --for=jsonpath='{.spec.desiredState}'=Absent "nektartunnel/$name" --timeout=90s
select_hosts "$(echo "$fixed" | jq '[.[].spec.nodeRef.name]')"
docker exec "$retire" ip route del 192.0.2.0/24 dev "$device"
kubectl wait --for=delete "nektartunnel/$name" --timeout=60s
restored() {
    sync_bgp && converged 4 && steady_paths
}
wait_for restored
assignments | jq -e --argjson old "$fixed" '(. - $old) | length == 1' >/dev/null
docker exec nektar-client touch /tmp/stop
wait "$client_pid"
trap - EXIT
kubectl patch nektargateway lab --type=merge -p '{"spec":{"placement":{"nodeSelector":{"matchExpressions":null}}}}'
kubectl delete service steady
kubectl patch ciliumloadbalancerippool echo --type=json -p '[{"op":"remove","path":"/spec/blocks/1"}]'
wait_for local_paths 4
fixed=$(assignments)

# Give five Services disjoint ready endpoints. Four gateways cannot cover
# them all. Exactly the Service outside the stable set should be missing.
kubectl patch ciliumloadbalancerippool echo --type=json -p '[{"op":"add","path":"/spec/blocks/-","value":{"cidr":"198.51.100.16/28"}}]'
kubectl get pods -l app=local -o json | jq -r --argjson fixed "$fixed" '
    [.items[] | {name:.metadata.name, gateway:(.spec.nodeName | IN($fixed[].spec.nodeRef.name))}] |
    sort_by(.gateway) | reverse | .[:5] | to_entries[] | [.value.name, "local-\(.key)"] | @tsv' |
while read -r pod service; do
    kubectl label pod "$pod" instance="$service"
    kubectl get service echo -o json | jq --arg name "$service" '
        {apiVersion,kind,metadata:{name:$name,labels:.metadata.labels},spec} |
        del(.spec.clusterIP,.spec.clusterIPs,.spec.healthCheckNodePort) |
        .spec.selector={instance:$name}' | kubectl create -f -
done
disjoint() {
    kubectl get nektargateway lab -o json | jq -e '
        [.status.services[] | select(.reason=="InsufficientPlacementCapacity") | .name] == ["local-4"] and
        ([.status.services[] | select(.reason=="SinglePath")] | length == 4) and
        .status.pendingPlacement == null' >/dev/null &&
        router birdc show route count | grep -q '^16 of 16 routes for 5 networks '
}
wait_for disjoint
[ "$(assignments)" = "$fixed" ]
kubectl delete service local-0 local-1 local-2 local-3 local-4
kubectl patch ciliumloadbalancerippool echo --type=json -p '[{"op":"remove","path":"/spec/blocks/1"}]'
wait_for local_paths 4
echo "Reported one uncovered Service without disturbing the other four"

kubectl patch nektargateway lab --type=merge -p '{"spec":{"placement":{"mode":"All","replicas":null}}}'
wait_for converged 10
routing_ready 3
inventory | jq -e '
    (.Attachments | length == 3) and
    (.Peers | group_by(.Attachment) | map(length) | sort == [3,3,4]) and
    ([.Peers[].Inside] | unique | length == 10)
' >/dev/null
assignments | jq -e --argjson fixed "$fixed" '($fixed - .) == []' >/dev/null
test_local 10
isolation 10

# Narrow the selector to two explicitly named gateways on one attachment.
keep=$(echo "$fixed" | jq 'group_by(.spec.aws.connectAttachmentID) | max_by(length) | [.[0:2][].spec.nodeRef.name]')
kubectl patch nektargateway lab --type=merge -p "$(jq -cn --argjson names "$keep" '
    {spec:{placement:{nodeSelector:{matchExpressions:[
        {key:"kubernetes.io/hostname",operator:"In",values:$names}]}}}}')"
# Eight peers drain serially, each with a separate BGP and host acknowledgement.
kubectl wait --for=jsonpath='{.status.desired}'=2 nektargateway/lab --timeout=45s
kubectl wait --for=condition=HostsObserved nektargateway/lab --timeout=150s
converged 2
assignments | jq -e --argjson names "$keep" '([.[].spec.nodeRef.name] | sort) == ($names | sort)' >/dev/null
inventory | jq -e '(.Attachments | length == 1) and (.Peers | length == 2)' >/dev/null
# An explicit boundary must be honored even when all backends are elsewhere.
sync_bgp
wait_for local_paths 2
backends=$(kubectl get pods -l app=local -o json | jq -r --argjson nodes "$keep" '
    .items[] | select(.spec.nodeName | IN($nodes[])) | .metadata.name')
kubectl label pod $backends receive- >/dev/null
wait_for withdrawn
wait_for coverage 0 4
kubectl wait --for=jsonpath='{.status.services[?(@.name=="echo")].reason}'=NoEligibleGateway nektargateway/lab --timeout=45s
expect_empty kubectl get ciliumbgpadvertisement -o name
kubectl label pod $backends receive=yes >/dev/null
wait_for local_paths 2
kubectl delete nektargateway lab --timeout=90s
wait_for withdrawn
stop_bgp
clean_hosts
expect_empty kubectl get nektaraddressleases,nektartunnels -o name
inventory | jq -e '(.Attachments | length == 0) and (.Peers | length == 0)' >/dev/null
kubectl patch service echo --type=merge -p '{"spec":{"externalTrafficPolicy":"Cluster","selector":{"app":"echo","receive":null}}}'
kubectl delete daemonset local
kubectl label nodes --all topology.kubernetes.io/zone-
echo "Verified fixed, all and explicitly selected gateway nodes"
