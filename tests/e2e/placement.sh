# Ten-node Kind scenario. Spread candidates over three synthetic zones.
i=0
for node in $nodes; do
    kubectl label node "$node" "topology.kubernetes.io/zone=zone-$((i % 3))" --overwrite
    i=$((i + 1))
done

# One backend per node, including non-gateways. Change endpoint eligibility
# independently of placement. Only the test fixture manages publication.
kubectl get pod echo -o json | jq '
    {apiVersion:"apps/v1", kind:"DaemonSet", metadata:{name:"local"},
     spec:{selector:{matchLabels:{app:"local"}}, template:{
        metadata:{labels:{app:"local",receive:"yes"}},
        spec:{containers:.spec.containers,automountServiceAccountToken:false,tolerations:[{operator:"Exists"}]}}}}
' | kubectl create -f -
kubectl rollout status daemonset/local --timeout=3m
kubectl patch service echo --type=merge -p '{"spec":{"externalTrafficPolicy":"Local","selector":{"app":"local","receive":"yes"}}}'

converged() {
    system get nektargateway lab -o json | jq -e --argjson count "$1" '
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
    start_bgp "$1"
    kubectl apply -f dev/cilium/advertisement.yaml
    wait_for local_paths "$1"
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
    stop_bgp "$1"
}

sed 's/replicas: 2/replicas: 4/' dev/scenarios/gateway.yaml | kubectl create -f -
wait_for converged 4
inventory | jq -e '(.Attachments | length == 1) and (.Peers | length == 4)' >/dev/null
fixed=$(assignments)
kubectl get nodes -o json | jq -e --argjson fixed "$fixed" '
    [.items[] | select(.metadata.uid | IN($fixed[].spec.nodeRef.uid)) |
        .metadata.labels["topology.kubernetes.io/zone"]] | unique | length == 3
' >/dev/null
test_local 4

system patch nektargateway lab --type=merge -p '{"spec":{"placement":{"mode":"All","replicas":null}}}'
wait_for converged 10
routing_ready 3
inventory | jq -e '
    (.Attachments | length == 3) and
    (.Peers | group_by(.Attachment) | map(length) | sort == [3,3,4]) and
    ([.Peers[].Inside] | unique | length == 10)
' >/dev/null
assignments | jq -e --argjson fixed "$fixed" '($fixed - .) == []' >/dev/null
test_local 10

# Narrow the selector to two explicitly named gateways on one attachment.
keep=$(echo "$fixed" | jq '[.[0:2][].spec.nodeRef.name]')
system patch nektargateway lab --type=merge -p "$(jq -cn --argjson names "$keep" '
    {spec:{placement:{nodeSelector:{matchExpressions:[
        {key:"kubernetes.io/hostname",operator:"In",values:$names}]}}}}')"
wait_for converged 2
assignments | jq -e --argjson names "$keep" '([.[].spec.nodeRef.name] | sort) == ($names | sort)' >/dev/null
inventory | jq -e '(.Attachments | length == 1) and (.Peers | length == 2)' >/dev/null
system delete nektargateway lab --timeout=90s
clean_hosts
expect_empty kubectl get nektaraddressleases,nektartunnels -o name
inventory | jq -e '(.Attachments | length == 0) and (.Peers | length == 0)' >/dev/null
kubectl patch service echo --type=merge -p '{"spec":{"externalTrafficPolicy":"Cluster","selector":{"app":"echo","receive":null}}}'
kubectl delete daemonset local
kubectl label nodes --all topology.kubernetes.io/zone-
echo "Verified fixed, all and explicitly selected gateway nodes"
