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
		t.Cleanup(srv.Close)
		stable, err := c.ObserveAssociation(t.Context(), "tgw", &ref)
		if err != nil || stable != (tc.association == "associated") || (ref.Association == "return") != stable {
			t.Fatalf("%+v: association stable=%v ref=%+v err=%v", tc, stable, ref, err)
		}
		if !stable {
			continue
		}
		stable, err = c.ObservePropagation(t.Context(), &ref, nil)
		if err != nil || stable != tc.stable || slices.Equal(ref.Propagation, []string{"prod", "shared"}) != stable {
			t.Fatalf("%+v: propagation stable=%v ref=%+v err=%v", tc, stable, ref, err)
		}
	}
}

func TestIncompletePropagation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("NextToken") != "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprint(w, `<GetTransitGatewayAttachmentPropagationsResponse><nextToken>second</nextToken>
<transitGatewayAttachmentPropagations><item><transitGatewayRouteTableId>shared</transitGatewayRouteTableId>
<state>enabled</state></item></transitGatewayAttachmentPropagations></GetTransitGatewayAttachmentPropagationsResponse>`)
	}))
	defer srv.Close()
	c := newClient(aws.Config{Region: "eu-west-1", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}, "cluster", time.Second)
	for _, allowed := range [][]string{{"prod"}, {"prod", "shared"}} {
		ref := api.AttachmentStatus{ID: "owned", Propagation: allowed}
		stable, err := c.ObservePropagation(t.Context(), &ref, &api.RouteTables{Propagation: allowed})
		if err == nil || stable || slices.Equal(ref.Propagation, allowed) != slices.Contains(allowed, "shared") {
			t.Fatalf("allowed %v, retained %v: %v", allowed, ref.Propagation, err)
		}
	}
}
