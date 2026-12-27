// Package operator starts the shared Kubernetes manager and health probes.
package operator

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"

	"k8s.io/client-go/kubernetes/scheme"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/buildinfo"
)

func Run(name string, opts ctrl.Options, setup func(context.Context, ctrl.Manager) error) {
	version := flag.Bool("version", false, "print build identity")
	flag.Parse()
	if *version {
		fmt.Println(name, buildinfo.String())
		return
	}
	ctrl.SetLogger(zap.New())
	if err := start(ctrl.SetupSignalHandler(), opts, setup); err != nil {
		ctrl.Log.Error(err, "operator stopped", "command", name)
		os.Exit(1)
	}
}

func start(ctx context.Context, opts ctrl.Options, setup func(context.Context, ctrl.Manager) error) error {
	if opts.Metrics.BindAddress == "" {
		opts.Metrics.BindAddress = "0"
	}
	opts.Scheme = scheme.Scheme
	if err := api.AddToScheme(opts.Scheme); err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), opts)
	if err != nil {
		return err
	}
	if err := setup(ctx, mgr); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("cache", func(r *http.Request) error {
		if !mgr.GetCache().WaitForCacheSync(r.Context()) {
			return fmt.Errorf("waiting for cache")
		}
		return nil
	}); err != nil {
		return err
	}
	return mgr.Start(ctx)
}
