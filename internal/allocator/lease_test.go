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
		l, err := Next("cluster", fmt.Sprintf("169.254.%d.0/28", i), []api.AddressLeaseSpec{holder}, nil, nil)
		if err != nil || l.Spec.InsideCIDR != fmt.Sprintf("169.254.%d.8/29", i) {
			t.Fatalf("reserved /29: %v %v", l, err)
		}
	}
	if _, err := Next("cluster", "169.254.169.240/28", []api.AddressLeaseSpec{holder}, nil, []string{"169.254.169.240/29"}); !errors.Is(err, ErrExhausted) {
		t.Fatalf("metadata /29: %v", err)
	}
	const pool = "169.254.100.0/28"
	a, err := Next("cluster", pool, []api.AddressLeaseSpec{holder}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	holder.NodeRef.Name = "other"
	leases := []api.NektarAddressLease{*a}
	b, err := Next("cluster", pool, []api.AddressLeaseSpec{holder}, leases, nil)
	if err != nil || a.Spec.InsideCIDR == b.Spec.InsideCIDR {
		t.Fatalf("collision: %v %v", b, err)
	}
	if _, err := Next("cluster", pool, []api.AddressLeaseSpec{holder}, leases, []string{b.Spec.InsideCIDR}); !errors.Is(err, ErrExhausted) {
		t.Fatalf("existing peer ignored: %v", err)
	}
	holder.Scope = "another TGW"
	c, err := Next("cluster", pool, []api.AddressLeaseSpec{holder}, leases, nil)
	if err != nil || a.Spec.InsideCIDR != c.Spec.InsideCIDR || a.Name == c.Name {
		t.Fatalf("scope collision: %v %v", c, err)
	}
}

func TestAutomaticPool(t *testing.T) {
	const pool = "169.254.0.0/16"
	holder := api.AddressLeaseSpec{Scope: "account/region/tgw", AssignmentGeneration: 1}
	a, err := Next("one", pool, []api.AddressLeaseSpec{holder}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Next("one", pool, []api.AddressLeaseSpec{holder}, nil, nil)
	if err != nil || a.Name != b.Name {
		t.Fatalf("unstable allocation: %v", err)
	}
	c, err := Next("two", pool, []api.AddressLeaseSpec{holder}, nil, nil)
	if err != nil || c.Name == a.Name {
		t.Fatalf("cluster seed ignored: %v", err)
	}
	d, err := Next("one", pool, []api.AddressLeaseSpec{holder}, nil, []string{a.Spec.InsideCIDR})
	if err != nil || d.Name == a.Name {
		t.Fatalf("foreign allocation reused: %v", err)
	}
}

func TestNodeScopedReservations(t *testing.T) {
	const pool = "169.254.100.0/28"
	a := api.AddressLeaseSpec{Scope: "account/region/tgw-a", NodeRef: api.NodeReference{Name: "one", UID: "1"}}
	b := a
	b.NodeRef = api.NodeReference{Name: "two", UID: "2"}
	first, err := Next("cluster", pool, []api.AddressLeaseSpec{a}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	x, y := "169.254.100.0/29", "169.254.100.8/29"
	if first.Spec.InsideCIDR == y {
		x, y = y, x
	}
	// A alone would take X. B already uses Y on a different TGW, so A
	// must take Y. Other hosts can still reuse that prefix.
	prior := api.NektarAddressLease{Spec: b}
	prior.Spec.Scope = "account/region/tgw-b"
	prior.Spec.InsideCIDR = y
	existing := []api.NektarAddressLease{prior}
	next, err := Next("cluster", pool, []api.AddressLeaseSpec{a, b}, existing, nil)
	if err != nil || next.Spec.InsideCIDR != y || existing[0].Spec.InsideCIDR != y {
		t.Fatalf("constrained choice: %+v %v", next, err)
	}
	other, err := Next("cluster", pool, []api.AddressLeaseSpec{b}, append(existing, *next), nil)
	if err != nil || other.Spec.InsideCIDR != x {
		t.Fatalf("second choice: %+v %v", other, err)
	}
	if _, err := Next("cluster", pool, []api.AddressLeaseSpec{b}, append(existing, *first), nil); !errors.Is(err, ErrExhausted) {
		t.Fatalf("moved an existing lease: %v", err)
	}
}
