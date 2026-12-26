package agent

import (
	"net"
	"slices"
	"syscall"

	"github.com/vishvananda/netlink"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

// Match the tunnel tuple, never an interface name supplied by the user.
// No matching link is a valid observation, distinct from a failed dump.
func observe(spec api.TunnelSpec) (api.TunnelStatus, error) {
	var empty api.TunnelStatus
	links, err := netlink.LinkList()
	if err != nil {
		return empty, err
	}
	for _, link := range links {
		gre, ok := link.(*netlink.Gretun)
		if !ok || gre.MTU <= 0 || gre.MTU > 65535 || gre.Flags&net.FlagUp == 0 || gre.IKey != 0 || gre.OKey != 0 ||
			gre.Local.String() != spec.AWS.ApplianceOuterAddress || gre.Remote.String() != spec.AWS.TransitGatewayOuterAddress {
			continue
		}
		addresses, err := netlink.AddrList(gre, syscall.AF_INET)
		if err != nil {
			return empty, err
		}
		if !slices.ContainsFunc(addresses, func(addr netlink.Addr) bool {
			return addr.IPNet.String() == spec.GRE.LocalAddress+"/29" && addr.IP.Mask(addr.Mask).String()+"/29" == spec.GRE.InsideCIDR
		}) {
			continue
		}
		routes, err := netlink.RouteList(gre, syscall.AF_INET)
		if err != nil {
			return empty, err
		}
		status := api.TunnelStatus{Interface: gre.Name, MTU: int32(gre.MTU)}
		for _, route := range routes {
			if route.Dst != nil && route.LinkIndex == gre.Index && route.Dst.String() != spec.GRE.InsideCIDR {
				status.Routes = append(status.Routes, route.Dst.String())
			}
		}
		slices.Sort(status.Routes)
		// Keep the diagnostic sample bounded even on a busy router.
		status.Routes = status.Routes[:min(len(status.Routes), 16)]
		return status, nil
	}
	return empty, nil
}
