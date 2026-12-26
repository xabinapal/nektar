// Package allocator selects link-local inside networks for Connect peers.
package allocator

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

var ErrExhausted = errors.New("no free Connect /29 in the gateway pool")

// Next chooses a candidate from one fresh TGW inventory. A successful
// Kubernetes Create, not this calculation, reserves the network. On any
// conflict the caller must read both inventories again.
func Next(cluster, pool string, holder api.AddressLeaseSpec, leases []api.NektarAddressLease, peers []string) (*api.NektarAddressLease, error) {
	p, err := netip.ParsePrefix(pool)
	if err != nil || p != p.Masked() || !p.Addr().Is4() || !p.Addr().IsLinkLocalUnicast() || p.Bits() < 16 || p.Bits() > 28 || holder.Scope == "" {
		return nil, fmt.Errorf("invalid Connect scope or pool %q", pool)
	}
	used := make(map[string]bool)
	for _, l := range leases {
		if l.Spec.Scope == holder.Scope {
			used[l.Spec.InsideCIDR] = true
			if l.Spec.GatewayRef == holder.GatewayRef && l.Spec.NodeRef == holder.NodeRef {
				return nil, fmt.Errorf("node already holds a reservation for this gateway")
			}
		}
	}
	for _, s := range peers {
		prefix, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, err
		}
		if prefix.Addr().Is6() {
			continue
		}
		if prefix.Bits() != 29 || prefix != prefix.Masked() {
			return nil, fmt.Errorf("unexpected peer subnet %q", s)
		}
		used[s] = true
	}

	// Spread independent clusters across the pool. Probe every /29 once,
	// wrapping at the end so a collision never strands free space.
	seed := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%d", cluster, holder.GatewayRef.UID, holder.NodeRef.UID, holder.AssignmentGeneration)))
	size := uint16(1) << (29 - p.Bits())
	start := binary.BigEndian.Uint16(seed[:2]) % size
	for offset := range size {
		octets := p.Addr().As4()
		binary.BigEndian.PutUint16(octets[2:], binary.BigEndian.Uint16(octets[2:])+8*((start+offset)%size))
		ip := netip.AddrFrom4(octets)
		cidr := netip.PrefixFrom(ip, 29).String()
		// Skip AWS exclusions, including the metadata subnet.
		reserved := (octets[2] <= 5 && octets[3] == 0) || (octets[2] == 169 && octets[3] == 248)
		if !reserved && !used[cidr] {
			holder.InsideCIDR = cidr
			lease := &api.NektarAddressLease{Spec: holder}
			key := sha256.Sum256([]byte(holder.Scope + "/" + cidr))
			lease.Name = fmt.Sprintf("inside-%x", key[:16])
			return lease, nil
		}
	}
	return nil, ErrExhausted
}
