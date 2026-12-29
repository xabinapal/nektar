// Package services resolves the Service addresses and endpoints a gateway can use.
package services

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

var ErrSelector = errors.New("invalid Service selector")

type Key struct {
	Namespace   string
	Name        string
	AddressType string
}

// Resolved is one selected Service and its current endpoint locality.
type Resolved struct {
	Key
	UID     types.UID
	Labels  labels.Set
	IPv4    []string
	Policy  string
	Blocked string
	Ready   bool
	Local   map[string]bool
}

func (s Resolved) Eligible(node string) bool {
	return s.Blocked == "" && len(s.IPv4) > 0 && s.Ready && (s.Policy != "Local" || s.Local[node])
}

// The key names the frontend. Its fingerprint binds a grant to an exact incarnation.
func (s Resolved) Fingerprint() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(string(s.UID)+"\x00"+s.Policy+"\x00"+strings.Join(s.IPv4, ","))))
}

func ReservedLabel(key string) bool {
	return key == "io.kubernetes.service.name" || key == "io.kubernetes.service.namespace"
}

func Selector(sel *metav1.LabelSelector) (labels.Selector, error) {
	compiled, err := metav1.LabelSelectorAsSelector(sel)
	if err != nil || len(sel.MatchLabels) == 0 {
		return nil, ErrSelector
	}
	for key := range sel.MatchLabels {
		if ReservedLabel(key) {
			return nil, ErrSelector
		}
	}
	for _, req := range sel.MatchExpressions {
		if ReservedLabel(req.Key) {
			return nil, ErrSelector
		}
	}
	return compiled, nil
}

func Resolve(all []corev1.Service, intent *api.GatewayServices, clusterBlock string) ([]Resolved, error) {
	if intent == nil {
		return nil, nil
	}
	sel, err := Selector(&intent.Selector)
	if err != nil {
		return nil, err
	}
	shared := sharedAddresses(all)
	var rows []Resolved
	for i := range all {
		svc := &all[i]
		if svc.DeletionTimestamp != nil || svc.Spec.ClusterIP == corev1.ClusterIPNone ||
			!slices.Contains(intent.Namespaces, svc.Namespace) || !sel.Matches(labels.Set(svc.Labels)) {
			continue
		}
		s := Resolved{Key: Key{Namespace: svc.Namespace, Name: svc.Name}, UID: svc.UID, Labels: svc.Labels}
		switch svc.Spec.Type {
		case corev1.ServiceTypeClusterIP:
			s.AddressType = "ClusterIP"
			s.Blocked = clusterBlock
			for _, ip := range clusterIPs(svc) {
				s.IPv4 = addIP(s.IPv4, ip)
			}
			if svc.Spec.InternalTrafficPolicy != nil {
				s.Policy = string(*svc.Spec.InternalTrafficPolicy)
			}
		case corev1.ServiceTypeLoadBalancer:
			if class := svc.Spec.LoadBalancerClass; class != nil && *class != "io.cilium/bgp-control-plane" {
				continue
			}
			s.AddressType = "LoadBalancerIP"
			s.Policy = string(svc.Spec.ExternalTrafficPolicy)
			for _, ingress := range svc.Status.LoadBalancer.Ingress {
				if ingress.IPMode == nil || *ingress.IPMode == corev1.LoadBalancerIPModeVIP {
					s.IPv4 = addIP(s.IPv4, ingress.IP)
				}
			}
			if svc.Annotations["lbipam.cilium.io/sharing-key"] != "" || svc.Annotations["io.cilium/lb-ipam-sharing-key"] != "" {
				s.Blocked = "SharedAddress"
			}
		default:
			continue
		}
		if !slices.Contains(intent.Addresses, s.AddressType) {
			continue
		}
		if s.Policy == "" {
			s.Policy = "Cluster"
		}
		slices.Sort(s.IPv4)
		s.IPv4 = slices.Compact(s.IPv4)
		_, node := svc.Annotations["service.cilium.io/node"]
		_, selector := svc.Annotations["service.cilium.io/node-selector"]
		if value, ok := svc.Annotations["service.cilium.io/type"]; node || selector || ok && value != string(svc.Spec.Type) {
			s.Blocked = "UnsupportedFrontend"
		}
		if slices.ContainsFunc(s.IPv4, func(ip string) bool { return shared[ip] }) {
			s.Blocked = "SharedAddress"
		}
		rows = append(rows, s)
	}
	slices.SortFunc(rows, func(a, b Resolved) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name), cmp.Compare(a.AddressType, b.AddressType))
	})
	return rows, nil
}

func addIP(ips []string, raw string) []string {
	if ip, err := netip.ParseAddr(raw); err == nil && ip.Is4() {
		return append(ips, ip.String())
	}
	return ips
}

func clusterIPs(svc *corev1.Service) []string {
	if len(svc.Spec.ClusterIPs) > 0 {
		return svc.Spec.ClusterIPs
	}
	return []string{svc.Spec.ClusterIP}
}

// An unselected or deleting Service can still serve traffic for the same address.
func sharedAddresses(all []corev1.Service) map[string]bool {
	owners := make(map[string]types.UID)
	shared := make(map[string]bool)
	for i := range all {
		svc := &all[i]
		claim := func(ip string) {
			if ip == "" {
				return
			}
			if owner, ok := owners[ip]; ok && owner != svc.UID {
				shared[ip] = true
			}
			owners[ip] = svc.UID
		}
		for _, ip := range clusterIPs(svc) {
			claim(ip)
		}
		for _, ip := range svc.Spec.ExternalIPs {
			claim(ip)
		}
		for _, ingress := range svc.Status.LoadBalancer.Ingress {
			claim(ingress.IP)
		}
	}
	return shared
}

// Endpoints joins one namespace's slices to the selected rows.
func Endpoints(rows []Resolved, slicesIn []discovery.EndpointSlice) {
	byName := make(map[types.NamespacedName]*Resolved, len(rows))
	for i := range rows {
		s := &rows[i]
		byName[types.NamespacedName{Namespace: s.Namespace, Name: s.Name}] = s
	}
	for i := range slicesIn {
		slice := &slicesIn[i]
		s := byName[types.NamespacedName{Namespace: slice.Namespace, Name: slice.Labels[discovery.LabelServiceName]}]
		if s == nil || slice.DeletionTimestamp != nil || slice.AddressType != discovery.AddressTypeIPv4 {
			continue
		}
		// Ownerless slices are valid for manually managed backends.
		if slices.ContainsFunc(slice.OwnerReferences, func(ref metav1.OwnerReference) bool {
			return ref.APIVersion == "v1" && ref.Kind == "Service" && (ref.Name != s.Name || ref.UID != s.UID)
		}) {
			continue
		}
		for _, e := range slice.Endpoints {
			if len(e.Addresses) == 0 || e.Conditions.Ready != nil && !*e.Conditions.Ready || e.Conditions.Terminating != nil && *e.Conditions.Terminating {
				continue
			}
			s.Ready = true
			if e.NodeName != nil {
				if s.Local == nil {
					s.Local = make(map[string]bool)
				}
				s.Local[*e.NodeName] = true
			}
		}
	}
}
