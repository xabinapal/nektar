# Sourced by tests/e2e/operator.sh. Build the external half of GRE and BGP
# from simulator inventory, independently of the Agent's observations.
start_bgp() {
    docker cp dev/bird.conf nektar-router:/etc/bird.conf
    inventory | jq -r '.Peers | sort_by(.Inside) | to_entries[] |
        [.key + 1, .value.Router, .value.Outer, .value.Neighbors[0].Local, .value.Neighbors[].Remote] | @tsv' |
    while read -r i local_ip remote_ip neighbor first second; do
        router ip tunnel add "gre$i" mode gre local "$local_ip" remote "$remote_ip"
        router ip addr add "$first/29" dev "gre$i"
        router ip addr add "$second/29" dev "gre$i"
        router ip link set "gre$i" up
        for ip in "$first" "$second"; do
            router sh -ec 'echo "$1" >> /etc/bird.conf' sh \
                "protocol bgp peer${i}_${ip##*.} from cilium { source address $ip; neighbor $neighbor; }"
        done
    done
    router bird -p
    router bird
    bgp apply
    wait_for sessions "$(($1 * 2))"
}

stop_bgp() {
    kubectl delete -f dev/cilium/advertisement.yaml
    wait_for withdrawn
    sessions "$(($1 * 2))"
    bgp delete
    wait_for sessions 0
    router birdc down
    for i in $(seq 1 "$1"); do router ip link del "gre$i"; done
}

# Publication is a lab fixture. The operator owns no Cilium resources.
bgp() {
    kubectl get nektartunnels -o json | jq -r '
        .items[] | select(.metadata.name != "stale") |
        [.spec.nodeRef.name, .status.interface, .spec.gre.remoteAddresses[]] | @tsv' |
    while read -r node device first second; do
        sed -e "s/NODE/$node/g" -e "s/DEVICE/$device/" -e "s/FIRST/$first/" -e "s/SECOND/$second/" \
            dev/cilium/bgp.yaml | kubectl "$1" -f -
    done
}

start_bgp 2
check_tunnels
kubectl apply -f dev/cilium/advertisement.yaml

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
traffic 2

trap 'router birdc enable peer1_2; router birdc enable peer1_3' EXIT
router birdc disable peer1_2
wait_for advertised 3
traffic 2
router birdc disable peer1_3
wait_for advertised 2
traffic 1
router birdc enable peer1_2
router birdc enable peer1_3
trap - EXIT
wait_for advertised 4

# The Service keeps its allocated VIP when it loses the advertisement label.
trap 'kubectl label service echo expose=nektar --overwrite' EXIT
kubectl label service echo expose-
wait_for withdrawn
sessions 4
[ "$(kubectl get service echo -o jsonpath='{.status.loadBalancer.ingress[0].ip}')" = "$vip" ]
kubectl label service echo expose=nektar
trap - EXIT
wait_for advertised 4
traffic 2

stop_bgp 2
