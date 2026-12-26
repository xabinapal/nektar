// Command simulator prints the build identity of the development TGW Simulator.
package main

import "fmt"

var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	fmt.Printf("nektar-tgw-simulator %s commit=%s build_date=%s\n", version, commit, buildDate)
}
