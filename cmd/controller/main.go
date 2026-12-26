// Command controller prints the build identity of the Nektar Controller.
package main

import (
	"fmt"

	"github.com/dvzrio/nektar/internal/buildinfo"
)

func main() {
	fmt.Println("nektar-controller", buildinfo.String())
}
