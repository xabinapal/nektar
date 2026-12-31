package tgwconnect

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	corev1 "k8s.io/api/core/v1"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func TestInventoryPages(t *testing.T) {
	const connects, peers = "DescribeTransitGatewayConnects", "DescribeTransitGatewayConnectPeers"
	for _, deny := range []string{"none", connects, peers} {
		t.Run(deny, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				action := r.FormValue("Action")
				id, next := "one", "<nextToken>second</nextToken>"
				if r.FormValue("NextToken") == "second" {
					if action == deny {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					id, next = "two", ""
				}
				var body string
				switch action {
				case "DescribeTransitGateways":
					body = `<DescribeTransitGatewaysResponse><transitGatewaySet><item><transitGatewayId>tgw</transitGatewayId><ownerId>owner</ownerId><state>available</state><options><amazonSideAsn>64512</amazonSideAsn><transitGatewayCidrBlocks><item>10.30.0.0/24</item></transitGatewayCidrBlocks></options></item></transitGatewaySet></DescribeTransitGatewaysResponse>`
				case "DescribeTransitGatewayVpcAttachments":
					body = `<DescribeTransitGatewayVpcAttachmentsResponse><transitGatewayVpcAttachments><item><transitGatewayId>tgw</transitGatewayId><transitGatewayAttachmentId>transport</transitGatewayAttachmentId><vpcId>vpc</vpcId><vpcOwnerId>owner</vpcOwnerId><state>available</state></item></transitGatewayVpcAttachments></DescribeTransitGatewayVpcAttachmentsResponse>`
				case connects:
					body = fmt.Sprintf("<DescribeTransitGatewayConnectsResponse><transitGatewayConnectSet><item><transitGatewayAttachmentId>%s</transitGatewayAttachmentId><state>available</state></item></transitGatewayConnectSet>%s</DescribeTransitGatewayConnectsResponse>", id, next)
				case peers:
					if r.FormValue("Filter.1.Value.2") != "two" {
						t.Error("second attachment missing from peer lookup")
					}
					body = fmt.Sprintf("<DescribeTransitGatewayConnectPeersResponse><transitGatewayConnectPeerSet><item><transitGatewayAttachmentId>%s</transitGatewayAttachmentId><state>available</state></item></transitGatewayConnectPeerSet>%s</DescribeTransitGatewayConnectPeersResponse>", id, next)
				default:
					t.Errorf("unexpected action %s", action)
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				_, _ = fmt.Fprint(w, body)
			}))
			defer srv.Close()
			c := newClient(aws.Config{Region: "eu-west-1", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}, "cluster", time.Second)
			var g api.NektarGateway
			g.Spec.AWS.TransitGatewayConnect.TransitGatewayID, g.Spec.AWS.TransitGatewayConnect.TransportAttachmentID = "tgw", "transport"
			inv, err := c.Inspect(t.Context(), &g)
			if deny != "none" {
				if err == nil || inv != nil {
					t.Fatal("returned partial inventory")
				}
			} else if err != nil || inv.Count("one") != 1 || inv.Count("two") != 1 {
				t.Fatalf("incomplete inventory: %+v, %v", inv, err)
			}
		})
	}
}

func TestPeerIdentity(t *testing.T) {
	var g api.NektarGateway
	g.Spec.BGP.LocalASN = 65010
	var node corev1.Node
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}}
	neighbor := func(address string) types.TransitGatewayAttachmentBgpConfiguration {
		return types.TransitGatewayAttachmentBgpConfiguration{
			PeerAddress: aws.String("169.254.100.1"), PeerAsn: aws.Int64(65010),
			TransitGatewayAddress: aws.String(address), TransitGatewayAsn: aws.Int64(64512),
		}
	}
	for name, change := range map[string]func(*types.TransitGatewayConnectPeerConfiguration){
		"valid":       func(*types.TransitGatewayConnectPeerConfiguration) {},
		"other node":  func(c *types.TransitGatewayConnectPeerConfiguration) { c.PeerAddress = aws.String("10.0.0.3") },
		"unaligned":   func(c *types.TransitGatewayConnectPeerConfiguration) { c.InsideCidrBlocks[0] = "169.254.100.1/29" },
		"one session": func(c *types.TransitGatewayConnectPeerConfiguration) { c.BgpConfigurations = c.BgpConfigurations[:1] },
		"duplicate":   func(c *types.TransitGatewayConnectPeerConfiguration) { c.BgpConfigurations[1] = c.BgpConfigurations[0] },
		"wrong subnet": func(c *types.TransitGatewayConnectPeerConfiguration) {
			c.BgpConfigurations[1] = neighbor("169.254.100.10")
		},
		"asn mismatch": func(c *types.TransitGatewayConnectPeerConfiguration) {
			c.BgpConfigurations[1].PeerAsn = aws.Int64(65011)
		},
	} {
		t.Run(name, func(t *testing.T) {
			config := &types.TransitGatewayConnectPeerConfiguration{
				Protocol: "gre", PeerAddress: aws.String("10.0.0.1"), TransitGatewayAddress: aws.String("10.0.0.2"),
				InsideCidrBlocks:  []string{"169.254.100.0/29"},
				BgpConfigurations: []types.TransitGatewayAttachmentBgpConfiguration{neighbor("169.254.100.3"), neighbor("169.254.100.2")},
			}
			change(config)
			p := Peer{raw: &types.TransitGatewayConnectPeer{
				TransitGatewayConnectPeerId: aws.String("tgw-connect-peer-00000000000000001"), ConnectPeerConfiguration: config,
			}}
			s, err := p.Assignment(&g, &node, api.AddressLeaseSpec{AssignmentGeneration: 5, GatewayRef: api.GatewayReference{Name: "edge", UID: "gateway"}})
			if name == "valid" {
				if err != nil || s.GatewayRef.UID != "gateway" || s.AssignmentGeneration != 5 || s.GRE.RemoteAddresses[0] != "169.254.100.2" {
					t.Fatalf("bad assignment: %+v %v", s, err)
				}
				if p.Established() != nil {
					t.Fatal("treated missing remote status as two down sessions")
				}
				config.BgpConfigurations[0].BgpStatus = types.BgpStatusUp
				config.BgpConfigurations[1].BgpStatus = types.BgpStatusDown
				if up := p.Established(); len(up) != 1 || up[0] != "169.254.100.3" {
					t.Fatalf("remote session on the wrong neighbor: %v", up)
				}
			} else if err == nil {
				t.Fatalf("accepted %+v", s)
			}
		})
	}
}
