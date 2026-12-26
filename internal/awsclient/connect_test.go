package awsclient

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	corev1 "k8s.io/api/core/v1"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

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
			s, err := Assignment(&g, &node, types.TransitGatewayConnectPeer{
				TransitGatewayConnectPeerId: aws.String("tgw-connect-peer-00000000000000001"), ConnectPeerConfiguration: config,
			}, 5)
			if name == "valid" {
				if err != nil || s.AssignmentGeneration != 5 || s.GRE.RemoteAddresses[0] != "169.254.100.2" {
					t.Fatalf("bad assignment: %+v %v", s, err)
				}
			} else if err == nil {
				t.Fatalf("accepted %+v", s)
			}
		})
	}
}
