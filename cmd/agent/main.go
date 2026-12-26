// Command agent prints the build identity of the Nektar Agent.
package main

import (
	"fmt"

	"github.com/dvzrio/nektar/internal/buildinfo"
)

func main() {
	fmt.Println("nektar-agent", buildinfo.String())
}
