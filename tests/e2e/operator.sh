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
for kind in ciliumbgpadvertisements ciliumbgppeerconfigs ciliumbgpclusterconfigs; do
    allowed "$controller" create "$kind"
    allowed "$controller" update "$kind"
    allowed "$controller" delete "$kind"
done
allowed "$controller" get ciliumbgpnodeconfigs
allowed "$controller" list ciliumnodes
[ "$(allowed "$controller" update ciliumnodes)" = no ]
kubectl auth can-i -n kube-system --as "$controller" get configmap/cilium-config
[ "$(kubectl auth can-i -n kube-system --as "$controller" get configmap/other)" = no ]
[ "$(kubectl auth can-i -n kube-system --as "$controller" update configmap/cilium-config)" = no ]
[ "$(kubectl auth can-i -n kube-system --as "$controller" list configmaps)" = no ]
[ "$(kubectl auth can-i -n kube-system --as "$controller" watch configmaps)" = no ]
[ "$(kubectl auth can-i -n kube-system --as "$agent" get configmap/cilium-config)" = no ]
[ "$(allowed "$controller" patch services)" = no ]
for user in "$controller" "$agent"; do
    [ "$(allowed "$user" create customresourcedefinitions)" = no ]
done
[ "$(allowed "$agent" create ciliumbgpadvertisements)" = no ]
[ "$(allowed "$controller" update ciliumbgpnodeconfigs)" = no ]
[ "$(allowed "$agent" get nektaraddressleases)" = no ]
[ "$(allowed "$agent" update nektartunnels)" = no ]
[ "$(allowed "$agent" create nektartunnels)" = no ]
[ "$(allowed "$agent" get nektargateways)" = no ]
[ "$(allowed "$agent" get secrets)" = no ]
[ "$(allowed "$agent" patch nodes)" = no ]
[ "$(allowed "$agent" patch services)" = no ]
[ "$(allowed "$agent" patch nektaraddressleases)" = no ]
[ "$(allowed "$controller" get secrets)" = no ]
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
        --field-selector "spec.nodeName=${1%%_*}" -o json |
        jq -er '.items[] | select(.metadata.deletionTimestamp==null and
            any(.status.conditions[]; .type=="Ready" and .status=="True")) | .metadata.name'
}
changed_leader() {
    current=$(leader)
    [ -n "$current" ] && [ "$current" != "$previous" ]
}

worker() {
    docker exec "$worker_node" "$@"
}

# Emit the kernel identity only for the expected tunnel and return route.
link_index() {
    worker ip -j -4 route show proto 197 dev "$device" | jq -e --arg net "$1" '
        length==1 and .[0].dst==$net and .[0].scope=="link"' >/dev/null &&
    worker ip -j -4 addr show dev "$device" | jq -er --arg ip "$inside" --argjson mtu "$mtu" '
        .[0] | select(.mtu==$mtu and [.addr_info[] | [.local,.prefixlen]]==[[$ip,29]]) | .ifindex'
}

expect_empty() {
    output=$("$@") || return 1
    [ -z "$output" ]
}

hold_tunnel() {
    kubectl patch nektartunnel "$name" --type=json -p '[{"op":"add","path":"/metadata/finalizers/-","value":"test.nektar.dvzr.io/hold"}]'
}

release_tunnel() {
    kubectl patch nektartunnel "$name" --type=json -p '[{"op":"test","path":"/metadata/finalizers/0","value":"test.nektar.dvzr.io/hold"},{"op":"remove","path":"/metadata/finalizers/0"}]'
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

nodes=$(kubectl get nodes -o json | jq -er '.items[].metadata.name')
clean_hosts
global_filters() {
    for node in $nodes; do docker exec "$node" cat /proc/sys/net/ipv4/conf/all/rp_filter; done
}
rp_filter=$(global_filters)
fixture=$(kubectl get nodes -o json | jq -c '
    {Nodes:[.items[].status.addresses[]|select(.type=="InternalIP").address],Gateways:[{
        ID:"tgw-0123456789abcdef0",Transport:"tgw-attach-0123456789abcdef0",
        CIDR:"198.18.30.0/24",Router:"198.18.30.10",ASN:64512,
        Subnets:["subnet-01","subnet-02","subnet-03"],
        Tables:[range(1;5)|"tgw-rtb-0000000000000000\(.)"],LoseResponses:true}]}')
start_simulator() {
    system run connect --image=nektar-tgw-simulator:dev --image-pull-policy=Never \
        --restart=Never --port=8080 --expose --env="NEKTAR_FIXTURE=$1"
    system wait --for=condition=Ready pod/connect --timeout=45s
}

. ./tests/e2e/routing.sh
gateway=$(kubectl create --dry-run=client -f dev/scenarios/gateway.yaml -o json)
if [ "$1" = test ]; then
    . ./tests/e2e/services.sh
    publication
fi
kubectl apply -f dev/scenarios/loadbalancer.yaml
kubectl wait --for=jsonpath='{.status.loadBalancer.ingress[0].ip}'="$vip" service/echo --timeout=1m
gateway=$(echo "$gateway" | jq -c '.spec.services.addresses=["LoadBalancerIP"]')
if [ "$1" = reliability ]; then
    . ./tests/e2e/reliability.sh
    exit
fi

# One foreign peer wins the first /29 between discovery and creation.
# Exercise automatic allocation and observe the default routing unchanged.
start_simulator "$(echo "$fixture" | jq -c '.Gateways[0].Collide=true')"
echo "$gateway" | jq 'del(.spec.aws.transitGatewayConnect.insidePool, .spec.aws.transitGatewayConnect.routeTables)' | kubectl create -f -
kubectl wait --for=condition=HostsObserved nektargateway/lab --timeout=120s
kubectl get nektargateway lab -o json | jq -e '
    .status.attachments[0] | .association=="tgw-rtb-00000000000000001" and .propagation==[.association]' >/dev/null
inventory | jq -e '
    .PeerCreates==2 and (.Peers|length)==3 and ([.Peers[].Inside]|unique|length)==3' >/dev/null
foreign=$(inventory | jq -ce '[.Attachments[],.Peers[]|select(.Tags==null)] | select(length==2)')
if [ "$(echo "$nodes" | wc -l)" -eq 10 ]; then
    # A second audience can use the same candidates but cannot reuse a node.
    echo "$gateway" | jq '.metadata.name="other" | del(.spec.aws.transitGatewayConnect.insidePool,.spec.services)' | kubectl create -f -
    kubectl wait --for=condition=HostsObserved nektargateway/other --timeout=90s
    assignments | jq -e '[.[].spec.nodeRef.uid] | unique | length==4' >/dev/null
    kubectl patch nektargateway other --type=merge -p '{"spec":{"placement":{"mode":"All","replicas":null}}}'
    kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=PlacementBlocked nektargateway/other --timeout=45s
    kubectl delete nektargateway other --timeout=90s
    echo "Verified distinct gateway nodes for two routing audiences"
fi

# Hold the deletion window before a manually deleted Tunnel can be recreated.
tunnel=$(kubectl get nektartunnels -o json | jq -ce '.items[0]')
worker_node=$(echo "$tunnel" | jq -r .spec.nodeRef.name)
name=$(echo "$tunnel" | jq -r .metadata.name)
device=$(echo "$tunnel" | jq -r .status.interface)
hold_tunnel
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
release_tunnel
kubectl delete nektargateway lab --timeout=90s
clean_hosts
inventory | jq -e --argjson before "$foreign" '.Attachments + .Peers == $before' >/dev/null
expect_empty kubectl get nektaraddressleases -o name
system delete pod/connect service/connect
echo "Verified automatic allocation after a collision, default routing and foreign ownership"

start_simulator "$fixture"
echo "$gateway" | jq '.spec.aws.transitGatewayConnect.routeTables.propagation[1]="tgw-rtb-fffffffffffffffff"' | kubectl create -f -
kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=InvalidRouteTables nektargateway/lab --timeout=45s
kubectl delete nektargateway lab --timeout=30s
inventory | jq -e '.AttachmentCreates == 0 and .PeerCreates == 0' >/dev/null

routing_ready() {
    inventory | jq -e --argjson count "$1" '
        (.Attachments|length)==$count and all(.Attachments[];
            .Association=="tgw-rtb-00000000000000002" and
            (.Propagation|sort)==["tgw-rtb-00000000000000003","tgw-rtb-00000000000000004"])' >/dev/null &&
    kubectl get nektargateway lab -o json | jq -e --argjson count "$1" '
        (.status.attachments|length)==$count and all(.status.attachments[];
            .association=="tgw-rtb-00000000000000002" and
            .propagation==["tgw-rtb-00000000000000003","tgw-rtb-00000000000000004"])' >/dev/null
}
first_create() {
    inventory | jq -e '.AttachmentCreates == 1' >/dev/null
}

# Validate return networks against live outer addresses before creating anything.
outer=$(echo "$fixture" | jq -r '.Nodes[0]')
echo "$gateway" | jq --arg outer "$outer" '.spec.returnCIDRs=[$outer+"/32"] | .spec.placement.mode="All" | del(.spec.placement.replicas)' | kubectl create -f -
kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=InvalidReturnNetworks nektargateway/lab --timeout=45s
kubectl delete nektargateway lab --timeout=30s
inventory | jq -e '.AttachmentCreates == 0 and .PeerCreates == 0' >/dev/null

# This pool contains one reserved /29. Reject the two-node request before
# making any EC2 writes, then allow the unprovisioned Gateway to be deleted.
echo "$gateway" | jq '.spec.aws.transitGatewayConnect.insidePool="169.254.0.0/28"' | kubectl create -f -
kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=CapacityBlocked nektargateway/lab --timeout=60s
kubectl delete nektargateway lab --timeout=30s
inventory | jq -e '.AttachmentCreates == 0 and .PeerCreates == 0' >/dev/null

# Change leaders between a committed create with a lost response and discovery.
previous=$(leader)
echo "$gateway" | jq '.spec.aws.transitGatewayConnect.insidePool="169.254.100.0/28"' | kubectl create -f -
wait_for first_create
system delete pod "$(leader_pod "$previous")"
wait_for changed_leader
system rollout status deployment/nektar-controller --timeout=90s
kubectl wait --for=condition=HostsObserved nektargateway/lab --timeout=120s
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
kubectl wait --for=condition=AssignmentsResolved=Unknown nektargateway/lab --timeout=90s
[ "$(assignments)" = "$before" ]
system expose pod connect --port=8080
kubectl wait --for=condition=HostsObserved nektargateway/lab --timeout=90s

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
    link_index 203.0.113.0/24 >/dev/null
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

# This other allocated LoadBalancer must never enter the router's BGP table.
kubectl patch ciliumloadbalancerippool echo --type=json -p '[{"op":"add","path":"/spec/blocks/-","value":{"cidr":"198.51.100.11/32"}}]'
kubectl get service echo -o json | jq '
    {apiVersion,kind,metadata:{name:"private",labels:{app:"echo"}},spec} |
    del(.spec.clusterIP,.spec.clusterIPs)' | kubectl create -f -
kubectl wait --for=jsonpath='{.status.loadBalancer.ingress[0].ip}'=198.51.100.11 service/private --timeout=1m
expect_empty kubectl get ciliumbgpadvertisements -o name
. ./dev/scenarios/ecmp.sh

# A blocked expansion must still withdraw a current host failure.
kubectl patch nektargateway lab --type=merge -p '{"spec":{"placement":{"replicas":11}}}'
kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=PlacementBlocked nektargateway/lab --timeout=45s
worker ip route add 192.0.2.0/24 dev "$device" proto static
kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="HostObserved")].reason}'=OwnershipConflict "nektartunnel/$name" --timeout=45s
healthy_only() {
    router birdc show route count | grep -q '^2 of 2 routes for 1 networks ' &&
        router ip -j route show exact "$vip/32" | jq -e --arg failed "$inside" '
            length==1 and .[0].gateway!=null and .[0].gateway!=$failed' >/dev/null
}
wait_for healthy_only
docker exec "$client" curl -fsS --max-time 2 "http://$vip:8080/hostname" | grep -Fxq echo
worker ip route del 192.0.2.0/24 dev "$device"
kubectl wait --for=condition=HostObserved "nektartunnel/$name" --timeout=45s
echo "Verified withdrawal of only the failed host while placement is blocked"

# Revoke publication while placement is blocked. The Service itself keeps
# its original label, so Cilium cannot mask an obsolete Gateway selector.
kubectl patch nektargateway lab --type=merge -p '{"spec":{"services":{"selector":{"matchLabels":{"expose":"other"}}}}}'
kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=PlacementBlocked nektargateway/lab --timeout=45s
wait_for prefixes
expect_empty kubectl get ciliumbgpadvertisement -o name
[ "$(assignments)" = "$before" ]
kubectl patch nektargateway lab --type=merge -p "$(echo "$gateway" | jq -c '{spec:{placement:{replicas:2},services:.spec.services}}')"
wait_for advertised 4
if [ "$(echo "$nodes" | wc -l)" -gt 2 ]; then
    kubectl patch nektargateway lab --type=merge -p '{"spec":{"placement":{"replicas":3},"services":null}}'
    kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=CapacityBlocked nektargateway/lab --timeout=45s
    wait_for prefixes
    expect_empty kubectl get ciliumbgpadvertisement -o name
    [ "$(assignments)" = "$before" ]
    kubectl patch nektargateway lab --type=merge -p "$(echo "$gateway" | jq -c '{spec:{placement:{replicas:2},services:.spec.services}}')"
    wait_for advertised 4
fi
echo "Verified withdrawal during blocked placement and recovery"

# Hold a live route independently of the managed advertisement.
hold_route() {
    peer=$(echo "$tunnel" | jq -r .spec.aws.connectPeerID)
    lease=$(kubectl get nektaraddressleases -o json | jq -er --arg id "$peer" '.items[] | select(.status.connectPeerID == $id) | .metadata.name')
    instance=nektar-$(kubectl get nektaraddresslease "$lease" -o jsonpath='{.metadata.uid}')
    kubectl get ciliumbgpadvertisement "$instance" -o json | jq '
        {apiVersion,kind,metadata:{name:"hold-route",labels:.metadata.labels},spec}' | kubectl create -f -
}

held_route() (
    name=$(echo "$tunnel" | jq -r .metadata.name)
    inside=$(echo "$tunnel" | jq -r .spec.gre.localAddress)
    kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=WaitingForRoutes nektargateway/lab --timeout=60s
    kubectl wait --for=delete "ciliumbgpadvertisement/$instance" --timeout=30s
    routes=$(router birdc show route all)
    echo "$routes" | awk -v ip="$inside" '$1=="bgp_next_hop:" && $2==ip {found=1} END {exit !found}'
    aggregate=nektar-node-$(echo "$tunnel" | jq -r .spec.nodeRef.uid)
    kubectl get ciliumbgpclusterconfig "$aggregate" -o json | jq -e --arg instance "$instance" '
        any(.spec.bgpInstances[]; .name==$instance)' >/dev/null
    [ "$(kubectl get nektartunnel "$name" -o jsonpath='{.spec.desiredState}')" = Present ]
)

# The Agent must not delete even its own link if that would destroy foreign
# state. Hold the peer and its address lease until cleanup can be confirmed.
hold_route
kubectl delete nektaraddresslease "$lease" --wait=false
worker ip route add 192.0.2.0/24 dev "$device" proto static
kubectl delete nektargateway lab --wait=false
held_route
kubectl delete ciliumbgpadvertisement hold-route
# Observe withdrawal of the blocked path before allowing GRE cleanup.
path_withdrawn() {
    routes=$(router birdc show route all) || return 1
    echo "$routes" | awk -v ip="$inside" '$1 == "bgp_next_hop:" && $2 == ip {exit 1}'
}
wait_for path_withdrawn
worker ip link show "$device" >/dev/null
wait_for removal_blocked
worker ip route show proto static dev "$device" | grep -q '^192.0.2.0/24 '
inventory | jq -e --arg id "$peer" 'any(.Peers[]; .ID == $id and .State == "available")' >/dev/null
[ "$(kubectl get nektaraddresslease "$lease" -o jsonpath='{.status.connectPeerID}')" = "$peer" ]
worker ip route del 192.0.2.0/24 dev "$device"
kubectl wait --for=delete nektargateway/lab --timeout=90s
[ "$(kubectl get nektartunnels -o name)" = nektartunnel.nektar.dvzr.io/stale ]
expect_empty kubectl get nektaraddressleases -o name
inventory | jq -e '
    .AttachmentCreates == 1 and .PeerCreates == 2 and
    (.Attachments | length == 0) and (.Peers | length == 0)
' >/dev/null
clean_hosts
[ "$rp_filter" = "$(global_filters)" ]
kubectl patch nektartunnel stale --type=merge -p '{"metadata":{"finalizers":[]}}'
wait_for prefixes
wait_for sessions 0
stop_bgp
expect_empty kubectl get ciliumbgpclusterconfigs,ciliumbgppeerconfigs,ciliumbgpadvertisements,ciliumbgpnodeconfigs -o name
kubectl delete nektartunnel stale
kubectl delete service private
kubectl patch ciliumloadbalancerippool echo --type=json -p '[{"op":"remove","path":"/spec/blocks/1"}]'
echo "Verified ownership-safe teardown with no duplicate creates"

if [ "$(echo "$nodes" | wc -l)" -eq 10 ]; then
    . ./tests/e2e/placement.sh
fi
system delete pod/connect service/connect
if [ "$(echo "$nodes" | wc -l)" -eq 10 ]; then
    . ./tests/e2e/shared.sh
fi
