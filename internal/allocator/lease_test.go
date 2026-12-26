package allocator

import (
	"errors"
	"fmt"
	"testing"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func TestReservations(t *testing.T) {
	holder := api.AddressLeaseSpec{Scope: "account/region/tgw"}
	for i := range 6 {
		l, err := Next("cluster", fmt.Sprintf("169.254.%d.0/28", i), holder, nil, nil)
		if err != nil || l.Spec.InsideCIDR != fmt.Sprintf("169.254.%d.8/29", i) {
			t.Fatalf("reserved /29: %v %v", l, err)
		}
	}
	if _, err := Next("cluster", "169.254.169.240/28", holder, nil, []string{"169.254.169.240/29"}); !errors.Is(err, ErrExhausted) {
		t.Fatalf("metadata /29: %v", err)
	}
	const pool = "169.254.100.0/28"
	a, err := Next("cluster", pool, holder, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	holder.NodeRef.Name = "other"
	leases := []api.NektarAddressLease{*a}
	b, err := Next("cluster", pool, holder, leases, nil)
	if err != nil || a.Spec.InsideCIDR == b.Spec.InsideCIDR {
		t.Fatalf("collision: %v %v", b, err)
	}
	if _, err := Next("cluster", pool, holder, leases, []string{b.Spec.InsideCIDR}); !errors.Is(err, ErrExhausted) {
		t.Fatalf("existing peer ignored: %v", err)
	}
	holder.Scope = "another TGW"
	c, err := Next("cluster", pool, holder, leases, nil)
	if err != nil || a.Spec.InsideCIDR != c.Spec.InsideCIDR || a.Name == c.Name {
		t.Fatalf("scope collision: %v %v", c, err)
	}
}

func TestAutomaticPool(t *testing.T) {
	const pool = "169.254.0.0/16"
	holder := api.AddressLeaseSpec{Scope: "account/region/tgw", AssignmentGeneration: 1}
	a, err := Next("one", pool, holder, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Next("one", pool, holder, nil, nil)
	if err != nil || a.Name != b.Name {
		t.Fatalf("unstable allocation: %v", err)
	}
	c, err := Next("two", pool, holder, nil, nil)
	if err != nil || c.Name == a.Name {
		t.Fatalf("cluster seed ignored: %v", err)
	}
	d, err := Next("one", pool, holder, nil, []string{a.Spec.InsideCIDR})
	if err != nil || d.Name == a.Name {
		t.Fatalf("foreign allocation reused: %v", err)
	}
}
