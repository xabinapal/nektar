{ClusterUID: $cluster, GatewayUID: $gateway, Router: $router, Peers: [
    .items[] | (.metadata.name == "nektar-control-plane") as $first |
    {ID: ("tgw-connect-peer-0000000000000000" + if $first then "1" else "2" end),
     Assignment: ("nektar-system/lab/" + .metadata.uid + "/1"),
     Outer: (.status.addresses[] | select(.type == "InternalIP").address),
     Inside: (if $first then "169.254.100.0/29" else "169.254.100.8/29" end),
     Local: (if $first then "169.254.100.1" else "169.254.100.9" end),
     Neighbors: (if $first then ["169.254.100.2","169.254.100.3"] else ["169.254.100.10","169.254.100.11"] end)}
]}
