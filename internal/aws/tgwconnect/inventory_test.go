package tgwconnect

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestTransportZonesAndInterfaces(t *testing.T) {
	for _, tc := range []struct {
		change, old, new string
		transport        Transport
		invalid          bool
	}{
		{change: "primary", transport: Covered},
		{change: "no provider ID", transport: Covered},
		{"different instance", "<instanceId>i-1", "<instanceId>i-2", Unverified, false},
		{change: "second page denied", invalid: true},
		{"other zone", "<availabilityZone>a", "<availabilityZone>b", OutsideTransport, false},
		{"secondary", "<deviceIndex>0", "<deviceIndex>1", Unverified, false},
		{"detached", "<status>attached", "<status>detached", Unverified, false},
		{"other account", "<ownerId>account", "<ownerId>other", Unverified, true},
		{"wrong subnet", "<subnetId>one", "<subnetId>other", Unverified, true},
		{"wrong VPC", "<vpcId>vpc", "<vpcId>other", Unverified, true},
	} {
		t.Run(tc.change, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				action := r.FormValue("Action")
				var body string
				switch action {
				case "DescribeSubnets":
					if r.FormValue("SubnetId.1") != "one" {
						t.Error("wrong subnet request")
					}
					body = `<DescribeSubnetsResponse><subnetSet><item><subnetId>one</subnetId><availabilityZone>a</availabilityZone><ownerId>account</ownerId><vpcId>vpc</vpcId><state>available</state></item></subnetSet></DescribeSubnetsResponse>`
				case "DescribeNetworkInterfaces":
					if token := r.FormValue("NextToken"); token != "" {
						if token != "more" {
							t.Errorf("unexpected token %q", token)
						}
						if tc.change == "second page denied" {
							w.WriteHeader(http.StatusForbidden)
							return
						}
						_, _ = fmt.Fprint(w, `<DescribeNetworkInterfacesResponse><networkInterfaceSet/></DescribeNetworkInterfacesResponse>`)
						return
					}
					body = `<DescribeNetworkInterfacesResponse><networkInterfaceSet><item><privateIpAddress>10.0.0.1</privateIpAddress><availabilityZone>a</availabilityZone><ownerId>account</ownerId><vpcId>vpc</vpcId><status>in-use</status><attachment><status>attached</status><deviceIndex>0</deviceIndex><instanceId>i-1</instanceId></attachment></item></networkInterfaceSet><nextToken>more</nextToken></DescribeNetworkInterfacesResponse>`
				default:
					t.Errorf("unexpected action %s", action)
				}
				if action == "DescribeNetworkInterfaces" || tc.change == "wrong subnet" {
					body = strings.Replace(body, tc.old, tc.new, 1)
				}
				_, _ = fmt.Fprint(w, body)
			}))
			defer srv.Close()
			c := newClient(aws.Config{Region: "eu-west-1", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}, "cluster", time.Second)
			inv := &Inventory{VPCID: "vpc", owner: "account", subnets: []string{"one"}}
			providers := map[string]string{"10.0.0.1": "aws:///a/i-1", "10.0.0.2": ""}
			if tc.change == "no provider ID" {
				providers["10.0.0.1"] = ""
			}
			got, err := c.VerifyNodes(t.Context(), inv, providers)
			if err != nil && got != nil || (err != nil) != tc.invalid || got["10.0.0.1"] != tc.transport || got["10.0.0.2"] != Unverified {
				t.Fatalf("verified nodes %v: %v", got, err)
			}
		})
	}
}
