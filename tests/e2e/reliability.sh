# Sourced only for an explicitly disposable ten-node lab.
[ "$(echo "$nodes" | wc -l)" -eq 10 ] || { echo "Use KIND_NODES=10" >&2; exit 1; }
[ "$(kubectl config current-context)" = kind-nektar ]
attempt_limit=150

fault() {
    docker exec nektar-control-plane curl -fsS "http://$endpoint:8080/fault" -d "Gateway=$tgw&Action=${1:-}&Code=${2:-}"
    kubectl label service echo "retry=${2:-clear}" --overwrite
}

reason() {
    kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'="$1" nektargateway/lab --timeout=150s
    echo "Observed $1"
}

# Match real next hops in both allowed tables. The traffic probe also
# attempts fresh TCP and UDP requests from both excluded tables.
paths_ready() {
    sync_bgp && coverage "$1" "$(($1 * 2))" &&
        installed 103 "$1" && installed 104 "$1" &&
        isolated 101 && isolated 102
}

healthy() {
    paths_ready "$1" && sessions "$(($1 * 2))"
}

# Require fresh responses after each transition, even if the earlier
# continuous samples alone would meet the disruption budget.
check_traffic() {
    isolated 101 && isolated 102 || exit 1
    docker exec -i "$client" python3 - "$vip" check <tests/e2e/traffic.py
}

begin_traffic() {
    client rm -f /tmp/stop
    docker exec -i "$client" python3 - "$vip" "$1" <tests/e2e/traffic.py &
    probe=$!
}

end_traffic() {
    check_traffic
    client touch /tmp/stop
    wait "$probe"
}

leader_ready() {
    current=$(leader)
    [ -n "$current" ] && leader_pod "$current" >/dev/null
}

read_again() {
    inventory | jq -e --argjson before "$1" '.Requests.DescribeTransitGateways > $before' >/dev/null
}

fresh_agents() {
    kubectl get nektartunnels -o json | jq -e --argjson since "$1" '
        (.items|length)==4 and all(.items[]; (.status.lastChecked|fromdateiso8601) > $since)' >/dev/null
}

rollouts() {
    before=$(assignments)
    system rollout restart deployment/nektar-controller
    system rollout status deployment/nektar-controller --timeout=3m
    wait_for leader_ready
    wait_for read_again "$(inventory | jq .Requests.DescribeTransitGateways)"
    wait_for healthy 4
    system rollout restart daemonset/nektar-agent
    system rollout status daemonset/nektar-agent --timeout=3m
    wait_for fresh_agents "$(date +%s)"
    wait_for healthy 4
    check_traffic
    # Hold the API server briefly, with automatic resumption inside the node.
    docker exec nektar-control-plane sh -ec '
        pid=$(pidof kube-apiserver)
        trap "kill -CONT $pid" EXIT
        kill -STOP "$pid"
        sleep 8
    ' &
    outage=$!
    sleep 2
    if kubectl --request-timeout=2s get --raw /readyz >/dev/null 2>&1; then
        echo "Expected the API server to be unavailable" >&2
        exit 1
    fi
    wait "$outage"
    wait_for kubectl get --raw /readyz >/dev/null
    until_time=$(($(date +%s) + ${SOAK_SECONDS:-0}))
    while :; do
        wait_for leader_ready
        previous=$current
        system delete pod "$(leader_pod "$previous")" --wait=false
        wait_for changed_leader
        wait_for healthy 4
        check_traffic
        [ "$(assignments)" = "$before" ]
        [ "$(date +%s)" -lt "$until_time" ] || break
        sleep 30
    done
    echo "Verified leader recovery, API outage and stable assignments"
}

placement() {
    kubectl patch nektargateway lab --type=merge -p "$(jq -cn --argjson count "$1" --argjson names "$2" '
        {spec:{placement:{replicas:$count,nodeSelector:{matchExpressions:[
            {key:"kubernetes.io/hostname",operator:"NotIn",values:$names}]}}}}')"
}

rejections() {
    before=$(assignments)
    fault DescribeTransitGateways UnauthorizedOperation
    reason AWSAccessDenied
    fault DescribeTransitGateways RequestLimitExceeded
    reason AWSRateLimited
    requests=$(inventory | jq .Requests.DescribeTransitGateways)
    # Enqueue a selected Service repeatedly while EC2 is throttling.
    until_time=$(($(date +%s) + 10))
    i=0
    while [ "$(date +%s)" -lt "$until_time" ]; do
        i=$((i + 1))
        kubectl label service echo "retry=$i" --overwrite >/dev/null
        sleep 0.25
    done
    retries=$(( $(inventory | jq .Requests.DescribeTransitGateways) - requests ))
    echo "$retries additional Describe requests during $i Service updates in 10 seconds under throttling"
    [ "$retries" -gt 0 ]
    [ "$i" -gt 10 ]
    [ "$retries" -le 9 ]
    fault CreateTransitGatewayConnect TransitGatewayAttachmentLimitExceeded
    kubectl patch nektargateway lab --type=merge -p '{"spec":{"placement":{"replicas":5}}}'
    reason CapacityBlocked
    [ "$(assignments)" = "$before" ]
    inventory | jq -e '(.Peers|length)==4 and (.Attachments|length)==1' >/dev/null
    end_traffic
    begin_traffic recovery
    # Retire exactly one of four assignments with no spare slot. A stale
    # approval must have no effect, even when the subnet name is reused.
    lease=$(kubectl get nektaraddressleases -o json | jq -c '.items[0]')
    name=$(echo "$lease" | jq -r .metadata.name)
    uid=$(echo "$lease" | jq -r .metadata.uid)
    exclude=$(echo "$lease" | jq -c --argjson keep "$protected" '$keep+[.spec.nodeRef.name]')
    kubectl annotate nektaraddresslease "$name" nektar.dvzr.io/allow-disruption=old
    placement 4 "$exclude"
    reason DisruptionRequired
    [ "$(assignments)" = "$before" ]
    kubectl annotate nektaraddresslease "$name" "nektar.dvzr.io/allow-disruption=$uid" --overwrite
    wait_for settled
    assignments | jq -e --argjson before "$before" '($before - .)|length==1' >/dev/null
    check_traffic

    # A peer quota can reject a replacement after a /29 was reserved.
    placement 3 "$protected"
    wait_for settled 3
    lease=$(kubectl get nektaraddressleases -o json | jq -ce 'select(.items|length==3)|.items[0]')
    name=$(echo "$lease" | jq -r .metadata.name)
    uid=$(echo "$lease" | jq -r .metadata.uid)
    exclude=$(echo "$lease" | jq -c --argjson keep "$protected" '$keep+[.spec.nodeRef.name]')
    fault CreateTransitGatewayConnectPeer TransitGatewayConnectPeerLimitExceeded
    placement 3 "$exclude"
    reason DisruptionRequired
    kubectl annotate nektaraddresslease "$name" "nektar.dvzr.io/allow-disruption=$uid"
    kubectl wait --for=delete "nektaraddresslease/$name" --timeout=90s
    inventory | jq -e '(.Peers|length)==2' >/dev/null
    fault
    wait_for healthy 3
    check_traffic
    placement 4 "$protected"
    wait_for healthy 4

    before=$(assignments)
    fault CreateTransitGatewayConnectPeer TransitGatewayConnectPeerLimitExceeded
    placement 5 "$protected"
    reason CapacityBlocked
    inventory | jq -e '(.Peers|length)==4 and (.Attachments|length)==2' >/dev/null
    # Existing peers can admit a new Service while the fifth peer is blocked.
    kubectl patch nektargateway lab --type=merge -p '{"spec":{"services":{"addresses":["ClusterIP","LoadBalancerIP"]}}}'
    cluster=$(kubectl get service echo-cluster -o jsonpath='{.spec.clusterIP}')
    (paths=8; wait_for prefixes "$vip" "$cluster")
    kubectl patch nektargateway lab --type=merge -p '{"spec":{"placement":{"replicas":4},"services":{"addresses":["LoadBalancerIP"]}}}'
    wait_for settled
    [ "$(assignments)" = "$before" ]
    (paths=8; wait_for prefixes "$vip")
    echo "Verified Service admission and rollback under peer quota"
    fault
    placement 5 "$protected"
    wait_for healthy 5
    fault DeleteTransitGatewayConnectPeer UnauthorizedOperation
    kubectl patch nektargateway lab --type=merge -p '{"spec":{"placement":{"replicas":4}}}'
    reason AWSAccessDenied
    kubectl get nektaraddressleases -o json | jq -e '
        (.items | length)==5 and any(.items[]; .status.drainingSince)' >/dev/null
    # Withdraw one survivor and restore it while the denied drain still holds
    # its reservation. The other three paths keep carrying continuous traffic.
    survivor=$(kubectl get nektaraddressleases -o json | jq -er '[.items[] | select(.status.drainingSince==null)][0].spec.nodeRef.name')
    placement 4 "$(echo "$protected" | jq -c --arg node "$survivor" '.+[$node]')"
    wait_for paths_ready 3
    placement 4 "$protected"
    wait_for paths_ready 4
    check_traffic
    kubectl get nektaraddressleases -o json | jq -e '(.items|length)==5 and any(.items[]; .status.drainingSince)' >/dev/null
    fault
    kubectl label service echo retry-
    wait_for settled
    check_traffic
    echo "Verified held reservations during denied deletion"
}

# A brief failure must not recycle a reservation. Longer failures should
# restore the requested capacity while retaining both unreachable leases.
loss() {
    fixed=$(assignments)
    victims=$(system get pods -l app.kubernetes.io/name=nektar-controller -o json | jq -c --argjson fixed "$fixed" '
        [$fixed[].spec.nodeRef.name] - [.items[].spec.nodeName]')
    first=$(echo "$victims" | jq -er '.[0]')
    second=$(echo "$victims" | jq -er '.[1]')
    for node in "$first" "$second"; do
        [ "$(docker inspect -f '{{index .Config.Labels "io.x-k8s.kind.cluster"}}' "$node")" = nektar ]
        [ "$node" != nektar-control-plane ]
    done
    docker exec "$first" sh -ec 'crictl inspect "$(crictl ps --name "^agent$" -q | head -1)"' |
        jq -e '.info.runtimeSpec | .process.capabilities.effective==["CAP_NET_ADMIN"] and .root.readonly
            and all(.mounts[] | select(.destination=="/run/cilium-devices"); .options|index("ro"))' >/dev/null
    kubectl -n kube-system delete pod -l k8s-app=cilium --field-selector "spec.nodeName=$first"
    kubectl -n kube-system rollout status daemonset/cilium --timeout=2m
    wait_for healthy 4
    # Move the singleton Cilium operator off both victims before freezing
    # either kubelet. The new peers need its BGP node configurations.
    kubectl drain "$first" "$second" --ignore-daemonsets --timeout=90s
    kubectl -n kube-system rollout status deployment/cilium-operator --timeout=90s
    wait_for healthy 4
    [ "$(assignments)" = "$fixed" ]
    kubectl uncordon "$first" "$second"
    paused=$first
    started=$(date +%s)
    docker pause "$first"
    wait_for installed 103 3
    echo "Single path withdrawn after $(($(date +%s) - started))s"
    reason NodeUnavailable
    docker unpause "$first"
    paused=
    wait_for healthy 4
    [ "$(assignments)" = "$fixed" ]
    check_traffic
    echo "Same four peers restored after $(($(date +%s) - started))s"

    paused="$first $second"
    started=$(date +%s)
    docker pause "$first" "$second"
    wait_for installed 103 2
    wait_for installed 104 2
    echo "Two paths withdrawn after $(($(date +%s) - started))s"
    reason NodeUnavailable
    wait_for healthy 4
    check_traffic
    echo "Four paths restored with two workers still offline after $(($(date +%s) - started))s"
    assignments | jq -e --argjson before "$fixed" 'length==6 and ($before - .)==[]' >/dev/null
    kubectl get nektaraddressleases -o json | jq -e '
        [.items[]|select(.status.unavailableSince!=null)]|length==2' >/dev/null
    docker unpause "$first" "$second"
    paused=
    wait_for settled
    check_traffic
    echo "Returned nodes reconciled after $(($(date +%s) - started))s"
}

settled() {
    wanted=${1:-4}
    healthy "$wanted" && inventory | jq -e --argjson n "$wanted" '(.Peers|length)==$n' >/dev/null &&
        kubectl get nektaraddressleases -o json | jq -e --argjson n "$wanted" '
        (.items|length)==$n and all(.items[]; .status.unavailableSince==null and .status.drainingSince==null)' >/dev/null
}

# Stop just one Agent. The Node and its Cilium sessions remain up.
agent_loss() {
    current_nodes=$(assignments | jq -c '[.[].spec.nodeRef.name]')
    excluded=$(kubectl get nodes -o json | jq -c --argjson keep "$current_nodes" '[.items[].metadata.name] - $keep')
    placement 4 "$excluded"
    wait_for healthy 4
    tainted=$(echo "$current_nodes" | jq -r '.[0]')
    kubectl taint node "$tainted" nektar.dvzr.io/agent-test=true:NoSchedule
    system delete pod -l app.kubernetes.io/name=nektar-agent --field-selector "spec.nodeName=$tainted"
    reason NodeUnavailable
    kubectl wait --for=condition=Ready "node/$tainted" --timeout=5s
    reason PlacementBlocked
    wait_for paths_ready 3
    # Re-admit a healthy path while the fourth assignment is unavailable.
    placement 4 "$(echo "$current_nodes" | jq -c --argjson excluded "$excluded" '$excluded+[.[1]]')"
    wait_for paths_ready 2
    placement 4 "$excluded"
    wait_for paths_ready 3
    check_traffic
    placement 4 "$protected"
    wait_for paths_ready 4
    kubectl get nektaraddressleases -o json | jq -e --arg node "$tainted" '
        (.items|length)==5 and any(.items[]; .spec.nodeRef.name==$node and .status.unavailableSince!=null)' >/dev/null
    check_traffic
    kubectl taint node "$tainted" nektar.dvzr.io/agent-test:NoSchedule-
    tainted=
    wait_for settled
    check_traffic
    echo "Verified Agent-only loss, degraded publication, replacement and recovery"
}

start_worker() {
    docker start "$stopped"
    # Docker drops the route to the simulated Transit Gateway on restart.
    via=$(docker inspect -f '{{.NetworkSettings.Networks.nektar.IPAddress}}' "$edge")
    docker exec "$stopped" ip route add "$(echo "$fixture" | jq -r '.Gateways[0].CIDR')" via "$via"
    stopped=
}

# Delete a stopped worker's Node object. Only explicit approval for that
# exact reservation permits cleanup without the lost Agent's confirmation.
replace() {
    node=$(system get pods -l app.kubernetes.io/name=nektar-controller -o json | jq -er --argjson fixed "$(assignments)" '
        ([$fixed[].spec.nodeRef.name] - [.items[].spec.nodeName])[0]')
    [ "$(docker inspect -f '{{index .Config.Labels "io.x-k8s.kind.cluster"}}' "$node")" = nektar ]
    [ "$node" != nektar-control-plane ]
    lease=$(kubectl get nektaraddressleases -o json | jq -ce --arg node "$node" '.items[]|select(.spec.nodeRef.name==$node)')
    name=$(echo "$lease" | jq -r .metadata.name)
    uid=$(echo "$lease" | jq -r .metadata.uid)
    old=$(echo "$lease" | jq -r .spec.nodeRef.uid)
    peer=$(echo "$lease" | jq -r .status.connectPeerID)
    kubectl annotate nektaraddresslease "$name" nektar.dvzr.io/abandon-node=old
    stopped=$node
    docker stop -t 0 "$node"
    kubectl delete node "$node" --timeout=45s
    reason NodeUnavailable
    wait_for healthy 4
    inventory | jq -e --arg peer "$peer" '(.Peers|length)==5 and any(.Peers[]; .ID==$peer)' >/dev/null
    start_worker
    kubectl wait --for=create "node/$node" --timeout=90s
    kubectl wait --for=condition=Ready "node/$node" --timeout=150s
    [ "$(kubectl get node "$node" -o jsonpath='{.metadata.uid}')" != "$old" ]
    kubectl label node "$node" nektar.dvzr.io/gateway-candidate=true --overwrite
    kubectl annotate nektaraddresslease "$name" "nektar.dvzr.io/abandon-node=$uid" --overwrite
    kubectl wait --for=delete "nektaraddresslease/$name" --timeout=90s
    wait_for settled
    inventory | jq -e --arg peer "$peer" 'all(.Peers[]; .ID!=$peer)' >/dev/null
    echo "Verified same-name worker replacement and confirmed peer deletion"
}

exercise() {
    tainted=
    paused=
    stopped=
    trap '
        if [ -n "$tainted" ]; then kubectl taint node "$tainted" nektar.dvzr.io/agent-test:NoSchedule-; fi
        if [ -n "$stopped" ]; then start_worker; fi
        if [ -n "$paused" ]; then docker unpause $paused; fi
        client touch /tmp/stop
        cleanup
    ' EXIT
    docker exec -i "$client" python3 - "$vip" bench <tests/e2e/traffic.py
    begin_traffic steady
    rollouts
    rejections
    agent_loss
    loss
    replace
    end_traffic
}

start_simulator "$(echo "$fixture" | jq -c '.Gateways[0].LoseResponses=false')"
tgw=$(echo "$fixture" | jq -r '.Gateways[0].ID')
endpoint=$(system get pod connect -o jsonpath='{.status.podIP}')
# Keep the client backend, fixture, API and a resolver outside the failed set.
protected=$(kubectl get pods -A -o json | jq -c '
    ["nektar-control-plane", (.items[]|select(.metadata.name=="echo" or .metadata.name=="connect")|.spec.nodeName),
     ([.items[]|select(.metadata.labels["k8s-app"]=="kube-dns")|.spec.nodeName][0])] | unique')
echo "$gateway" | jq --argjson names "$protected" '
    .spec.placement.replicas=4 |
    .spec.placement.nodeSelector.matchExpressions=[{key:"kubernetes.io/hostname",operator:"NotIn",values:$names}]' |
    kubectl create -f -
kubectl wait --for=condition=HostsObserved nektargateway/lab --timeout=150s
start_bgp
wait_for coverage 4 8
check_mtu 4
isolation 4 exercise echo "$vip"
kubectl delete nektargateway lab --timeout=120s
stop_bgp
clean_hosts
[ "$rp_filter" = "$(global_filters)" ]
expect_empty kubectl get nektaraddressleases,nektartunnels -o name
inventory | jq -e '(.Attachments|length)==0 and (.Peers|length)==0' >/dev/null
system delete pod/connect service/connect
