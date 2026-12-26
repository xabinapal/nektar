// Command simulator serves the lab's development EC2 Query endpoint.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"time"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	showVersion := flag.Bool("version", false, "print build identity")
	flag.Parse()
	if *showVersion {
		fmt.Printf("nektar-tgw-simulator %s commit=%s build_date=%s\n", version, commit, buildDate)
		return
	}
	var f fixture
	if err := json.Unmarshal([]byte(os.Getenv("NEKTAR_FIXTURE")), &f); err != nil {
		log.Fatal(err)
	}
	if !f.Router.Is4() || len(f.Nodes) == 0 {
		log.Fatal("missing router or nodes")
	}
	server := http.Server{Addr: ":8080", Handler: &serverState{fixture: f}, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	log.Fatal(server.ListenAndServe())
}

const (
	gatewayID   = "tgw-0123456789abcdef0"
	transportID = "tgw-attach-0123456789abcdef0"
	vpcID       = "vpc-0123456789abcdef0"
	owner       = "123456789012"
)

type fixture struct {
	Router        netip.Addr
	Nodes         []string
	LoseResponses bool
	Collide       bool
}
