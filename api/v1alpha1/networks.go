package v1alpha1

import (
	"fmt"
	"net/netip"
	"slices"
)

// +kubebuilder:validation:MinItems=1
// +kubebuilder:validation:MaxItems=16
// +kubebuilder:validation:items:MaxLength=18
// +kubebuilder:validation:XValidation:rule="self.all(c, isCIDR(c) && cidr(c).ip().family() == 4 && cidr(c).prefixLength() > 0 && cidr(c) == cidr(c).masked())",message="only explicit aligned IPv4 networks are allowed"
type IPv4Networks []string

// Prefixes checks the return routes against each other and the tunnel underlay.
func (cidrs IPv4Networks) Prefixes(excluded ...netip.Prefix) ([]netip.Prefix, error) {
	if len(cidrs) == 0 {
		return nil, fmt.Errorf("no IPv4 networks")
	}
	var prefixes []netip.Prefix
	for _, cidr := range cidrs {
		p, err := netip.ParsePrefix(cidr)
		if err != nil || p.Masked() != p || !p.Addr().Is4() || !p.Addr().IsGlobalUnicast() || p.Bits() == 0 ||
			slices.ContainsFunc(excluded, p.Overlaps) {
			return nil, fmt.Errorf("unsafe IPv4 network %q", cidr)
		}
		for _, previous := range prefixes {
			if previous.Overlaps(p) {
				return nil, fmt.Errorf("overlapping IPv4 networks")
			}
		}
		prefixes = append(prefixes, p)
	}
	return prefixes, nil
}
