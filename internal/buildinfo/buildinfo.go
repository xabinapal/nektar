// Package buildinfo reports metadata embedded by the linker.
package buildinfo

import "fmt"

var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

// String returns the build identity without consulting the local checkout.
func String() string {
	return fmt.Sprintf("%s commit=%s build_date=%s", version, commit, buildDate)
}
