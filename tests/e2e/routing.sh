# Exercise the simulator's effective propagation with separate Linux routing
# tables. Only the VIP actually learned by BIRD can enter a client table.
isolation() (
    set -eu
    client() { docker exec nektar-client "$@"; }
    cleanup() {
        router cp /etc/nektar-base.conf /etc/bird.conf
        router birdc configure
        for n in 1 2 3 4; do
            router ip rule del pref "10$n"
            router ip route del unreachable default table "10$n"
            client ip addr del "203.0.113.1$n/32" dev eth0
        done
    }
    configure_tables() {
        snapshot=$(inventory)
        router cp /etc/nektar-base.conf /etc/bird.conf
        for n in 1 2 3 4; do
            table="tgw-rtb-0000000000000000$n"
            hops=$(echo "$snapshot" | jq -r --arg table "$table" '
                [.Attachments[]|select(.Propagation|index($table))|.ID] as $allowed |
                [.Peers[]|select(.Attachment|IN($allowed[]))|.Neighbors[0].Local] | join(", ")')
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
                    ipv4 { table domain$n; import none; export where net = $vip/32; };
                }"
        done
        router bird -p
        router birdc configure
    }
    router cp /etc/bird.conf /etc/nektar-base.conf
    trap cleanup EXIT
    for n in 1 2 3 4; do
        client ip addr add "203.0.113.1$n/32" dev eth0
        router ip route add unreachable default table "10$n"
        router ip rule add pref "10$n" from "203.0.113.1$n" to "$vip" table "10$n"
    done
    configure_tables
    installed() {
        router ip -j route show table "$1" exact "$vip/32" | jq -e --argjson count "$2" '
            length==1 and .[0].protocol=="bird" and (.[0].nexthops|length)==$count' >/dev/null
    }
    for n in 3 4 1 2; do
        source_ip="203.0.113.1$n"
        if [ "$n" -ge 3 ]; then wait_for installed "10$n" "$1"; fi
        tcp=$(client curl -fs --max-time 2 --interface "$source_ip" "http://$vip:8080/hostname" || true)
        udp=$(printf hostname | docker exec -i nektar-client socat -T 2 - "UDP4:$vip:8080,bind=$source_ip,readbytes=4" 2>/dev/null || true)
        if [ "$n" -ge 3 ]; then
            [ -n "$tcp" ] && [ -n "$udp" ] || exit 1
        else
            [ -z "$(router ip route show table "10$n" exact "$vip/32")" ]
            [ -z "$tcp$udp" ]
        fi
    done
    if [ "$1" -eq 10 ]; then routing_drift; fi
    echo "Verified TCP and UDP isolation across four routing tables with $1 paths"
)

# Remove a required propagation from one live attachment. Other attachments
# must carry the same VIP while the Controller detects and repairs the drift.
routing_drift() (
    set -eu
    attachment=$(inventory | jq -er '.Attachments[0].ID')
    endpoint=$(system get pod connect -o jsonpath='{.status.podIP}')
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
    disable() {
        docker exec nektar-control-plane curl -fsS "http://$endpoint:8080/" \
            -d "Action=DisableTransitGatewayRouteTablePropagation&Version=2016-11-15&TransitGatewayAttachmentId=$attachment&TransitGatewayRouteTableId=tgw-rtb-00000000000000004&Hold=$1" >/dev/null
    }
    remaining=$(inventory | jq -c --arg id "$attachment" '[.Peers[]|select(.Attachment!=$id)|.Neighbors[0].Local]|sort')
    all=$(inventory | jq -c '[.Peers[].Neighbors[0].Local]|sort')
    trap 'docker exec nektar-client touch /tmp/stop' EXIT
    docker exec nektar-client sh -ec '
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
    disable true
    configure_tables
    restricted() {
        ads | jq -e --argjson keep "$survivors" '.==$keep' >/dev/null && paths "$remaining"
    }
    wait_for restricted
    disable false
    wait_for routing_ready 3
    configure_tables
    recovered() {
        ads | jq -e --argjson before "$original" --argjson keep "$survivors" '
            keys==($before|keys) and (to_entries|all(. as $ad |
                (($before[$ad.key]==$ad.value) == ($keep|has($ad.key)))))' >/dev/null && paths "$all"
    }
    wait_for recovered
    client curl -fsS --interface 203.0.113.14 --max-time 2 "http://$vip:8080/hostname" | grep -q '^local-'
    printf hostname | docker exec -i nektar-client socat -t 2 - "UDP4:$vip:8080,bind=203.0.113.14,readbytes=6" | grep -q '^local-'
    docker exec nektar-client touch /tmp/stop
    wait "$pid"
    trap - EXIT
)
