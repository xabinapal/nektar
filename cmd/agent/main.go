// Command agent reconciles the local host for assigned tunnels.
package main

import (
	"context"
	"os"

	"k8s.io/apimachinery/pkg/fields"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/agent"
	"github.com/dvzrio/nektar/internal/operator"
)

func main() {
	node := os.Getenv("NODE_NAME")
	opts := ctrl.Options{HealthProbeBindAddress: ":9081"}
	opts.Cache.ByObject = map[client.Object]cache.ByObject{
		&api.NektarTunnel{}: {Field: fields.OneTermEqualSelector("spec.nodeRef.name", node)},
	}
	operator.Run("nektar-agent", opts, func(_ context.Context, mgr ctrl.Manager) error {
		return agent.Setup(mgr, node)
	})
}
