package agent

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

// Private route protocol. Only exact, direct routes on the verified link
// are ours. Never replace a route or change a host-wide setting.
const routeProtocol = 197

func apply(s api.TunnelSpec) (api.TunnelStatus, error) {
	var empty api.TunnelStatus
	name, alias := identity(s)
	local, remote := net.ParseIP(s.AWS.ApplianceOuterAddress), net.ParseIP(s.AWS.TransitGatewayOuterAddress)
	links, err := netlink.LinkList()
	if err != nil {
		return empty, err
	}
	var gre *netlink.Gretun
	for _, link := range links {
		tunnel, ok := link.(*netlink.Gretun)
		match := ok && tunnel.Local.Equal(local) && tunnel.Remote.Equal(remote) &&
			tunnel.IKey == 0 && tunnel.OKey == 0 && (tunnel.IFlags|tunnel.OFlags)&nl.GRE_KEY == 0
		if link.Attrs().Name != name && link.Attrs().Alias != alias && !match {
			continue
		}
		if !match || link.Attrs().Name != name || link.Attrs().Alias != alias || gre != nil {
			return empty, errConflict
		}
		gre = tunnel
	}
	if s.DesiredState == "Absent" && gre == nil {
		return empty, nil
	}
	prefixes, err := networks(s)
	if err != nil {
		return empty, err
	}
	if s.DesiredState == "Absent" {
		if _, err := checkOwned(gre, s); err != nil {
			return empty, err
		}
		// Linux removes the link's connected network and scoped routes.
		return empty, netlink.LinkDel(gre)
	}
	if s.DesiredState != "Present" {
		return empty, fmt.Errorf("unknown desired state")
	}
	preferred, err := netlink.RouteGet(remote)
	if err != nil {
		return empty, err
	}
	underlay, err := netlink.RouteGetWithOptions(remote, &netlink.RouteGetOptions{SrcAddr: local})
	if err != nil {
		return empty, err
	}
	localPath, err := netlink.RouteGet(local)
	if err != nil {
		return empty, err
	}
	if len(preferred) != 1 || !preferred[0].Src.Equal(local) || len(underlay) != 1 || len(localPath) != 1 {
		return empty, fmt.Errorf("unexpected GRE underlay route")
	}
	// Neither outer endpoint may resolve over this or another managed tunnel.
	for _, link := range links {
		if sibling, ok := link.(*netlink.Gretun); ok && strings.HasPrefix(sibling.Alias, "nektar:") &&
			(preferred[0].LinkIndex == sibling.Index || underlay[0].LinkIndex == sibling.Index || localPath[0].LinkIndex == sibling.Index) {
			return empty, errConflict
		}
	}
	dev, err := netlink.LinkByIndex(underlay[0].LinkIndex)
	if err != nil {
		return empty, err
	}
	mtu := min(dev.Attrs().MTU, 8500) - 24
	if mtu < 576 {
		return empty, fmt.Errorf("unsupported underlay MTU")
	}
	if err := checkRoutes(gre, prefixes, s); err != nil {
		return empty, err
	}
	if gre == nil {
		gre = &netlink.Gretun{LinkAttrs: netlink.LinkAttrs{Name: name, Alias: alias, MTU: mtu}, Local: local, Remote: remote, PMtuDisc: 1}
		if err := netlink.LinkAdd(gre); err != nil {
			return empty, err
		}
		// GRE creation can ignore IFLA_IFALIAS. Set it explicitly on the
		// new link, then verify it on the next pass before configuration.
		if err := netlink.LinkSetAlias(gre, alias); err != nil {
			return empty, err
		}
		return empty, errConverging
	}
	state, err := checkOwned(gre, s)
	if err != nil {
		return empty, err
	}
	changed := gre.MTU != mtu || !state.local || gre.Flags&net.FlagUp == 0
	if gre.MTU != mtu {
		if err := netlink.LinkSetMTU(gre, mtu); err != nil {
			return empty, err
		}
	}
	if !state.local {
		addr, err := netlink.ParseAddr(s.GRE.LocalAddress + "/29")
		if err != nil {
			return empty, err
		}
		if err := netlink.AddrAdd(gre, addr); err != nil {
			return empty, err
		}
	}
	if gre.Flags&net.FlagUp == 0 {
		if err := netlink.LinkSetUp(gre); err != nil {
			return empty, err
		}
	}
	// Adding an address or raising the link can install a connected route.
	if changed {
		state.routes, err = netlink.RouteList(gre, netlink.FAMILY_V4)
		if err != nil {
			return empty, err
		}
	}
	// Normally Linux supplies the connected /29. Restore it if it was removed.
	for _, cidr := range append(slices.Clone(s.ReturnCIDRs), s.GRE.InsideCIDR) {
		if slices.ContainsFunc(state.routes, func(r netlink.Route) bool { return r.Dst != nil && r.Dst.String() == cidr }) {
			continue
		}
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			return empty, err
		}
		route := netlink.Route{LinkIndex: gre.Index, Dst: network, Scope: netlink.SCOPE_LINK, Protocol: routeProtocol}
		if err := netlink.RouteAdd(&route); err != nil {
			return empty, err
		}
	}
	status := api.TunnelStatus{Interface: name, MTU: int32(mtu), Routes: s.ReturnCIDRs, RPFilter: reversePathFilter(name)}
	for _, dst := range append(slices.Clone(s.GRE.RemoteAddresses), networkAddresses(prefixes)...) {
		path, err := netlink.RouteGet(net.ParseIP(dst))
		if err != nil {
			return empty, err
		}
		if len(path) != 1 || path[0].LinkIndex != gre.Index {
			if status.RPFilter == "strict" {
				return status, errReversePath
			}
			return status, errConflict
		}
	}
	status.CiliumIngress = ciliumHook(gre, netlink.HANDLE_MIN_INGRESS, "cil_from_netdev")
	status.CiliumEgress = ciliumHook(gre, netlink.HANDLE_MIN_EGRESS, "cil_to_netdev")
	return status, nil
}

// Inspect the current interface first. A TCX pin can outlive its link.
// Neither observation proves that a Service forwards traffic.
func ciliumHook(gre *netlink.Gretun, parent uint32, program string) string {
	filters, _ := netlink.FilterList(gre, parent)
	for _, filter := range filters {
		if bpf, ok := filter.(*netlink.BpfFilter); ok && bpf.Name == program+"-"+gre.Name {
			return "TCFilter"
		}
	}
	if _, err := os.Stat(filepath.Join("/run/cilium-devices", gre.Name, "links", program)); err == nil {
		return "TCXPin"
	}
	return ""
}

// Linux uses the larger of the global and per-interface values.
func reversePathFilter(name string) string {
	var effective byte
	for _, device := range []string{"all", name} {
		value, err := os.ReadFile("/proc/sys/net/ipv4/conf/" + device + "/rp_filter") // #nosec G304 -- device is "all" or the hashed link name from identity.
		if err != nil || len(value) == 0 || value[0] < '0' || value[0] > '2' {
			return "unknown"
		}
		effective = max(effective, value[0])
	}
	return [...]string{"disabled", "strict", "loose"}[effective-'0']
}

func networkAddresses(prefixes []netip.Prefix) []string {
	var destinations []string
	for _, p := range prefixes {
		destinations = append(destinations, p.Addr().String())
	}
	return destinations
}

func checkRoutes(gre *netlink.Gretun, networks []netip.Prefix, s api.TunnelSpec) error {
	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for _, r := range routes {
		if r.Dst == nil || (gre != nil && r.LinkIndex == gre.Index) {
			continue
		}
		p, err := netip.ParsePrefix(r.Dst.String())
		if err != nil || p.Bits() == 0 {
			continue
		}
		if p.Overlaps(netip.MustParsePrefix(s.GRE.InsideCIDR)) {
			return errConflict
		}
		for _, n := range networks {
			if p.Overlaps(n) {
				return errConflict
			}
		}
	}
	return nil
}

type linkState struct {
	local  bool
	routes []netlink.Route
}

// AddrList drops the IFA_PROTO attribute. Only Linux-generated link-local
// addresses belong to the GRE link. Missing provenance is a conflict.
func localAddress(index int, want string) (bool, error) {
	const ( // linux/if_addr.h
		ifaProto        = 11
		kernelLinkLocal = 3
	)
	req := nl.NewNetlinkRequest(unix.RTM_GETADDR, unix.NLM_F_DUMP)
	req.AddData(nl.NewIfAddrmsg(unix.AF_UNSPEC))
	msgs, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWADDR)
	if err != nil {
		return false, err
	}
	var local, linkLocal bool
	for _, data := range msgs {
		msg := nl.DeserializeIfAddrmsg(data)
		if int(msg.Index) != index {
			continue
		}
		attrs, err := nl.ParseRouteAttr(data[msg.Len():])
		if err != nil {
			return false, err
		}
		var ip, peer net.IP
		var automatic bool
		for _, a := range attrs {
			switch a.Attr.Type {
			case unix.IFA_LOCAL:
				ip = a.Value
			case unix.IFA_ADDRESS:
				peer = a.Value
			case ifaProto:
				automatic = len(a.Value) == 1 && a.Value[0] == kernelLinkLocal
			}
		}
		if ip == nil {
			ip = peer
		}
		if peer != nil && !peer.Equal(ip) {
			return false, errConflict
		}
		switch {
		case msg.Family == unix.AF_INET && msg.Prefixlen == 29 && ip.String() == want && !local:
			local = true
		case msg.Family == unix.AF_INET6 && ip.IsLinkLocalUnicast() && automatic && !linkLocal:
			linkLocal = true
		default:
			return false, errConflict
		}
	}
	return local, nil
}

// Link deletion would remove foreign addresses and routes in other tables too.
func checkOwned(gre *netlink.Gretun, s api.TunnelSpec) (linkState, error) {
	var state linkState
	local, err := localAddress(gre.Index, s.GRE.LocalAddress)
	if err != nil {
		return state, err
	}
	state.local = local
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_ALL, &netlink.Route{}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return state, err
	}
	for _, r := range routes {
		// Multipath routes store the device on the nexthop, not the route.
		for _, hop := range r.MultiPath {
			if hop.LinkIndex == gre.Index {
				return state, errConflict
			}
		}
		if r.LinkIndex != gre.Index {
			continue
		}
		if r.Protocol == unix.RTPROT_KERNEL && (r.Table == unix.RT_TABLE_LOCAL ||
			(r.Family == netlink.FAMILY_V6 && r.Table == unix.RT_TABLE_MAIN && r.Dst != nil && r.Dst.IP.IsLinkLocalUnicast())) {
			continue
		}
		if r.Table != unix.RT_TABLE_MAIN || r.Dst == nil || r.Gw != nil || r.Scope != netlink.SCOPE_LINK {
			return state, errConflict
		}
		state.routes = append(state.routes, r)
		cidr := r.Dst.String()
		if cidr == s.GRE.InsideCIDR && r.Protocol == unix.RTPROT_KERNEL {
			continue
		}
		if r.Protocol != routeProtocol || (cidr != s.GRE.InsideCIDR && !slices.Contains(s.ReturnCIDRs, cidr)) {
			return state, errConflict
		}
	}
	return state, nil
}
