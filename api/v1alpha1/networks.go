package v1alpha1

import (
	"fmt"
	"net/netip"
	"slices"
)

// Prefixes checks the return routes against each other and the tunnel underlay.
func (cidrs ReturnCIDRs) Prefixes(excluded ...netip.Prefix) ([]netip.Prefix, error) {
	if len(cidrs) == 0 {
		return nil, fmt.Errorf("no return networks")
	}
	var prefixes []netip.Prefix
	for _, cidr := range cidrs {
		p, err := netip.ParsePrefix(cidr)
		if err != nil || p.Masked() != p || !p.Addr().Is4() || !p.Addr().IsGlobalUnicast() || p.Bits() == 0 ||
			slices.ContainsFunc(excluded, p.Overlaps) {
			return nil, fmt.Errorf("unsafe return network %q", cidr)
		}
		for _, previous := range prefixes {
			if previous.Overlaps(p) {
				return nil, fmt.Errorf("overlapping return networks")
			}
		}
		prefixes = append(prefixes, p)
	}
	return prefixes, nil
}
