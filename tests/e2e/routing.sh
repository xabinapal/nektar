# Sourced by tests/e2e/operator.sh. Build the external half of GRE and BGP
# from simulator inventory, independently of the Agent's observations.
# Join the current gateway's leases to the simulator's independent observations.
# A peer keeps its interface and BIRD protocol names when siblings change.
active() {
    uid=$(kubectl get nektargateway "$gw" -o jsonpath='{.metadata.uid}') || return 1
    leases=$(kubectl get nektaraddressleases -o json | jq -c --arg uid "$uid" '
        [.items[]|select(.spec.gatewayRef.uid==$uid and .status.connectPeerID!=null)]') || return 1
    inventory | jq -ce --argjson leases "$leases" '
        [.Peers[]? as $peer | $leases[] |
          select(.status.connectPeerID==$peer.ID and .spec.connectAttachmentID==$peer.Attachment
            and .spec.applianceOuterAddress==$peer.Outer and .spec.insideCIDR==$peer.Inside
            and $peer.State=="available" and ($peer.Neighbors|length)==2) |
          $peer+{Device:("gre"+$peer.ID[-8:]),Lease:.metadata.uid,
            NodeUID:.spec.nodeRef.uid,GatewayUID:.spec.gatewayRef.uid}] | sort_by(.ID)'
}

sync_bgp() {
    peers=$(active) || return 1
    [ "$peers" != "[]" ] || return 1
    [ "$peers" != "${active_peers:-}" ] || return 0
    configure_bgp || return 1
    active_peers=$peers
}

# Polling suppresses errexit. Propagate every failure and keep router
# variables out of the scenario calling sync_bgp.
configure_bgp() (
    if [ -n "${active_peers:-}" ]; then
        removed=$(echo "$active_peers" | jq -r --argjson current "$peers" '
            .[] | select(.ID | IN($current[].ID) | not) | .Device') || return 1
        for dev in $removed; do
            router sh -ec 'if [ -e "/sys/class/net/$1" ]; then ip link del "$1"; fi' sh "$dev" || return 1
        done
    fi
    config=$(sed "s/^router id .*/router id $client_net.2;/" dev/bird.conf) || return 1
    links=$(echo "$peers" | jq -er '.[] |
        [.Device,.Router,.Outer,.Neighbors[0].Local,.Neighbors[].Remote,.Neighbors[0].ASN,.Neighbors[0].RemoteASN] | @tsv') || return 1
    while read -r dev local_ip remote_ip neighbor first second peer_asn local_asn; do
        router sh -ec '
            if [ ! -e "/sys/class/net/$1" ]; then
                ip tunnel add "$1" mode gre local "$2" remote "$3"
            fi
            ip addr replace "$4/29" dev "$1"
            ip addr replace "$5/29" dev "$1"
            ip link set "$1" up
        ' sh "$dev" "$local_ip" "$remote_ip" "$first" "$second" || return 1
        number=0
        for ip in "$first" "$second"; do
            number=$((number+1))
            config="$config
protocol bgp ${dev}_$number from cilium { local $ip as $local_asn; neighbor $neighbor as $peer_asn; }"
        done
    done <<EOF
$links
EOF
    printf '%s\n' "$config" | docker exec -i "$edge" sh -ec 'cat > /etc/bird.conf' || return 1
    if [ "${domains:-}" = active ]; then
        router cp /etc/bird.conf /etc/nektar-base.conf || return 1
        configure_tables || return 1
    elif [ -n "${active_peers:-}" ]; then
        router bird -p && router birdc configure || return 1
    fi
)

start_bgp() {
    active_peers=
    sync_bgp
    first_device=$(echo "$active_peers" | jq -er '.[0].Device')
    peer_one=${first_device}_1
    peer_two=${first_device}_2
    if [ "${1:-}" = initial ]; then
        check_tunnels
        # The first peer has never established its second session.
        router sed -i "/protocol bgp $peer_two /s/{/{ disabled;/" /etc/bird.conf
    fi
    router bird -p
    router bird
}

stop_bgp() {
    router birdc down
    for dev in $(router ip -j link | jq -r '.[].ifname | select(test("^gre[0-9a-f]{8}$"))'); do
        router ip link del "$dev"
    done
    active_peers=
}

# Verify all BGP prefixes before the export filter, then every Linux next hop.
prefixes() (
    routes=$(router birdc show route) || return 1
    actual=$(echo "$routes" | awk '/^[0-9]+\./ {print $1}' | sort)
    expected=$(for ip do echo "$ip/32"; done | sort)
    [ "$actual" = "$expected" ] || return 1
    count=$(router birdc show route count) || return 1
    total=$(($# * ${paths:-4}))
    echo "$count" | grep -q "^$total of $total routes for $# networks " || return 1

    # A two-session fault leaves only the second peer. All other checks
    # require every active peer with equal weight.
    installed=$(router ip -j route show proto bird) || return 1
    echo "$installed" | jq -es --arg want "$expected" --argjson peers "${active_peers:-[]}" --argjson sessions "${paths:-4}" '
        length==1 and (.[0] | type=="array" and
            (map(.dst | if contains("/") then . else .+"/32" end) | sort | join("\n"))==$want and
            all(.[];
                if $sessions==2 then
                    ($peers|length)==2 and .dev==$peers[1].Device and .gateway==$peers[1].Neighbors[0].Local
                else
                    ($peers|length)==($sessions/2|ceil) and
                    (.nexthops // [] | map([.dev,.gateway,.weight]) | sort)==
                    ($peers | map([.Device,.Neighbors[0].Local,1]) | sort)
                end))' >/dev/null
)

# The Gateway reports distinct peers and individual neighbor addresses.
coverage() {
    kubectl get nektargateway "$gw" -o json | jq -e --argjson paths "$1" --argjson sessions "$2" '
        .status.observedGeneration == .metadata.generation and
        (.status.services | length == 1) and any(.status.services[]; .namespace=="default" and
            .name=="echo" and .addressType=="LoadBalancerIP" and .configuredPaths==$paths) and
        ([.status.bgp[]?.established[]?] | length == $sessions)
    ' >/dev/null
}

# Exercise the simulator's effective propagation with separate Linux routing
# tables. Route each client source through its table for every Service.
isolation() (
    set -eu
    expected_paths=$1
    exercise_routes=$2
    expected_backends=$3
    shift 3
    destinations=$(printf '%s/32\n' "$@" | paste -sd, -)
    client() { docker exec "$client" "$@"; }
    cleanup() {
        router cp /etc/nektar-base.conf /etc/bird.conf
        router birdc configure
        for n in 1 2 3 4; do
            router ip rule del pref "10$n"
            router ip route del unreachable default table "10$n"
            client ip addr del "$client_net.1$n/32" dev eth0
        done
    }
    configure_tables() {
        snapshot=$(inventory) || return 1
        router cp /etc/nektar-base.conf /etc/bird.conf || return 1
        for n in 1 2 3 4; do
            table=$(echo "$snapshot" | jq -er --argjson n "$n" --arg router "$(echo "$active_peers" | jq -r '.[0].Router')" '
                .Gateways[] | select(.Router==$router) | .Tables[$n-1]') || return 1
            hops=$(echo "$snapshot" | jq -r --arg table "$table" '
                [.Attachments[]|select(.Propagation|index($table))|.ID] as $allowed |
                [.Peers[]|select(.Attachment|IN($allowed[]))|.Neighbors[0].Local] | join(", ")') || return 1
            filter=none
            if [ -n "$hops" ]; then filter="where gw ~ [ $hops ]"; fi
            router sh -ec 'echo "$1" >> /etc/bird.conf' sh "
                ipv4 table domain$n;
                protocol pipe {
                    table master4; peer table domain$n;
                    import none; export $filter;
                }
                protocol kernel {
                    kernel table 10$n; scan time 1; merge paths on;
                    ipv4 { table domain$n; import none; export where net ~ [ $destinations ]; };
                }" || return 1
        done
        router bird -p || return 1
        router birdc configure
    }
    router cp /etc/bird.conf /etc/nektar-base.conf
    trap cleanup EXIT
    for n in 1 2 3 4; do
        client ip addr add "$client_net.1$n/32" dev eth0
        router ip route add unreachable default table "10$n"
        router ip rule add pref "10$n" from "$client_net.1$n" table "10$n"
    done
    domains=active
    configure_tables
    isolated() {
        router ip -j route show table "$1" match "$vip/32" | jq -e 'length==1 and .[0].type=="unreachable" and .[0].dst=="default"' >/dev/null
    }
    installed() {
        router ip -j route show table "$1" exact "$vip/32" | jq -e --argjson count "$2" '
            length==1 and .[0].protocol=="bird" and (.[0].nexthops|length==$count and all(.[]; .weight==1))' >/dev/null
    }
    for vip do
        for n in 3 4; do wait_for installed "10$n" "$expected_paths"; done
        for n in 1 2; do isolated "10$n" || exit 1; done
        docker exec -i "$client" python3 - "$vip" isolation "$client_net" "$expected_backends" <tests/e2e/traffic.py || exit 1
        echo "Verified TCP and UDP isolation for $vip across four routing tables with $expected_paths paths"
    done
    "$exercise_routes"
)

disable_propagation() (
    table=$(kubectl get nektargateway "$gw" -o jsonpath='{.spec.aws.transitGatewayConnect.routeTables.propagation[1]}')
    endpoint=$(system get pod connect -o jsonpath='{.status.podIP}')
    docker exec nektar-control-plane curl -fsS "http://$endpoint:8080/" \
        -d "Action=DisableTransitGatewayRouteTablePropagation&Version=2016-11-15&TransitGatewayAttachmentId=$1&TransitGatewayRouteTableId=$table&Hold=$2" >/dev/null
)

# Remove a required propagation from one live attachment. Other attachments
# must carry the same VIP while the Controller detects and repairs the drift.
routing_drift() (
    set -eu
    attachment=$(inventory | jq -er '.Attachments[0].ID')
    ads() {
        kubectl get ciliumbgpadvertisements -o json | jq -c '
            [.items[] | {key:.metadata.ownerReferences[0].uid,value:.metadata.uid}] | from_entries'
    }
    original=$(ads)
    affected=$(kubectl get nektaraddressleases -o json | jq -ce --arg id "$attachment" '
        [.items[]|select(.spec.connectAttachmentID==$id)|.metadata.uid] | select(length>0)')
    survivors=$(echo "$original" | jq -c --argjson affected "$affected" 'delpaths($affected|map([.]))')
    paths() {
        for table in 103 104; do
            router ip -j route show table "$table" exact "$vip/32" | jq -e --argjson want "$1" '
                length==1 and (.[0].nexthops|map(.gateway)|sort)==$want' >/dev/null || return 1
        done
    }
    remaining=$(inventory | jq -c --arg id "$attachment" '[.Peers[]|select(.Attachment!=$id)|.Neighbors[0].Local]|sort')
    all=$(inventory | jq -c '[.Peers[].Neighbors[0].Local]|sort')
    trap 'docker exec "$client" touch /tmp/stop' EXIT
    docker exec "$client" sh -ec '
        rm -f /tmp/stop
        count=0
        while [ ! -e /tmp/stop ]; do
            curl -fsS --interface 203.0.113.13 --max-time 2 "http://$1:8080/hostname" | grep -q "^local-"
            printf hostname | socat -t 2 - "UDP4:$1:8080,bind=203.0.113.13,readbytes=6" | grep -q "^local-"
            count=$((count+1))
            sleep 0.1
        done
        echo "$count consecutive TCP and UDP requests each during routing repair"
        [ "$count" -gt 0 ]
    ' sh "$vip" &
    pid=$!
    # Keep EC2 in disabling until the exact affected ads and next hops disappear.
    disable_propagation "$attachment" true
    configure_tables
    restricted() {
        ads | jq -e --argjson keep "$survivors" '.==$keep' >/dev/null && paths "$remaining"
    }
    wait_for restricted
    disable_propagation "$attachment" false
    wait_for routing_ready 3
    configure_tables
    recovered() {
        ads | jq -e --argjson before "$original" --argjson keep "$survivors" '
            keys==($before|keys) and (to_entries|all(. as $ad |
                (($before[$ad.key]==$ad.value) == ($keep|has($ad.key)))))' >/dev/null && paths "$all"
    }
    wait_for recovered
    client curl -fsS --interface 203.0.113.14 --max-time 2 "http://$vip:8080/hostname" | grep -q '^local-'
    printf hostname | docker exec -i "$client" socat -t 2 - "UDP4:$vip:8080,bind=203.0.113.14,readbytes=6" | grep -q '^local-'
    docker exec "$client" touch /tmp/stop
    wait "$pid"
    trap - EXIT
)

traffic() (
    # Ignore BGP keepalives. Match requests and replies by protocol and client port.
    survivor=
    if [ "$1" -eq 1 ]; then
        survivor=$(router ip -j route show exact "$vip/32" | jq -er '.[0].dev')
    fi
    capture=$(mktemp .local/traffic.XXXXXX)
    marker=/tmp/${capture##*/}
    stop_capture() {
        router sh -ec 'kill -INT "$(cat "$1")"; rm -f "$1"' sh "$marker"
        wait "$pid"
    }
    # Only the headers matter. Short snapshots leave space for the whole
    # burst in the kernel buffer even when tcpdump falls behind.
    router timeout -s INT 180 sh -ec '
        echo $$ > "$1"
        exec tcpdump --immediate-mode -s 128 -pnnlt -i any "$2"
    ' sh "$marker" "host $vip and port 8080 and (udp or tcp[tcpflags] & tcp-syn != 0)" >"$capture" 2>&1 &
    pid=$!
    trap 'stop_capture || :; rm -f "$capture"' EXIT
    wait_for grep -q 'listening on any' "$capture"
    docker exec "$client" sh -ec '
        for i in $(seq 1 32); do
            curl -fsS --max-time 2 "http://$1:8080/hostname" | grep -Fxq "$2"
            printf hostname | socat -t 2 - "UDP4:$1:8080,readbytes=${#2}" | grep -Fxq "$2"
        done
    ' sh "$vip" "${2:-echo}"
    stop_capture
    trap 'rm -f "$capture"' EXIT
    awk -v paths="$1" -v survivor="$survivor" -v client="$client_net.3." -v service="$vip.8080" \
        -v first="$(echo "$active_peers" | jq -r '.[0].Device')" \
        -v second="$(echo "$active_peers" | jq -r '.[1].Device')" '
        /packets dropped by kernel/ && $1 != 0 { print; exit 1 }
        /^gre/ {
            if ($1 != first && $1 != second) exit 1
            if (survivor && $1 != survivor) exit 1
            if ($3 != "IP" || $5 != ">" || ($7 != "UDP," && $7 != "Flags")) exit 1
            proto = ($7 == "UDP," ? "udp" : "tcp")
            src = $4
            dst = $6
            sub(/:$/, "", dst)
            if ($2 == "Out") {
                if (dst != service || index(src, client) != 1 || substr(src, length(client)+1) !~ /^[0-9]+$/) exit 1
                # Retransmission on the same path still expects one reply.
                if ((proto, src) in sent && sent[proto, src] != $1) exit 1
                sent[proto, src] = $1
            } else {
                if ($2 != "In" || src != service || sent[proto, dst] != $1) exit 1
                delete sent[proto, dst]
                replies[proto, $1]++
            }
        }
        END {
            for (flow in sent) exit 1
            split("tcp udp", protocols)
            for (i = 1; i <= 2; i++) {
                p = protocols[i]
                a = replies[p, first] + 0
                b = replies[p, second] + 0
                print p, "replies on", first, a, second, b
                if (a + b != 32 || (a > 0) + (b > 0) != paths) exit 1
            }
        }
    ' "$capture"
)
