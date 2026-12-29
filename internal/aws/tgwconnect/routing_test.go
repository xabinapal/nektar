package tgwconnect

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func TestObserveTables(t *testing.T) {
	for _, tc := range []struct {
		association, propagation string
		stable                   bool
	}{
		{"associated", "enabled", true},
		{"associating", "enabled", false},
		{"disassociating", "enabled", false},
		{"associated", "enabling", false},
		{"associated", "disabling", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			action := r.FormValue("Action")
			switch action {
			case "DescribeTransitGatewayAttachments":
				_, _ = fmt.Fprintf(w, `<DescribeTransitGatewayAttachmentsResponse><transitGatewayAttachments><item>
<transitGatewayId>tgw</transitGatewayId><transitGatewayAttachmentId>owned</transitGatewayAttachmentId>
<resourceType>connect</resourceType><state>available</state>
<association><transitGatewayRouteTableId>return</transitGatewayRouteTableId><state>%s</state></association>
</item></transitGatewayAttachments></DescribeTransitGatewayAttachmentsResponse>`, tc.association)
			case "GetTransitGatewayAttachmentPropagations":
				id, state, next := "shared", "enabled", "<nextToken>second</nextToken>"
				if r.FormValue("NextToken") == "second" {
					id, state, next = "prod", tc.propagation, ""
				}
				_, _ = fmt.Fprintf(w, `<GetTransitGatewayAttachmentPropagationsResponse>%s<transitGatewayAttachmentPropagations>
<item><transitGatewayRouteTableId>%s</transitGatewayRouteTableId><state>%s</state></item>
</transitGatewayAttachmentPropagations></GetTransitGatewayAttachmentPropagationsResponse>`, next, id, state)
			default:
				t.Errorf("unexpected call %s", action)
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		c := newClient(aws.Config{Region: "eu-west-1", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}, "cluster", 15*time.Second)
		ref := api.AttachmentStatus{ID: "owned"}
		stable, err := c.ObserveTables(t.Context(), "tgw", &ref)
		srv.Close()
		if err != nil || stable != tc.stable || ref.Association != "return" || !slices.Equal(ref.Propagation, []string{"prod", "shared"}) {
			t.Fatalf("%+v: stable=%v ref=%+v err=%v", tc, stable, ref, err)
		}
	}
}
