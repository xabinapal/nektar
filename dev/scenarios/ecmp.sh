# Sourced by tests/e2e/operator.sh. Build the external half of GRE and BGP
# from simulator inventory, independently of the Agent's observations.
# Index by inside subnet so additions never renumber live BIRD sessions.
sync_bgp() {
    peers=$(inventory | jq -c '[.Peers[] | select(.State=="available")] | sort_by(.Inside)') || return 1
    [ "$peers" != "${active_peers:-}" ] || return 0
    # Remove retired links before their subnet or outer endpoint is reused.
    if [ -n "${active_peers:-}" ]; then
        echo "$active_peers" | jq -r --argjson current "$peers" '
            .[] | select(.ID | IN($current[].ID) | not) | .Neighbors[0].Local' |
        while read -r neighbor; do
            router ip link del "gre$((${neighbor##*.} / 8 + 1))"
        done
    fi
    docker cp dev/bird.conf nektar-router:/etc/bird.conf
    echo "$peers" | jq -r '.[] |
        [.Router,.Outer,.Neighbors[0].Local,.Neighbors[].Remote] | @tsv' |
    while read -r local_ip remote_ip neighbor first second; do
        i=$((${neighbor##*.} / 8 + 1))
        if ! router ip link show "gre$i" >/dev/null 2>&1; then
            router ip tunnel add "gre$i" mode gre local "$local_ip" remote "$remote_ip"
            router ip addr add "$first/29" dev "gre$i"
            router ip addr add "$second/29" dev "gre$i"
            router ip link set "gre$i" up
        fi
        for ip in "$first" "$second"; do
            router sh -ec 'echo "$1" >> /etc/bird.conf' sh \
                "protocol bgp peer${i}_${ip##*.} from cilium { source address $ip; neighbor $neighbor; }"
        done
    done
    if [ -n "${active_peers:-}" ]; then
        router bird -p && router birdc configure
    fi
    active_peers=$peers
}

start_bgp() {
    active_peers=
    sync_bgp
    if [ "${1:-}" = initial ]; then
        check_tunnels
        # The first peer has never established its second session.
        router sed -i '/protocol bgp peer1_3 /s/{/{ disabled;/' /etc/bird.conf
    fi
    router bird -p
    router bird
}

stop_bgp() {
    router birdc down
    for dev in $(router ip -j link | jq -r '.[].ifname | select(test("^gre[1-9][0-9]*$"))'); do
        router ip link del "$dev"
    done
    active_peers=
}

# The Gateway reports distinct peers and individual neighbor addresses.
coverage() {
    kubectl get nektargateway lab -o json | jq -e --argjson paths "$1" --argjson sessions "$2" '
        .status.observedGeneration == .metadata.generation and
        (.status.services | length == 1) and .status.services[0].name == "echo" and
        .status.services[0].configuredPaths == $paths and
        ([.status.bgp[]?.established[]?] | length == $sessions)
    ' >/dev/null
}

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

traffic() (
    # Ignore BGP keepalives. Match requests and replies by protocol and client port.
    capture=$(mktemp .local/traffic.XXXXXX)
    trap 'rm -f "$capture"' EXIT
    router timeout -s INT 5 tcpdump -pnlt -i any \
        "host $vip and port 8080 and (udp or tcp[tcpflags] & tcp-syn != 0)" >"$capture" 2>&1 &
    pid=$!
    wait_for grep -q 'listening on any' "$capture"
    docker exec nektar-client sh -ec '
        for i in $(seq 1 32); do
            curl -fsS --max-time 2 "http://$1:8080/hostname" | grep -Fxq echo
            printf hostname | socat -t 2 - "UDP4:$1:8080,readbytes=4" | grep -Fxq echo
        done
    ' sh "$vip"
    wait "$pid"
    awk -v paths="$1" '
        /^gre[12] / {
            proto = ($7 == "UDP," ? "udp" : "tcp")
            if ($2 == "Out") {
                sent[proto, $4 ":"] = $1
            } else {
                if (sent[proto, $6] != $1) exit 1
                replies[proto, $1]++
            }
        }
        END {
            split("tcp udp", protocols)
            for (i = 1; i <= 2; i++) {
                p = protocols[i]
                a = replies[p, "gre1"] + 0
                b = replies[p, "gre2"] + 0
                print p, "replies on gre1", a, "gre2", b
                if (a + b != 32 || b == 0 || (a > 0) != (paths == 2)) exit 1
            }
        }
    ' "$capture"
)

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
