//go:build !linux

package agent

import (
	"errors"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func apply(api.TunnelSpec) (api.TunnelStatus, error) {
	return api.TunnelStatus{}, errors.New("GRE reconciliation requires Linux")
}
