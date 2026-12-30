package cilium

import (
	"context"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Settings is the declared Cilium configuration for one reconciliation.
type Settings map[string]string

func (r Client) Settings(ctx context.Context, namespace string) (Settings, error) {
	var config corev1.ConfigMap
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "cilium-config"}, &config); err != nil {
		return nil, err
	}
	return config.Data, nil
}

func (s Settings) ClusterIPBlock() string {
	external := s["bpf-lb-external-clusterip"]
	switch {
	case s["kube-proxy-replacement"] == "false" || external == "true":
		return ""
	case s["kube-proxy-replacement"] == "true" && (external == "false" || external == ""):
		return "ExternalClusterIPDisabled"
	default:
		return "ExternalClusterIPUnknown"
	}
}

// Only an explicit exclusion can rule out a device. Cilium checks the first
// matching filter before falling back to automatic device detection.
func (s Settings) DeviceExcluded(device string) bool {
	if s["kube-proxy-replacement"] != "true" {
		return false
	}
	filters := strings.Fields(s["devices"])
	for _, entry := range filters {
		name, exclude := strings.CutPrefix(entry, "!")
		if name == device || strings.HasSuffix(name, "+") && strings.HasPrefix(device, strings.TrimRight(name, "+")) {
			return exclude
		}
	}
	return len(filters) > 0 && s["force-device-detection"] != "true"
}
