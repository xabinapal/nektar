// Package allocator selects link-local inside networks for Connect peers.
package allocator

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

var ErrExhausted = errors.New("no free Connect /29 in the gateway pool")

var excluded = []netip.Prefix{
	// Transit Gateway Connect reservations.
	netip.MustParsePrefix("169.254.0.0/29"),
	netip.MustParsePrefix("169.254.1.0/29"),
	netip.MustParsePrefix("169.254.2.0/29"),
	netip.MustParsePrefix("169.254.3.0/29"),
	netip.MustParsePrefix("169.254.4.0/29"),
	netip.MustParsePrefix("169.254.5.0/29"),
	// AWS service addresses, including the Connect reservation 169.254.169.248/29.
	netip.MustParsePrefix("169.254.168.0/22"),
}

// HostConflict identifies a tentative holder that cannot use a remaining
// slot because it is already reserved on that host by a different TGW.
type HostConflict struct{ Node api.NodeReference }

func (e *HostConflict) Error() string { return fmt.Sprintf("%s on %s", ErrExhausted, e.Node.Name) }
func (e *HostConflict) Unwrap() error { return ErrExhausted }

// Next finds a complete assignment for the requested nodes on one TGW.
// Only the first choice is returned for creation. Replan on the next pass.
func Next(cluster, pool string, holders []api.AddressLeaseSpec, leases []api.NektarAddressLease, peers []string) (*api.NektarAddressLease, error) {
	p, err := netip.ParsePrefix(pool)
	if err != nil || p != p.Masked() || !p.Addr().Is4() || !p.Addr().IsLinkLocalUnicast() || p.Bits() < 16 || p.Bits() > 28 || len(holders) == 0 || holders[0].Scope == "" {
		return nil, fmt.Errorf("invalid Connect scope or pool %q", pool)
	}
	holder := holders[0]
	used := make(map[string]bool)
	local := make(map[api.NodeReference]map[string]bool)
	for i := range leases {
		s := &leases[i].Spec
		if s.Scope == holder.Scope {
			used[s.InsideCIDR] = true
			if s.GatewayRef == holder.GatewayRef && s.NodeRef == holder.NodeRef {
				return nil, fmt.Errorf("node already holds a reservation for this gateway")
			}
		}
		if local[s.NodeRef] == nil {
			local[s.NodeRef] = make(map[string]bool)
		}
		local[s.NodeRef][s.InsideCIDR] = true
	}
	for _, raw := range peers {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, err
		}
		if prefix.Addr().Is6() {
			continue
		}
		if prefix.Bits() != 29 || prefix != prefix.Masked() {
			return nil, fmt.Errorf("unexpected peer subnet %q", raw)
		}
		used[raw] = true
	}

	// Preserve each node's deterministic start and wrap through every slot.
	size := uint16(1) << (29 - p.Bits())
	start := make([]uint16, len(holders))
	for i, h := range holders {
		seed := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%d", cluster, h.GatewayRef.UID, h.NodeRef.UID, h.AssignmentGeneration)))
		start[i] = binary.BigEndian.Uint16(seed[:2]) % size
	}
	// A constrained node can displace an earlier tentative choice if that
	// node can move elsewhere. Existing leases and cloud peers never move.
	chosen := make([]string, len(holders))
	owner := make(map[string]int)
	var constrained bool
	var assign func(int, map[string]bool) bool
	assign = func(i int, seen map[string]bool) bool {
		for offset := range size {
			octets := p.Addr().As4()
			binary.BigEndian.PutUint16(octets[2:], binary.BigEndian.Uint16(octets[2:])+8*((start[i]+offset)%size))
			block := netip.PrefixFrom(netip.AddrFrom4(octets), 29)
			if slices.ContainsFunc(excluded, block.Overlaps) {
				continue
			}
			cidr := block.String()
			if seen[cidr] || used[cidr] {
				continue
			}
			if local[holders[i].NodeRef][cidr] {
				constrained = true
				continue
			}
			seen[cidr] = true
			if other, taken := owner[cidr]; !taken || assign(other, seen) {
				owner[cidr], chosen[i] = i, cidr
				return true
			}
		}
		return false
	}
	for i := range holders {
		constrained = false
		if !assign(i, make(map[string]bool)) {
			if constrained {
				return nil, &HostConflict{Node: holders[i].NodeRef}
			}
			return nil, ErrExhausted
		}
	}
	holder.InsideCIDR = chosen[0]
	lease := &api.NektarAddressLease{Spec: holder}
	key := sha256.Sum256([]byte(holder.Scope + "/" + holder.InsideCIDR))
	lease.Name = fmt.Sprintf("inside-%x", key[:16])
	return lease, nil
}
