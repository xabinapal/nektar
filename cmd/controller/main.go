// Command controller resolves gateway intent into node assignments.
package main

import (
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/dvzrio/nektar/internal/controller"
	"github.com/dvzrio/nektar/internal/operator"
)

func main() {
	operator.Run("nektar-controller", ctrl.Options{
		HealthProbeBindAddress: ":9082",
		Metrics:                server.Options{BindAddress: "127.0.0.1:8080"},
		LeaderElection:         true,
		LeaderElectionID:       "controller.nektar.dvzr.io",
	}, controller.Setup)
}
