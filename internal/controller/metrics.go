package controller

import (
	"time"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	requests = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nektar_ec2_operations_total", Help: "EC2 SDK operations before internal retries."}, []string{"operation"})
	paths    = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "nektar_gateway_min_configured_paths", Help: "Fewest configured paths across selected Services. Absent when unknown."}, []string{"namespace", "gateway"})
	blocked  = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "nektar_gateway_blocked", Help: "Gateway cannot make progress on its current assignments."}, []string{"namespace", "gateway"})
	recovery = prometheus.NewHistogram(prometheus.HistogramOpts{Name: "nektar_assignment_recovery_seconds", Help: "Time from unresolved assignments to resolution, including replacement.", Buckets: []float64{1, 5, 10, 30, 60, 120, 300, 600}})
)

func init() { metrics.Registry.MustRegister(requests, paths, blocked, recovery) }

func forgetMetrics(namespace, name string) {
	paths.DeleteLabelValues(namespace, name)
	blocked.DeleteLabelValues(namespace, name)
}

func observeGateway(g *api.NektarGateway, c metav1.Condition, before api.GatewayStatus) {
	b := blocked.WithLabelValues(g.Namespace, g.Name)
	b.Set(0)
	if c.Status != metav1.ConditionTrue {
		if c.Reason != "Progressing" {
			b.Set(1)
		}
		paths.DeleteLabelValues(g.Namespace, g.Name)
		return
	}
	if prev := meta.FindStatusCondition(before.Conditions, c.Type); prev != nil && prev.Status != metav1.ConditionTrue {
		recovery.Observe(time.Since(prev.LastTransitionTime.Time).Seconds())
	}
	if len(g.Status.Services) == 0 {
		paths.DeleteLabelValues(g.Namespace, g.Name)
		return
	}
	count := g.Status.Services[0].ConfiguredPaths
	for _, s := range g.Status.Services {
		count = min(count, s.ConfiguredPaths)
	}
	paths.WithLabelValues(g.Namespace, g.Name).Set(float64(count))
}
