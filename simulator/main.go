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
	if len(f.Gateways) == 0 || len(f.Nodes) == 0 {
		log.Fatal("missing gateways or nodes")
	}
	for _, g := range f.Gateways {
		if g.ID == "" || g.Transport == "" || g.ASN == 0 || !g.Router.Is4() || !g.CIDR.Contains(g.Router) || len(g.Subnets) == 0 || len(g.Tables) == 0 {
			log.Fatal("incomplete transit gateway fixture")
		}
	}
	server := http.Server{Addr: ":8080", Handler: &serverState{fixture: f}, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	log.Fatal(server.ListenAndServe())
}

const (
	vpcID = "vpc-0123456789abcdef0"
	owner = "123456789012"
)

type fixture struct {
	Gateways []gateway
	Nodes    []string
}

type gateway struct {
	ID, Transport            string
	Router                   netip.Addr
	CIDR                     netip.Prefix
	ASN                      int64
	Subnets, Tables          []string
	LoseResponses, Collide   bool
	failAction, failCode     string
	lostAttachment, lostPeer bool
}

// Resolve EC2's different references to a single gateway in this inventory.
func (s *serverState) gateway(id string) *gateway {
	for _, p := range s.Peers {
		if p.ID == id {
			id = p.Attachment
			break
		}
	}
	for _, a := range s.Attachments {
		if a.ID == id {
			id = a.Gateway
			break
		}
	}
	for i := range s.Gateways {
		g := &s.Gateways[i]
		if g.ID == id || g.Transport == id {
			return g
		}
	}
	return nil
}
