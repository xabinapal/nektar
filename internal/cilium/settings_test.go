package cilium

import "testing"

func TestDatapathSettings(t *testing.T) {
	s := Settings{"kube-proxy-replacement": "true"}
	if s.ClusterIPBlock() != "ExternalClusterIPDisabled" || s.DeviceExcluded("nkt0") {
		t.Fatal("automatic device selection and external ClusterIP access are independent")
	}
	s["devices"] = "eth0 !nkt0 nkt+"
	s["bpf-lb-external-clusterip"] = "true"
	if !s.DeviceExcluded("nkt0") || s.DeviceExcluded("nkt1") || s.ClusterIPBlock() != "" {
		t.Fatal("Cilium applies the first matching filter")
	}
	s["devices"] = "eth0"
	if !s.DeviceExcluded("nkt1") {
		t.Fatal("an explicit allow list omitted the tunnel")
	}
	s["force-device-detection"] = "true"
	if s.DeviceExcluded("nkt1") {
		t.Fatal("automatic selection can supplement the allow list")
	}
	s = Settings{"kube-proxy-replacement": "false", "devices": "eth0"}
	if s.ClusterIPBlock() != "" || s.DeviceExcluded("nkt0") {
		t.Fatal("applied Cilium service settings to kube-proxy")
	}
}
