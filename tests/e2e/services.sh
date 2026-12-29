# Reuse the pinned echo backend for Services in several namespaces.
# Ownerless EndpointSlices exercise manually managed backends.
examples() {
    backend=$(kubectl get pod echo -o jsonpath='{.status.podIP}')
    for ns in payments orders partner-apps monitoring platform other; do
        kubectl create namespace "$ns"
    done
    kubectl create --dry-run=client -f dev/scenarios/loadbalancer.yaml -o json |
        jq 'select(.kind=="CiliumLoadBalancerIPPool") | .metadata.name="examples" |
            .spec.blocks=[{cidr:"198.51.100.20/30"}] | .spec.serviceSelector.matchLabels.app="example"' |
        kubectl create -f -
    example payments api ClusterIP corporate partner
    example orders api ClusterIP corporate partner
    example partner-apps api ClusterIP corporate partner
    example other api ClusterIP corporate partner
    example platform internal ClusterIP
    example monitoring metrics LoadBalancer corporate
    example payments export LoadBalancer partner
    for target in monitoring/metrics payments/export; do
        kubectl -n "${target%/*}" wait --for=jsonpath='{.status.loadBalancer.ingress[0].ip}' "service/${target#*/}" --timeout=60s
    done
    common=$(kubectl -n payments get service api -o jsonpath='{.spec.clusterIP}')
    orders=$(kubectl -n orders get service api -o jsonpath='{.spec.clusterIP}')
    partner=$(kubectl -n partner-apps get service api -o jsonpath='{.spec.clusterIP}')
    metrics=$(kubectl -n monitoring get service metrics -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
}

example() (
    ns=$1 name=$2 type=$3
    shift 3
    jq -cn --arg ns "$ns" --arg name "$name" --arg type "$type" --arg backend "$backend" '
        (["TCP","UDP"] | map({name:(if .=="TCP" then "http" else "udp" end),protocol:.,port:8080})) as $ports |
        ($ARGS.positional | map({key:("nektar.dvzr.io/"+.),value:"true"}) | from_entries) as $labels |
        {apiVersion:"v1",kind:"Service",metadata:{name:$name,namespace:$ns,labels:($labels+{app:"example"})},
            spec:({type:$type,ports:$ports} + (if $type=="LoadBalancer" then
                {allocateLoadBalancerNodePorts:false,loadBalancerClass:"io.cilium/bgp-control-plane"} else {} end))},
        {apiVersion:"discovery.k8s.io/v1",kind:"EndpointSlice",metadata:{name:$name,namespace:$ns,
            labels:{"kubernetes.io/service-name":$name,"endpointslice.kubernetes.io/managed-by":"nektar-test"}},
            addressType:"IPv4",ports:$ports,endpoints:[{addresses:[$backend]}]}' --args "$@" |
        kubectl create -f -
)

corporate='{"namespaces":["payments","orders","monitoring","platform"],"addresses":["ClusterIP","LoadBalancerIP"],
    "selector":{"matchLabels":{"nektar.dvzr.io/corporate":"true"}}}'
partner_services='{"namespaces":["payments","partner-apps"],"addresses":["ClusterIP"],
    "selector":{"matchLabels":{"nektar.dvzr.io/partner":"true"}}}'

select_services() {
    kubectl patch nektargateway lab --type=json -p "$(jq -cn --argjson spec "$1" \
        '[{op:"add",path:"/spec/services",value:$spec}]')"
}

# Compare all received prefixes before the kernel export filter.
prefixes() (
    routes=$(router birdc show route) || return 1
    actual=$(echo "$routes" | awk '/^[0-9]+\./ {print $1}' | sort)
    expected=$(for ip do echo "$ip/32"; done | sort)
    [ "$actual" = "$expected" ] || return 1
    count=$(router birdc show route count) || return 1
    echo "$count" | grep -q "^$(($# * ${paths:-4})) of $(($# * ${paths:-4})) routes for $# networks " || return 1
    for vip do ecmp || return 1; done
)

local_route() {
    inside=$(kubectl get nektartunnels --field-selector "spec.nodeRef.name=$1" -o json |
        jq -er '.items | select(length==1) | .[0].spec.gre.localAddress') || return 1
    router birdc show route count | grep -q '^2 of 2 routes for 1 networks ' &&
    router ip -j route show exact "$vip/32" | jq -e --arg inside "$inside" '
        length==1 and .[0].gateway==$inside and .[0].protocol=="bird"' >/dev/null
}

# Revoke a namespace with one session down and an unreadable Service list.
# Both the live rules and their saved admissions must narrow on that pass.
revoke_unread() (
    rules=$(kubectl get clusterrole nektar-controller -o json | jq -c '{rules}')
    trap 'kubectl patch clusterrole nektar-controller --type=merge -p "$rules"; router birdc enable peer1_3' EXIT
    router birdc disable peer1_3
    wait_for sessions 3
    kubectl patch clusterrole nektar-controller --type=merge -p "$(echo "$rules" |
        jq '.rules[].resources -= ["services"]')"
    kubectl wait --for=condition=ServiceCoverage=Unknown nektargateway/lab --timeout=45s
    select_services "$(echo "$corporate" | jq '.namespaces-=["orders"]')"
    paths=3
    wait_for prefixes "$common" "$metrics"
    kubectl get ciliumbgpadvertisements -o json | jq -e '
        (.items | length)==2 and all(.items[];
            (.metadata.annotations["nektar.dvzr.io/admissions"] | fromjson | keys)==
                ["monitoring/metrics/LoadBalancerIP","payments/api/ClusterIP"])' >/dev/null
    kubectl patch clusterrole nektar-controller --type=merge -p "$rules"
    kubectl wait --for=condition=ServiceCoverage nektargateway/lab --timeout=45s
    # Both rules select payments/api. One neighbor is still down.
    select_services "$(echo "$corporate" | jq '.namespaces-=["orders"] | .selector.matchLabels["nektar.dvzr.io/partner"]="true"')"
    wait_for prefixes "$common"
)

publication() (
    start_simulator "$(echo "$fixture" | jq -c '.LoseResponses=false')"
    vip=$(kubectl get service echo-cluster -o jsonpath='{.spec.clusterIP}')
    first=$(kubectl get pod echo -o jsonpath='{.spec.nodeName}')
    second=$(kubectl get nodes -o json | jq -r --arg first "$first" '
        [.items[].metadata.name | select(.!=$first)][0]')
    echo "$gateway" | jq --arg a "$first" --arg b "$second" '
        .spec.placement.nodeSelector.matchExpressions=[{key:"kubernetes.io/hostname",operator:"In",values:[$a,$b]}] |
        .spec.aws.transitGatewayConnect.insidePool="169.254.100.0/28"' | kubectl create -f -
    kubectl wait --for=condition=HostsObserved nektargateway/lab --timeout=120s
    start_bgp
    wait_for prefixes "$vip"
    traffic 2
    echo "Verified ordinary ClusterIP $vip without a load balancer pool"

    # The same Service UID and cluster IP no longer qualify after a type change.
    for kind in NodePort LoadBalancer; do
        kubectl patch service echo-cluster --type=merge -p "{\"spec\":{\"type\":\"$kind\"}}"
        wait_for prefixes
        kubectl patch service echo-cluster --type=merge -p '{"spec":{"type":"ClusterIP"}}'
        wait_for prefixes "$vip"
    done

    kubectl get pod echo -o json | jq --arg node "$second" '
        {apiVersion,kind,metadata:{name:"moved",labels:{app:"moved"}},
        spec:{containers:.spec.containers,automountServiceAccountToken:false,nodeName:$node}}' |
        kubectl create -f -
    kubectl wait --for=condition=Ready pod/moved --timeout=90s
    kubectl patch service echo-cluster --type=merge -p '{"spec":{"internalTrafficPolicy":"Local"}}'
    wait_for local_route "$first"
    traffic 1
    kubectl patch service echo-cluster --type=merge -p '{"spec":{"selector":{"app":"moved"}}}'
    wait_for local_route "$second"
    traffic 1 moved
    kubectl patch service echo-cluster --type=merge -p '{"spec":{"selector":{"app":"echo"},"internalTrafficPolicy":"Cluster"}}'
    wait_for prefixes "$vip"
    kubectl delete pod moved --wait=false

    examples
    select_services "$corporate"
    wait_for prefixes "$common" "$orders" "$metrics"
    for vip in "$common" "$orders" "$metrics"; do traffic 2; done
    kubectl -n payments label service api nektar.dvzr.io/corporate-
    wait_for prefixes "$orders" "$metrics"
    kubectl -n payments label service api nektar.dvzr.io/corporate=true
    wait_for prefixes "$common" "$orders" "$metrics"
    # Change declared access only. The operator must narrow the active rules.
    kubectl -n kube-system patch configmap cilium-config --type=merge -p '{"data":{"bpf-lb-external-clusterip":"false"}}'
    wait_for prefixes "$metrics"
    kubectl -n kube-system patch configmap cilium-config --type=merge -p '{"data":{"bpf-lb-external-clusterip":"true"}}'
    wait_for prefixes "$common" "$orders" "$metrics"
    kubectl -n monitoring annotate service metrics lbipam.cilium.io/sharing-key=shared
    wait_for prefixes "$common" "$orders"
    kubectl -n monitoring annotate service metrics lbipam.cilium.io/sharing-key-
    wait_for prefixes "$common" "$orders" "$metrics"
    revoke_unread
    wait_for prefixes "$common"
    select_services "$corporate"
    wait_for prefixes "$common" "$orders" "$metrics"
    select_services "$(echo "$corporate" | jq '.addresses=["ClusterIP"]')"
    wait_for prefixes "$common" "$orders"
    kubectl patch nektargateway lab --type=merge -p '{"spec":{"services":null}}'
    wait_for prefixes
    select_services "$partner_services"
    wait_for prefixes "$common" "$partner"
    for vip in "$common" "$partner"; do traffic 2; done
    kubectl delete nektargateway lab --timeout=120s
    wait_for prefixes
    stop_bgp
    clean_hosts
    system delete pod/connect service/connect
    kubectl delete ciliumloadbalancerippool examples
    kubectl delete namespace payments orders partner-apps monitoring platform other
    echo "Verified qualified publication, local endpoints, withdrawal and per-kind access"
)
