// Command controller resolves gateway intent into node assignments.
package main

import (
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/dvzrio/nektar/internal/controller"
	"github.com/dvzrio/nektar/internal/operator"
)

func main() {
	operator.Run("nektar-controller", ctrl.Options{
		HealthProbeBindAddress: ":9082",
		LeaderElection:         true,
		LeaderElectionID:       "controller.nektar.dvzr.io",
	}, controller.Setup)
}
