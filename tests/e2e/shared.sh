# Two TGWs share the node VPC. Start on distinct pairs so that each
# external router can be checked independently of placement on a shared host.
sh dev/peer.sh -partner 198.18.40 198.18.50
dual=$(echo "$fixture" | jq -c '
    .Gateways[0].LoseResponses=false |
    .Gateways+=[{ID:"tgw-0123456789abcdef1",Transport:"tgw-attach-0123456789abcdef1",
        CIDR:"198.18.50.0/24",Router:"198.18.50.10",ASN:64513,
        Subnets:["subnet-11","subnet-12","subnet-13"],
        Tables:[range(1;5)|"tgw-rtb-1000000000000000\(.)"]}]')
start_simulator "$dual"
examples

# Use the actual IDs and route tables of the selected side.
intent() {
    echo "$gateway" | jq -c --arg name "$gw" --argjson pair "$1" --argjson dual "$dual" \
        --argjson a "$corporate" --argjson b "$partner_services" --arg net "$client_net.0/24" '
        ($name=="lab") as $first | $dual.Gateways[if $first then 0 else 1 end] as $g |
        .metadata.name=$name | .spec.returnCIDRs=[$net] |
        .spec.placement.nodeSelector.matchExpressions=[{key:"kubernetes.io/hostname",operator:"In",values:$pair}] |
        .spec.services=(if $first then $a else $b end) |
        .spec.aws.transitGatewayConnect={transitGatewayID:$g.ID,transportAttachmentID:$g.Transport,
            insidePool:"169.254.100.0/28",routeTables:{association:$g.Tables[1],propagation:$g.Tables[2:]}}'
}

connect_side() (
    side "$1"
    intent "$2" | jq --arg mode "${3:-Fixed}" --argjson asn "${4:-65010}" '
        .spec.bgp.localASN=$asn | .spec.placement.mode=$mode |
        if $mode=="All" then del(.spec.placement.replicas) else . end' | kubectl create -f -
    kubectl wait --for=condition=HostsObserved "nektargateway/$gw" --timeout=120s
    start_bgp
    wait_for sessions 4
)

check_side() (
    side "$1"
    shift
    active_peers=$(active)
    wait_for prefixes "$@"
    echo "$gw received $(router birdc show route | awk '/^[0-9]+\./ {print $1}')"
    for vip do traffic 2; done
    isolation 2 : echo "$@"
)

remove_side() (
    side "$1"
    kubectl delete nektargateway "$gw" --wait=false
    if [ "${2:-}" = hold ]; then
        held_route
        previous=$(leader)
        system delete pod "$(leader_pod "$previous")"
        wait_for changed_leader
        held_route
        partner_unchanged
        kubectl delete ciliumbgpadvertisement hold-route
    fi
    kubectl wait --for=delete "nektargateway/$gw" --timeout=120s
    wait_for prefixes
    wait_for sessions 0
    stop_bgp
)

# Run all three client probes from before the operation until it completes.
monitor() (
    side "$1"
    mode=$2
    shift 2
    docker exec "$client" sh -ec 'rm -f /tmp/stop /tmp/nektar-ready-*'
    trap 'docker exec "$client" touch /tmp/stop' EXIT
    docker exec -i "$client" python3 - "$common" "$mode" --single-client <tests/e2e/traffic.py &
    pid=$!
    wait_for docker exec "$client" sh -ec 'test -f /tmp/nektar-ready-tcp && test -f /tmp/nektar-ready-persistent && test -f /tmp/nektar-ready-udp'
    ("$@")
    docker exec "$client" touch /tmp/stop
    wait "$pid"
    echo "Verified $mode traffic from $gw to $common"
    trap - EXIT
)

workers=$(kubectl get nodes -o json | jq -c '[.items[].metadata.name | select(.!="nektar-control-plane")] | sort')
pair=$(echo "$workers" | jq -c '.[:2]')
connect_side lab "$pair"
connect_side partner "$(echo "$workers" | jq -c '.[2:4]')"
inventory | jq -e '(.Attachments | map(.Gateway) | unique | length)==2 and
    (.Peers | group_by(.Gateway) | map(length))==[2,2]' >/dev/null
check_side lab "$common" "$orders" "$metrics"
check_side partner "$common" "$partner"

monitor partner steady remove_side lab
remove_side partner

# Both routers now use the same pair of nodes. Two /29 slots force
# the allocator to reuse each block on the opposite host.
shared() {
    inventory | jq -e '(.Attachments|length)==2 and
        (.Peers|group_by(.Gateway)|map(length))==[2,2] and
        (.Peers|group_by(.Outer)|map(map(.Inside)|unique|length))==[2,2]' >/dev/null
    kubectl get nektaraddressleases -o json | jq -e --argjson pair "$pair" '
        (.items | length)==4 and ([.items[].spec.nodeRef.name] | unique)==$pair' >/dev/null
    kubectl get ciliumbgpclusterconfigs -o json | jq -e '
        (.items|length)==2 and all(.items[];
            (.metadata.ownerReferences|length)==2 and
            (.metadata.ownerReferences|map("nektar-"+.uid)|sort)==(.spec.bgpInstances|map(.name)|sort))' >/dev/null
    kubectl get nektartunnels,ciliumbgppeerconfigs,ciliumbgpadvertisements -o json | jq -e '
        (.items|group_by(.kind)|map(length))==[4,4,4]' >/dev/null
    for node in $(echo "$pair" | jq -r '.[]'); do
        docker exec "$node" ip -j route show proto 197 | jq -e '
            [.[]|select(.dst=="203.0.113.0/24" or .dst=="198.18.40.0/24")|.dev]|unique|length==2' >/dev/null
    done
}

# Match each attachment to the exact association and propagation set.
partner_unchanged() {
    inventory | jq -e --argjson dual "$dual" --arg held "${1:-}" '
        .Attachments as $attachments |
        ($attachments | length)==2 and all($dual.Gateways[]; . as $g |
            [$attachments[] | select(.Gateway==$g.ID)] |
            length==1 and .[0].Association==$g.Tables[1] and
            (.[0].Propagation|sort)==($g.Tables[2:] - [$held] | sort) and
            (.[0].Disabling // "")==(if $held==$g.Tables[3] then $held else "" end))' >/dev/null
    [ "$before" = "$(witness partner)" ]
}

# Compare cloud and host identities and session start times, not just counts.
witness() (
    side "$1"
    paths=4
    active_peers=$(active)
    if [ "$gw" = lab ]; then
        prefixes "$common" "$orders" "$metrics" || exit 1
    else
        prefixes "$common" "$partner" || exit 1
    fi
    snapshot=$(kubectl get nektartunnels,ciliumbgpnodeconfigs -o json | jq -ceS --argjson peers "$active_peers" '
        [.items[] | select(.kind=="NektarTunnel") | . as $t |
            select(any($peers[]; .ID==$t.spec.aws.connectPeerID and .NodeUID==$t.spec.nodeRef.uid
                and .GatewayUID==$t.spec.gatewayRef.uid)) |
            [.spec.nodeRef.name,.status.interface,.spec.gre.localAddress,.status.mtu,.metadata.uid]] as $links |
        [.items[].status.bgpInstances[]?|select(.name|IN($peers[]|"nektar-"+.Lease)) | . as $instance |
            .peers[]|select(.peeringState=="established" and .establishedTime!=null)|
            [$instance.name,.name,.establishedTime]] as $sessions |
        select(($sessions|length)==4 and ($links|length)==2) | [$peers,($links|sort),($sessions|sort)]') || exit 1
    echo "$snapshot"
    echo "$snapshot" | jq -r '.[1][] | .[:4] | @tsv' |
    while read -r worker_node device inside mtu; do
        link_index "$client_net.0/24" || exit 1
    done
)

peer_fault() (
    active_peers=$(active)
    dev=$(echo "$active_peers" | jq -r '.[0].Device')
    vip=$orders
    trap 'router birdc enable "${dev}_1"; router birdc enable "${dev}_2"' EXIT
    router birdc disable "${dev}_1"
    paths=3
    wait_for sessions 3
    wait_for prefixes "$common" "$orders" "$metrics"
    partner_unchanged
    traffic 2
    router birdc disable "${dev}_2"
    wait_for sessions 2
    paths=2
    wait_for prefixes "$common" "$orders" "$metrics"
    partner_unchanged
    traffic 1
    router birdc enable "${dev}_1"
    router birdc enable "${dev}_2"
    trap - EXIT
    paths=4
    wait_for sessions 4
    wait_for prefixes "$common" "$orders" "$metrics"
    partner_unchanged
    traffic 2
)

exercise_lab() (
    side lab
    active_peers=$(active)
    monitor lab recover peer_fault
    kubectl -n payments label service api nektar.dvzr.io/corporate-
    wait_for prefixes "$orders" "$metrics"
    partner_unchanged
    kubectl -n payments label service api nektar.dvzr.io/corporate=true
    wait_for prefixes "$common" "$orders" "$metrics"

    attachment=$(echo "$active_peers" | jq -r '.[0].Attachment')
    disable_propagation "$attachment" true
    wait_for prefixes
    partner_unchanged "$(echo "$dual" | jq -r '.Gateways[0].Tables[3]')"
    disable_propagation "$attachment" false
    wait_for prefixes "$common" "$orders" "$metrics"
    vip=$common
    traffic 2
    tunnel=$(kubectl get nektartunnels -o json | jq -ce 'first(.items[]|select(.spec.gatewayRef.name=="lab"))')
    partner_unchanged
    hold_route
    remove_side lab hold
)

# A rejected second gateway must leave no cloud resources behind.
rejected() (
    side partner
    intent "$pair" | jq '.spec.returnCIDRs=["203.0.113.128/25"]' | kubectl create -f -
    kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="AssignmentsResolved")].reason}'=InvalidReturnNetworks \
        nektargateway/partner --timeout=45s
    inventory | jq -e '(.Attachments|length)==1 and (.Peers|length)==2' >/dev/null
    kubectl delete nektargateway partner --timeout=30s
)

connect_side lab "$pair"
rejected
connect_side partner "$pair" All

# Make A's underlay recurse through B. A must reject the path and B
# must preserve the foreign route until we remove it.
(
    worker_node=$(echo "$pair" | jq -r '.[0]')
    links=$(kubectl get nektartunnels --field-selector "spec.nodeRef.name=$worker_node" -o json)
    other=$(echo "$links" | jq -er '.items[]|select(.spec.gatewayRef.name=="partner")|.status.interface')
    target=$(echo "$links" | jq -ce '.items[]|select(.spec.gatewayRef.name=="lab")')
    outer=$(echo "$target" | jq -r .spec.aws.transitGatewayOuterAddress)
    source_ip=$(echo "$target" | jq -r .spec.aws.applianceOuterAddress)
    worker ip route add "$outer/32" dev "$other" table 198
    trap 'worker ip rule del pref 98 from "$source_ip" to "$outer" table 198; worker ip route del "$outer/32" dev "$other" table 198' EXIT
    worker ip rule add pref 98 from "$source_ip" to "$outer" table 198
    worker ip route get "$outer" | grep -q "dev eth0"
    worker ip route get "$outer" from "$source_ip" | grep -q "dev $other"
    kubectl wait --for=jsonpath='{.status.conditions[?(@.type=="HostObserved")].reason}'=OwnershipConflict \
        "nektartunnel/$(echo "$target" | jq -r .metadata.name)" --timeout=45s
)
kubectl wait --for=condition=HostObserved nektartunnels --all --timeout=60s
check_side lab "$common" "$orders" "$metrics"
check_side partner "$common" "$partner"
shared
before=$(witness partner)
monitor partner steady exercise_lab
[ "$before" = "$(witness partner)" ]

# Re-add A with a distinct ASN. B must keep both original sessions per node.
connect_side lab "$pair" All 65020
check_side lab "$common" "$orders" "$metrics"
check_side partner "$common" "$partner"
shared
partner_unchanged
before=$(witness lab)
monitor lab steady remove_side partner
[ "$before" = "$(witness lab)" ]
remove_side lab
echo "Verified independent failover, recovery and withdrawal on shared gateway nodes"
clean_hosts
[ "$rp_filter" = "$(global_filters)" ]
expect_empty kubectl get nektaraddressleases,nektartunnels,ciliumbgpclusterconfigs,ciliumbgppeerconfigs,ciliumbgpadvertisements,ciliumbgpnodeconfigs -o name
inventory | jq -e '(.Attachments|length)==0 and (.Peers|length)==0' >/dev/null
system delete pod/connect service/connect
delete_examples
echo "Verified independent Transit Gateway routes and clients on one VPC"
