package main

import (
	"cmp"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
)

type tag struct {
	Key   string `xml:"key"`
	Value string `xml:"value"`
}

type attachment struct {
	ID          string   `xml:"transitGatewayAttachmentId"`
	Gateway     string   `xml:"transitGatewayId"`
	Transport   string   `xml:"transportTransitGatewayAttachmentId"`
	Protocol    string   `xml:"options>protocol"`
	State       string   `xml:"state"`
	Tags        []tag    `xml:"tagSet>item"`
	Association string   `xml:"-"`
	Propagation []string `xml:"-"`
	Disabling   string   `xml:"-" json:",omitempty"`
}

type neighbor struct {
	Local     string `xml:"peerAddress"`
	Remote    string `xml:"transitGatewayAddress"`
	ASN       int64  `xml:"peerAsn"`
	RemoteASN int64  `xml:"transitGatewayAsn"`
}

type peer struct {
	Gateway    string     `xml:"-"`
	ID         string     `xml:"transitGatewayConnectPeerId"`
	Attachment string     `xml:"transitGatewayAttachmentId"`
	State      string     `xml:"state"`
	Tags       []tag      `xml:"tagSet>item"`
	Protocol   string     `xml:"connectPeerConfiguration>protocol"`
	Outer      string     `xml:"connectPeerConfiguration>peerAddress"`
	Router     string     `xml:"connectPeerConfiguration>transitGatewayAddress"`
	Inside     string     `xml:"connectPeerConfiguration>insideCidrBlocks>item"`
	Neighbors  []neighbor `xml:"connectPeerConfiguration>bgpConfigurations>item"`
}

type serverState struct {
	sync.Mutex
	fixture
	Attachments                    []attachment
	Peers                          []peer
	AttachmentCreates, PeerCreates int
	foreign                        int
	Requests                       map[string]int
}

// The router fixture reads inventory independently of Kubernetes. EC2
// mutations and fault injection are confined to this in-memory server.
func (s *serverState) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/inventory" {
		s.Lock()
		defer s.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s)
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if r.Method != http.MethodPost || r.ParseForm() != nil {
		queryError(w, "InvalidParameterValue")
		return
	}
	s.Lock()
	defer s.Unlock()
	action := r.PostForm.Get("Action")
	// Hold a single API failure across retries without restarting the fixture.
	if r.URL.Path == "/fault" {
		g := s.gateway(r.PostForm.Get("Gateway"))
		if g == nil {
			queryError(w, "InvalidTransitGatewayID.NotFound")
			return
		}
		// Faults must resolve to one TGW. Subnets and ENIs belong to the shared VPC.
		switch action {
		case "DescribeTransitGateways", "CreateTransitGatewayConnect", "CreateTransitGatewayConnectPeer", "DeleteTransitGatewayConnectPeer", "":
		default:
			queryError(w, "InvalidParameterValue")
			return
		}
		code := r.PostForm.Get("Code")
		if action == "" && code != "" {
			queryError(w, "InvalidParameterValue")
			return
		}
		switch code {
		case "", "UnauthorizedOperation", "RequestLimitExceeded", "TransitGatewayConnectPeerLimitExceeded", "TransitGatewayAttachmentLimitExceeded":
			g.failAction, g.failCode = action, code
			w.WriteHeader(http.StatusNoContent)
		default:
			queryError(w, "InvalidParameterValue")
		}
		return
	}
	if action == "" || r.PostForm.Get("Version") != "2016-11-15" {
		queryError(w, "InvalidParameterValue")
		return
	}
	if s.Requests == nil {
		s.Requests = make(map[string]int)
	}
	s.Requests[action]++
	q := r.PostForm
	g := s.gateway(cmp.Or(q.Get("TransitGatewayIds.1"), q.Get("TransportTransitGatewayAttachmentId"),
		q.Get("TransitGatewayAttachmentId"), q.Get("TransitGatewayAttachmentIds.1"), q.Get("TransitGatewayConnectPeerId"),
		q.Get("TransitGatewayConnectPeerIds.1"), q.Get("Filter.1.Value.1")))
	if g != nil && action == g.failAction && g.failCode != "" {
		queryError(w, g.failCode)
		return
	}
	body, code := s.query(g, action, q)
	if code != "" {
		queryError(w, code)
		return
	}
	// Lose the first successful response of each kind on this gateway.
	if g != nil && g.LoseResponses && ((action == "CreateTransitGatewayConnect" && !g.lostAttachment) ||
		(action == "CreateTransitGatewayConnectPeer" && !g.lostPeer)) {
		if action == "CreateTransitGatewayConnect" {
			g.lostAttachment = true
		} else {
			g.lostPeer = true
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintf(w, `<%sResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>local</requestId>%s</%sResponse>`, action, body, action)
}

func queryError(w http.ResponseWriter, code string) {
	w.WriteHeader(http.StatusBadRequest)
	fmt.Fprintf(w, "<Response><Errors><Error><Code>%s</Code><Message>Rejected EC2 query</Message></Error></Errors><RequestID>local</RequestID></Response>", code)
}

func element(name string, v any) string {
	var out strings.Builder
	e := xml.NewEncoder(&out)
	if err := e.EncodeElement(v, xml.StartElement{Name: xml.Name{Local: name}}); err != nil {
		panic(err)
	}
	return out.String()
}

func tags(q url.Values) []tag {
	var result []tag
	for i := 1; ; i++ {
		prefix := fmt.Sprintf("TagSpecification.1.Tag.%d.", i)
		if q.Get(prefix+"Key") == "" {
			return result
		}
		result = append(result, tag{q.Get(prefix + "Key"), q.Get(prefix + "Value")})
	}
}

func (s *serverState) query(g *gateway, action string, q url.Values) (string, string) {
	id := q.Get("TransitGatewayAttachmentId")
	filter := q.Get("Filter.1.Value.1")
	name := q.Get("Filter.1.Name")
	if action != "DescribeNetworkInterfaces" && q.Has("Filter.2.Name") {
		return "", "InvalidParameterValue"
	}
	switch action {
	case "DescribeTransitGateways":
		if g == nil || q.Get("TransitGatewayIds.1") != g.ID {
			return "", "InvalidTransitGatewayID.NotFound"
		}

		return fmt.Sprintf(`<transitGatewaySet><item><transitGatewayId>%s</transitGatewayId><ownerId>%s</ownerId><state>available</state><options><amazonSideAsn>%d</amazonSideAsn><transitGatewayCidrBlocks><item>%s</item></transitGatewayCidrBlocks></options></item></transitGatewaySet>`, g.ID, owner, g.ASN, g.CIDR), ""
	case "DescribeTransitGatewayVpcAttachments":
		if g == nil || q.Get("TransitGatewayAttachmentIds.1") != g.Transport {
			return "", "InvalidTransitGatewayAttachmentID.NotFound"
		}
		var subnets string
		for _, subnet := range g.Subnets {
			subnets += element("item", subnet)
		}
		return fmt.Sprintf(`<transitGatewayVpcAttachments><item><transitGatewayId>%s</transitGatewayId><transitGatewayAttachmentId>%s</transitGatewayAttachmentId><vpcId>%s</vpcId><vpcOwnerId>%s</vpcOwnerId><state>available</state><subnetIds>%s</subnetIds></item></transitGatewayVpcAttachments>`, g.ID, g.Transport, vpcID, owner, subnets), ""
	case "DescribeSubnets":
		var items strings.Builder
		for i := 1; ; i++ {
			id := q.Get("SubnetId." + strconv.Itoa(i))
			if id == "" {
				break
			}
			zone := -1
			for _, gateway := range s.Gateways {
				if zone = slices.Index(gateway.Subnets, id); zone >= 0 {
					break
				}
			}
			if zone < 0 {
				return "", "InvalidSubnetID.NotFound"
			}
			fmt.Fprintf(&items, `<item><subnetId>%s</subnetId><ownerId>%s</ownerId><vpcId>%s</vpcId><availabilityZone>zone-%d</availabilityZone><state>available</state></item>`, id, owner, vpcID, zone)
		}
		return "<subnetSet>" + items.String() + "</subnetSet>", ""
	case "DescribeNetworkInterfaces":
		vpc, addresses := "Filter.1.", "Filter.2."
		if name == "private-ip-address" {
			vpc, addresses = addresses, vpc
		}
		if q.Get(vpc+"Name") != "vpc-id" || q.Get(addresses+"Name") != "private-ip-address" || q.Has("Filter.3.Name") {
			return "", "InvalidParameterValue"
		}
		var items strings.Builder
		for i := 1; q.Get(vpc+"Value.1") == vpcID; i++ {
			ip := q.Get(addresses + "Value." + strconv.Itoa(i))
			if ip == "" {
				break
			}
			if zone := slices.Index(s.Nodes, ip); zone >= 0 {
				fmt.Fprintf(&items, `<item><vpcId>%s</vpcId><ownerId>%s</ownerId><status>in-use</status><availabilityZone>zone-%d</availabilityZone><attachment><status>attached</status><deviceIndex>0</deviceIndex><instanceId>i-%017x</instanceId></attachment>%s</item>`, vpcID, owner, zone%3, zone+1, element("privateIpAddress", ip))
			}
		}
		return "<networkInterfaceSet>" + items.String() + "</networkInterfaceSet>", ""
	case "CreateTransitGatewayConnect":
		if q.Get("TagSpecification.1.ResourceType") != "transit-gateway-attachment" || g == nil || q.Get("TransportTransitGatewayAttachmentId") != g.Transport || q.Get("Options.Protocol") != "gre" {
			return "", "InvalidParameterValue"
		}
		s.AttachmentCreates++
		a := attachment{ID: fmt.Sprintf("tgw-attach-%017x", s.AttachmentCreates), Gateway: g.ID, Transport: g.Transport, Protocol: "gre", State: "pending", Tags: tags(q), Association: g.Tables[0], Propagation: []string{g.Tables[0]}}
		s.Attachments = append(s.Attachments, a)
		return element("transitGatewayConnect", a), ""
	case "DescribeTransitGatewayConnects":
		if (name != "" || filter != "") && (name != "transit-gateway-id" || filter == "") {
			return "", "InvalidParameterValue"
		}
		var items string
		lookup := q.Get("TransitGatewayAttachmentIds.1")
		for i, a := range s.Attachments {
			if lookup != "" && lookup != a.ID {
				continue
			}
			if filter != "" && filter != a.Gateway {
				continue
			}
			items += element("item", a)
			s.Attachments[i].State = advance(a.State)
		}
		if lookup != "" && items == "" {
			return "", "InvalidTransitGatewayAttachmentID.NotFound"
		}
		s.Attachments = slices.DeleteFunc(s.Attachments, func(a attachment) bool { return a.State == "gone" })
		return "<transitGatewayConnectSet>" + items + "</transitGatewayConnectSet>", ""
	case "CreateTransitGatewayConnectPeer":
		if g == nil || q.Get("TagSpecification.1.ResourceType") != "transit-gateway-connect-peer" || !slices.ContainsFunc(s.Attachments, func(a attachment) bool { return a.ID == id && a.State == "available" }) {
			return "", "InvalidTransitGatewayAttachmentID.NotFound"
		}
		return s.createPeer(g, id, q)
	case "DescribeTransitGatewayConnectPeers":
		if (name != "" || filter != "") && (name != "transit-gateway-attachment-id" || filter == "") {
			return "", "InvalidParameterValue"
		}
		var items string
		attachments := map[string]bool{}
		for i := 1; ; i++ {
			value := q.Get("Filter.1.Value." + strconv.Itoa(i))
			if value == "" {
				break
			}
			attachments[value] = true
		}
		lookup := q.Get("TransitGatewayConnectPeerIds.1")
		for i, p := range s.Peers {
			if lookup != "" && lookup != p.ID {
				continue
			}
			if len(attachments) != 0 && !attachments[p.Attachment] {
				continue
			}
			items += element("item", p)
			s.Peers[i].State = advance(p.State)
		}
		if lookup != "" && items == "" {
			return "", "InvalidTransitGatewayConnectPeerID.NotFound"
		}
		s.Peers = slices.DeleteFunc(s.Peers, func(p peer) bool { return p.State == "gone" })
		return "<transitGatewayConnectPeerSet>" + items + "</transitGatewayConnectPeerSet>", ""
	case "DeleteTransitGatewayConnectPeer":
		for i, p := range s.Peers {
			if p.ID == q.Get("TransitGatewayConnectPeerId") {
				s.Peers[i].State = "deleting"
				return element("transitGatewayConnectPeer", s.Peers[i]), ""
			}
		}
		return "", "InvalidTransitGatewayConnectPeerID.NotFound"
	case "DeleteTransitGatewayConnect":
		if slices.ContainsFunc(s.Peers, func(p peer) bool { return p.Attachment == id }) {
			return "", "DependencyViolation"
		}
		for i, a := range s.Attachments {
			if a.ID == id {
				s.Attachments[i].State = "deleting"
				return element("transitGatewayConnect", s.Attachments[i]), ""
			}
		}
		return "", "InvalidTransitGatewayAttachmentID.NotFound"
	default:
		return s.routing(g, action, q)
	}
}

func advance(state string) string {
	switch state {
	case "pending":
		return "available"
	case "deleting":
		return "deleted"
	case "deleted":
		return "gone"
	}
	return state
}

func (s *serverState) createPeer(g *gateway, id string, q url.Values) (string, string) {
	outer := q.Get("PeerAddress")
	inside, err := netip.ParsePrefix(q.Get("InsideCidrBlocks.1"))
	if err != nil || !inside.Addr().Is4() || !inside.Addr().IsLinkLocalUnicast() || inside.Bits() != 29 || inside != inside.Masked() || !slices.Contains(s.Nodes, outer) {
		return "", "InvalidParameterValue"
	}
	ip := inside.Addr().As4()
	asn, err := strconv.ParseInt(q.Get("BgpOptions.PeerAsn"), 10, 64)
	if err != nil || asn < 1 || (ip[2] <= 5 && ip[3] == 0) || (ip[2] == 169 && ip[3] == 248) {
		return "", "InvalidParameterValue"
	}
	count := 0
	for _, p := range s.Peers {
		if p.Gateway == g.ID && (p.Inside == inside.String() || p.Outer == outer) {
			return "", "InvalidParameterValue"
		}
		if p.Attachment == id {
			count++
		}
	}
	if count >= 4 {
		return "", "TransitGatewayConnectPeerLimitExceeded"
	}
	// An independent owner takes the first requested /29 after discovery.
	if g.Collide {
		g.Collide = false
		s.foreign++
		other := fmt.Sprintf("tgw-attach-f%016x", s.foreign)
		s.Attachments = append(s.Attachments, attachment{ID: other, Gateway: g.ID, Transport: g.Transport, Protocol: "gre", State: "available", Association: g.Tables[0], Propagation: []string{g.Tables[0]}})
		s.Peers = append(s.Peers, peer{Gateway: g.ID, ID: fmt.Sprintf("tgw-connect-peer-f%016x", s.foreign), Attachment: other, State: "available", Protocol: "gre", Inside: inside.String(), Outer: "192.0.2.1"})
		return "", "InvalidParameterValue"
	}
	s.PeerCreates++
	p := peer{Gateway: g.ID, ID: fmt.Sprintf("tgw-connect-peer-%017x", s.PeerCreates), Attachment: id, State: "pending", Tags: tags(q), Protocol: "gre", Outer: outer, Router: g.Router.String(), Inside: inside.String()}
	local := inside.Addr().Next()
	for _, remote := range []netip.Addr{local.Next(), local.Next().Next()} {
		p.Neighbors = append(p.Neighbors, neighbor{local.String(), remote.String(), asn, g.ASN})
	}
	s.Peers = append(s.Peers, p)
	return element("transitGatewayConnectPeer", p), ""
}
