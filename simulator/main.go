// Command simulator serves the lab's read-only EC2 Query fixture.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"html/template"
	"log"
	"net/http"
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
	if f.ClusterUID == "" || f.GatewayUID == "" || f.Router == "" || len(f.Peers) == 0 {
		log.Fatal("incomplete Connect fixture")
	}
	server := http.Server{Addr: ":8080", Handler: f, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	log.Fatal(server.ListenAndServe())
}

const (
	gatewayID    = "tgw-0123456789abcdef0"
	attachmentID = "tgw-attach-00000000000000001"
)

type fixture struct {
	ClusterUID, GatewayUID, Router string
	Peers                          []peer
}

type peer struct {
	ID, Assignment, Outer, Inside, Local string
	Neighbors                            [2]string
}

// Support just the filtered reads used by the Controller. Reject other
// operations explicitly so an unsupported request cannot look successful.
func (f fixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/xml")
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if r.Method != http.MethodPost || r.ParseForm() != nil || r.PostForm.Get("Version") != "2016-11-15" {
		queryError(w, "InvalidParameterValue")
		return
	}
	action := r.PostForm.Get("Action")
	filter, id := "transit-gateway-id", gatewayID
	switch action {
	case "DescribeTransitGatewayConnects":
	case "DescribeTransitGatewayConnectPeers":
		filter, id = "transit-gateway-attachment-id", attachmentID
	default:
		queryError(w, "InvalidAction")
		return
	}
	if r.PostForm.Get("Filter.1.Name") != filter || len(r.PostForm["Filter.1.Value.1"]) != 1 || len(r.PostForm) != 4 {
		queryError(w, "InvalidParameterValue")
		return
	}
	var data any
	if r.PostForm.Get("Filter.1.Value.1") == id {
		data = f
	}
	if err := responses.ExecuteTemplate(w, action, data); err != nil {
		log.Print(err)
	}
}

func queryError(w http.ResponseWriter, code string) {
	w.WriteHeader(http.StatusBadRequest)
	fmt.Fprintf(w, "<Response><Errors><Error><Code>%s</Code><Message>Unsupported EC2 query</Message></Error></Errors><RequestID>local</RequestID></Response>", code)
}

var responses = template.Must(template.New("ec2").Parse(`
{{define "ownership"}}
<item><key>nektar.dvzr.io/managed</key><value>true</value></item>
<item><key>nektar.dvzr.io/cluster-uid</key><value>{{.ClusterUID}}</value></item>
<item><key>nektar.dvzr.io/gateway-uid</key><value>{{.GatewayUID}}</value></item>
{{end}}
{{define "DescribeTransitGatewayConnects"}}<DescribeTransitGatewayConnectsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
<requestId>local</requestId><transitGatewayConnectSet>{{with .}}<item>
  <transitGatewayId>` + gatewayID + `</transitGatewayId>
  <transportTransitGatewayAttachmentId>tgw-attach-0123456789abcdef0</transportTransitGatewayAttachmentId>
  <transitGatewayAttachmentId>` + attachmentID + `</transitGatewayAttachmentId>
  <state>available</state><options><protocol>gre</protocol></options>
  <tagSet>{{template "ownership" .}}</tagSet>
</item>{{end}}</transitGatewayConnectSet></DescribeTransitGatewayConnectsResponse>{{end}}
{{define "DescribeTransitGatewayConnectPeers"}}<DescribeTransitGatewayConnectPeersResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
<requestId>local</requestId><transitGatewayConnectPeerSet>{{with .}}{{range $peer := .Peers}}<item>
  <transitGatewayAttachmentId>` + attachmentID + `</transitGatewayAttachmentId>
  <transitGatewayConnectPeerId>{{.ID}}</transitGatewayConnectPeerId>
  <state>available</state>
  <tagSet>{{template "ownership" $}}<item><key>nektar.dvzr.io/assignment</key><value>{{.Assignment}}</value></item></tagSet>
  <connectPeerConfiguration>
    <protocol>gre</protocol><peerAddress>{{.Outer}}</peerAddress><transitGatewayAddress>{{$.Router}}</transitGatewayAddress>
    <insideCidrBlocks><item>{{.Inside}}</item></insideCidrBlocks>
    <bgpConfigurations>{{range .Neighbors}}<item>
      <peerAddress>{{$peer.Local}}</peerAddress><peerAsn>65010</peerAsn>
      <transitGatewayAddress>{{.}}</transitGatewayAddress><transitGatewayAsn>64512</transitGatewayAsn>
    </item>{{end}}</bgpConfigurations>
  </connectPeerConfiguration>
</item>{{end}}{{end}}</transitGatewayConnectPeerSet></DescribeTransitGatewayConnectPeersResponse>{{end}}`))
