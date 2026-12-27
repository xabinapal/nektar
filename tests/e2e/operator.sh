# Sourced by dev/cluster.sh with the isolated kubeconfig and wait_for.
system() {
    kubectl -n nektar-system "$@"
}

agent=system:serviceaccount:nektar-system:nektar-agent
controller=system:serviceaccount:nektar-system:nektar-controller
allowed() {
    kubectl auth can-i --all-namespaces --as "$@"
}
allowed "$agent" update nektartunnels --subresource=status
allowed "$controller" create nektartunnels
allowed "$controller" create nektaraddressleases
[ "$(allowed "$agent" get nektaraddressleases)" = no ]
[ "$(allowed "$agent" update nektartunnels)" = no ]
[ "$(allowed "$agent" create nektartunnels)" = no ]
[ "$(allowed "$agent" get nektargateways)" = no ]
[ "$(allowed "$agent" get secrets)" = no ]
[ "$(allowed "$controller" update nektartunnels --subresource=status)" = no ]

inventory() {
    kubectl get --raw "/api/v1/namespaces/nektar-system/services/connect:8080/proxy/inventory"
}

assignments() {
    kubectl get nektartunnels -o json | jq -ce '
        [.items[] | select(.metadata.name != "stale") |
            {uid: .metadata.uid, spec: .spec}] | sort_by(.uid)'
}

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

worker() {
    docker exec "$worker_node" "$@"
}

expect_empty() {
    output=$("$@") || return 1
    [ -z "$output" ]
}

removal_blocked() {
    kubectl get nektartunnel "$name" -o json | jq -e '
        .metadata.generation as $gen | .spec.desiredState=="Absent" and
        any(.status.conditions[]; .type=="HostStateRemoved" and .observedGeneration==$gen and
            .status=="False" and .reason=="OwnershipConflict")' >/dev/null
}

clean_hosts() {
    for node in $nodes; do
        docker exec "$node" ip -j link | jq -e 'all(.[]; .ifname | startswith("nkt") | not)' >/dev/null
        expect_empty docker exec "$node" ip route show proto 197
    done
}

nodes=$(kubectl get nodes -o json | jq -r '.items[].metadata.name')
clean_hosts
global_filters() {
    for node in $nodes; do docker exec "$node" cat /proc/sys/net/ipv4/conf/all/rp_filter; done
}
rp_filter=$(global_filters)
fixture=$(kubectl get nodes -o json | jq -ce --arg router "$(docker inspect -f '{{.NetworkSettings.Networks.nektar.IPAddress}}' nektar-router)" '
    {Router:$router,Nodes:[.items[].status.addresses[]|select(.type=="InternalIP").address],LoseResponses:true}')
start_simulator() {
    system run connect --image=nektar-tgw-simulator:dev --image-pull-policy=Never \
        --restart=Never --port=8080 --expose --env="NEKTAR_FIXTURE=$1"
    system wait --for=condition=Ready pod/connect --timeout=45s
}

# One foreign peer wins the first /29 between discovery and creation.
# Exercise automatic allocation and observe the default routing unchanged.
start_simulator "$(echo "$fixture" | jq -c '.Collide=true')"
sed '/    insidePool:/d; /    routeTables:/,/      propagation:/d' dev/scenarios/gateway.yaml | kubectl create -f -
system wait --for=condition=HostsObserved nektargateway/lab --timeout=120s
system get nektargateway lab -o json | jq -e '
    .status.attachments[0] | .association=="tgw-rtb-00000000000000001" and .propagation==[.association]' >/dev/null
inventory | jq -e '
    .PeerCreates==2 and (.Peers|length)==3 and ([.Peers[].Inside]|unique|length)==3' >/dev/null
if [ "$(echo "$nodes" | wc -l)" -eq 10 ]; then
    # A second audience can use the same candidates but cannot reuse a node.
    sed 's/name: lab/name: other/; /    insidePool:/d' dev/scenarios/gateway.yaml | kubectl create -f -
    system wait --for=condition=HostsObserved nektargateway/other --timeout=90s
    assignments | jq -e '[.[].spec.nodeRef.uid] | unique | length==4' >/dev/null
    system patch nektargateway other --type=merge -p '{"spec":{"placement":{"mode":"All","replicas":null}}}'
    system wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=PlacementBlocked nektargateway/other --timeout=45s
    system delete nektargateway other --timeout=90s
    echo "Verified distinct gateway nodes for two routing audiences"
fi

# Hold the deletion window before a manually deleted Tunnel can be recreated.
tunnel=$(kubectl get nektartunnels -o json | jq -ce '.items[0]')
worker_node=$(echo "$tunnel" | jq -r .spec.nodeRef.name)
name=$(echo "$tunnel" | jq -r .metadata.name)
device=$(echo "$tunnel" | jq -r .status.interface)
kubectl patch nektartunnel "$name" --type=json -p '[{"op":"add","path":"/metadata/finalizers/-","value":"test.nektar.dvzr.io/hold"}]'
if [ "$(worker cat "/proc/sys/net/ipv6/conf/$device/disable_ipv6")" = 0 ]; then
    worker ip -6 route add 2001:db8:face::/64 dev "$device" proto static
    kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="HostObserved")].reason}'=OwnershipConflict "nektartunnel/$name" --timeout=45s
    worker ip -6 route del 2001:db8:face::/64 dev "$device"
    kubectl wait --for=condition=HostObserved "nektartunnel/$name" --timeout=45s
    worker ip -6 addr add fe80::abcd/64 dev "$device"
    kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="HostObserved")].reason}'=OwnershipConflict "nektartunnel/$name" --timeout=45s
    worker ip -6 addr del fe80::abcd/64 dev "$device"
    kubectl wait --for=condition=HostObserved "nektartunnel/$name" --timeout=45s
    echo "Verified foreign IPv6 route and address detection"
fi
worker ip route add 192.0.2.0/24 proto static nexthop dev "$device" weight 1 nexthop dev eth0 weight 1
kubectl delete nektartunnel "$name" --wait=false
wait_for removal_blocked
worker ip -j route show 192.0.2.0/24 | jq -e --arg dev "$device" '[.[0].nexthops[].dev]|sort==(["eth0",$dev]|sort)' >/dev/null
worker ip route del 192.0.2.0/24
released() {
    kubectl get nektartunnel "$name" -o json | jq -e '
        .metadata.finalizers == ["test.nektar.dvzr.io/hold"] and .spec.desiredState=="Absent" and
        any(.status.conditions[]; .type=="HostStateRemoved" and .status=="True")' >/dev/null
}
wait_for released
if worker ip link show "$device" 2>/dev/null; then exit 1; fi
kubectl patch nektartunnel "$name" --type=json -p '[{"op":"test","path":"/metadata/finalizers/0","value":"test.nektar.dvzr.io/hold"},{"op":"remove","path":"/metadata/finalizers/0"}]'
system delete nektargateway lab --timeout=90s
clean_hosts
inventory | jq -e '
    [.Attachments[].ID]==["tgw-attach-fffffffffffffffff"] and
    [.Peers[].ID]==["tgw-connect-peer-fffffffffffffffff"]' >/dev/null
expect_empty kubectl get nektaraddressleases -o name
system delete pod/connect service/connect
echo "Verified automatic allocation after a collision, default routing and foreign ownership"

start_simulator "$fixture"
sed 's/tgw-rtb-00000000000000004/tgw-rtb-fffffffffffffffff/' dev/scenarios/gateway.yaml | kubectl create -f -
system wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=InvalidRouteTables nektargateway/lab --timeout=45s
system delete nektargateway lab --timeout=30s
inventory | jq -e '.AttachmentCreates == 0 and .PeerCreates == 0' >/dev/null

routing_ready() {
    inventory | jq -e --argjson count "$1" '
        (.Attachments|length)==$count and all(.Attachments[];
            .Association=="tgw-rtb-00000000000000002" and
            (.Propagation|sort)==["tgw-rtb-00000000000000003","tgw-rtb-00000000000000004"])' >/dev/null &&
    system get nektargateway lab -o json | jq -e --argjson count "$1" '
        (.status.attachments|length)==$count and all(.status.attachments[];
            .association=="tgw-rtb-00000000000000002" and
            .propagation==["tgw-rtb-00000000000000003","tgw-rtb-00000000000000004"])' >/dev/null
}
first_create() {
    inventory | jq -e '.AttachmentCreates == 1' >/dev/null
}

# Validate return networks against live outer addresses before creating anything.
outer=$(echo "$fixture" | jq -r '.Nodes[0]')
sed "s@203.0.113.0/24@$outer/32@;s/replicas: 2/mode: All/" dev/scenarios/gateway.yaml | kubectl create -f -
system wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=InvalidReturnNetworks nektargateway/lab --timeout=45s
system delete nektargateway lab --timeout=30s
inventory | jq -e '.AttachmentCreates == 0 and .PeerCreates == 0' >/dev/null

# This pool contains one reserved /29. Reject the two-node request before
# making any EC2 writes, then allow the unprovisioned Gateway to be deleted.
sed 's@169.254.100.0/25@169.254.0.0/28@' dev/scenarios/gateway.yaml | kubectl create -f -
system wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=CapacityBlocked nektargateway/lab --timeout=60s
system delete nektargateway lab --timeout=30s
inventory | jq -e '.AttachmentCreates == 0 and .PeerCreates == 0' >/dev/null

# Change leaders between a committed create with a lost response and discovery.
previous=$(leader)
sed 's@169.254.100.0/25@169.254.100.0/28@' dev/scenarios/gateway.yaml | kubectl create -f -
wait_for first_create
system delete pod "$(leader_pod "$previous")"
wait_for changed_leader
system rollout status deployment/nektar-controller --timeout=90s
system wait --for=condition=HostsObserved nektargateway/lab --timeout=120s
routing_ready 1
inventory | jq -e '
    .AttachmentCreates == 1 and .PeerCreates == 2 and
    (.Attachments | length == 1) and (.Peers | length == 2) and
    ([.Peers[].Inside] | sort == ["169.254.100.0/29", "169.254.100.8/29"])
' >/dev/null
leases=$(kubectl get nektaraddressleases -o json | jq -ce '[.items[].status.connectPeerID] | sort')
[ "$leases" = "$(inventory | jq -c '[.Peers[].ID] | sort')" ]
kubectl get nektartunnels -o json | jq -e '
    (.items | length == 2) and
    ([.items[].spec.nodeRef.uid] | unique | length == 2) and
    ([.items[].spec.aws.connectPeerID] | unique | length == 2) and
    all(.items[];
        .status.nodeUID == .spec.nodeRef.uid and
        .status.observedGeneration == .metadata.generation and
        .status.assignmentGeneration == .spec.assignmentGeneration and
        (.status.interface | startswith("nkt")) and .status.mtu > 0 and
        (.status.rpFilter | IN("disabled","strict","loose")) and
        .status.routes == ["203.0.113.0/24"] and
        (.spec.gre.remoteAddresses | length == 2))
' >/dev/null
before=$(assignments)

# Keep the required finalizer. Only the stale node UID should stop the Agent.
kubectl get nektartunnels -o json | jq '
    .items[0] | {apiVersion,kind,metadata:{name:"stale",finalizers:.metadata.finalizers},spec} |
    .spec.nodeRef.uid = "previous-node"
' | kubectl create -f -

# Break discovery without losing simulator state. Restart the leader to drop
# existing keep-alive connections before checking the outage.
previous=$(leader)
system delete service connect
system delete pod "$(leader_pod "$previous")"
wait_for changed_leader
system wait --for=condition=AssignmentsResolved=Unknown nektargateway/lab --timeout=90s
[ "$(assignments)" = "$before" ]
system expose pod connect --port=8080
system wait --for=condition=HostsObserved nektargateway/lab --timeout=90s

system rollout restart daemonset/nektar-agent
system rollout status daemonset/nektar-agent --timeout=90s
tunnel=$(kubectl get nektartunnels -o json |
    jq -cer 'first(.items[] | select(.metadata.name != "stale"))')
worker_node=$(echo "$tunnel" | jq -r .spec.nodeRef.name)
name=$(echo "$tunnel" | jq -r .metadata.name)
device=$(echo "$tunnel" | jq -r .status.interface)
inside=$(echo "$tunnel" | jq -r .spec.gre.localAddress)
mtu=$(echo "$tunnel" | jq -r .status.mtu)
repaired() {
    worker ip -j addr show dev "$device" 2>/dev/null | jq -e --arg ip "$inside" --argjson mtu "$mtu" '
        .[0].mtu == $mtu and any(.[0].addr_info[]; .local == $ip and .prefixlen == 29)
    ' >/dev/null && worker ip route show proto 197 dev "$device" | grep -q '^203.0.113.0/24 '
}
# Force a mismatched reverse lookup on this node only, without changing global filtering.
if [ "$(worker cat /proc/sys/net/ipv4/conf/all/rp_filter)" -le 1 ]; then
    original=$(worker cat "/proc/sys/net/ipv4/conf/$device/rp_filter")
    worker sysctl -w "net.ipv4.conf.$device.rp_filter=1"
    worker ip route add 203.0.113.0/24 dev eth0 table 123
    worker ip rule add pref 900 to 203.0.113.0/24 table 123
    kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="HostObserved")].reason}'=ReversePathConflict "nektartunnel/$name" --timeout=45s
    worker ip rule del pref 900 to 203.0.113.0/24 table 123
    worker ip route del 203.0.113.0/24 dev eth0 table 123
    worker sysctl -w "net.ipv4.conf.$device.rp_filter=$original"
    kubectl wait --for=condition=HostObserved "nektartunnel/$name" --timeout=45s
fi
# Unmarked links must survive until an operator verifies their identity.
alias=$(worker cat "/sys/class/net/$device/ifalias")
worker ip link set "$device" alias ""
kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="HostObserved")].reason}'=OwnershipConflict "nektartunnel/$name" --timeout=45s
expect_empty worker cat "/sys/class/net/$device/ifalias"
worker ip link set "$device" alias "$alias"
kubectl wait --for=condition=HostObserved "nektartunnel/$name" --timeout=45s
worker ip link set "$device" mtu "$((mtu - 8))"
worker ip route del 203.0.113.0/24 dev "$device"
worker ip addr del "$inside/29" dev "$device"
wait_for repaired
worker ip link del "$device"
wait_for repaired
[ "$(assignments)" = "$before" ]
expect_empty kubectl get nektartunnel stale -o jsonpath='{.status}'
echo "Verified recovery after lost creates, failover, outage, restart and host drift"

. ./dev/scenarios/ecmp.sh

# The Agent must not delete even its own link if that would destroy foreign
# state. Hold the peer and its address lease until cleanup can be confirmed.
peer=$(echo "$tunnel" | jq -r .spec.aws.connectPeerID)
lease=$(kubectl get nektaraddressleases -o json | jq -er --arg id "$peer" '.items[] | select(.status.connectPeerID == $id) | .metadata.name')
kubectl delete nektaraddresslease "$lease" --wait=false
worker ip route add 192.0.2.0/24 dev "$device" proto static
system delete nektargateway lab --wait=false
wait_for removal_blocked
worker ip route show proto static dev "$device" | grep -q '^192.0.2.0/24 '
inventory | jq -e --arg id "$peer" 'any(.Peers[]; .ID == $id and .State == "available")' >/dev/null
[ "$(kubectl get nektaraddresslease "$lease" -o jsonpath='{.status.connectPeerID}')" = "$peer" ]
worker ip route del 192.0.2.0/24 dev "$device"
system wait --for=delete nektargateway/lab --timeout=90s
[ "$(kubectl get nektartunnels -o name)" = nektartunnel.nektar.dvzr.io/stale ]
expect_empty kubectl get nektaraddressleases -o name
inventory | jq -e '
    .AttachmentCreates == 1 and .PeerCreates == 2 and
    (.Attachments | length == 0) and (.Peers | length == 0)
' >/dev/null
clean_hosts
[ "$rp_filter" = "$(global_filters)" ]
kubectl patch nektartunnel stale --type=merge -p '{"metadata":{"finalizers":[]}}'
kubectl delete nektartunnel stale
echo "Verified ownership-safe teardown with no duplicate creates"

if [ "$(echo "$nodes" | wc -l)" -eq 10 ]; then
    . ./tests/e2e/placement.sh
fi
system delete pod/connect service/connect
