package tgwconnect

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func TestAmbiguousCreateIsNeverRetriedBySDK(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := newClient(aws.Config{Region: "eu-west-1", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}, RetryMaxAttempts: 3}, "cluster", 15*time.Second)
	g := &api.NektarGateway{}
	if _, err := c.CreateAttachment(t.Context(), g, "one"); err == nil || Rejected(err) {
		t.Fatalf("expected unknown outcome: %v", err)
	}
	if _, err := c.CreatePeer(t.Context(), g, &api.NektarAddressLease{}); err == nil || Rejected(err) {
		t.Fatalf("expected unknown outcome: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected one request per operation, got %d", attempts.Load())
	}
}

func TestStalledCreate(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	c := newClient(aws.Config{Region: "eu-west-1", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}, "cluster", 250*time.Millisecond)
	ctx := t.Context()
	g := &api.NektarGateway{}
	if _, err := c.CreateAttachment(ctx, g, "one"); !errors.Is(err, context.DeadlineExceeded) || Rejected(err) || attempts.Load() != 1 {
		t.Fatalf("expected one ambiguous timeout: %v", err)
	}
	if _, err := c.Inspect(ctx, g); err == nil || ctx.Err() != nil || attempts.Load() != 2 {
		t.Fatalf("next request did not reach server: %v", err)
	}
}

func checkTags(t *testing.T, tags []types.Tag, gateway, key, value string) {
	t.Helper()
	got := map[string]string{}
	for _, tag := range tags {
		got[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	for k, want := range map[string]string{"managed": "true", "cluster-uid": "cluster", "gateway-uid": gateway, key: value} {
		if got["nektar.dvzr.io/"+k] != want {
			t.Errorf("missing ownership tag %s=%s", k, want)
		}
	}
	if got["nektar.dvzr.io/spec-hash"] == "" {
		t.Error("missing spec hash")
	}
}

func TestAttachmentRecoveryRequiresFullIdentity(t *testing.T) {
	c := Client{cluster: "cluster"}
	g := &api.NektarGateway{}
	g.UID = "gateway"
	g.Spec.AWS.TransitGatewayConnect = api.TransitGatewayConnect{TransitGatewayID: "tgw", TransportAttachmentID: "vpc"}
	g.Status.Attachments = []api.AttachmentStatus{{Token: "one"}, {Token: "two"}}
	a := types.TransitGatewayConnect{
		TransitGatewayAttachmentId: aws.String("attachment"), TransitGatewayId: aws.String("tgw"),
		TransportTransitGatewayAttachmentId: aws.String("vpc"), Tags: c.tags(g, nil, "one"),
		Options: &types.TransitGatewayConnectOptions{Protocol: "gre"},
	}
	checkTags(t, a.Tags, "gateway", "attachment", "one")
	b := a
	b.Tags = c.tags(g, nil, "two")
	b.TransitGatewayAttachmentId = aws.String("second")
	i := Inventory{attachments: []types.TransitGatewayConnect{b, a}}
	if match, err := c.Attachments(&i, g); err != nil || match["one"] == nil || match["two"] == nil || match["one"].ID != "attachment" || match["two"].ID != "second" {
		t.Fatalf("could not recover attachments: %v", err)
	}
	i.attachments[0].Tags = a.Tags
	if _, err := c.Attachments(&i, g); !errors.Is(err, ErrConflict) {
		t.Fatal("duplicate ownership token")
	}
	i.attachments = []types.TransitGatewayConnect{a, b}
	g.Status.Attachments[0].ID = "attachment"
	for _, change := range []func(*types.TransitGatewayConnect){
		func(a *types.TransitGatewayConnect) { a.Tags = nil },
		func(a *types.TransitGatewayConnect) { a.TransitGatewayAttachmentId = aws.String("other") },
		func(a *types.TransitGatewayConnect) { a.TransportTransitGatewayAttachmentId = aws.String("other") },
		func(a *types.TransitGatewayConnect) { a.TransitGatewayId = aws.String("other") },
	} {
		i.attachments[0] = a
		change(&i.attachments[0])
		if _, err := c.Attachments(&i, g); !errors.Is(err, ErrConflict) {
			t.Fatalf("accepted conflicting attachment: %v", err)
		}
	}
}

func TestPeerRecoveryRequiresFullIdentity(t *testing.T) {
	c := Client{cluster: "cluster"}
	g := &api.NektarGateway{}
	g.Name, g.UID = "gateway", "uid"
	l := &api.NektarAddressLease{Spec: api.AddressLeaseSpec{
		ConnectAttachmentID: "attachment", InsideCIDR: "169.254.100.0/29", LocalASN: 65010,
		ApplianceOuterAddress: "10.0.0.1", NodeRef: api.NodeReference{UID: "node"}, AssignmentGeneration: 2,
	}}
	l.UID = "lease"
	p := types.TransitGatewayConnectPeer{
		TransitGatewayAttachmentId: aws.String("attachment"), TransitGatewayConnectPeerId: aws.String("peer"),
		Tags: c.tags(g, l, ""), ConnectPeerConfiguration: &types.TransitGatewayConnectPeerConfiguration{
			PeerAddress: aws.String("10.0.0.1"), TransitGatewayAddress: aws.String("10.1.0.1"),
			Protocol: "gre", InsideCidrBlocks: []string{"169.254.100.0/29"},
			BgpConfigurations: []types.TransitGatewayAttachmentBgpConfiguration{{PeerAsn: aws.Int64(65010), TransitGatewayAsn: aws.Int64(64512)}},
		},
	}
	checkTags(t, p.Tags, "uid", "assignment", "lease")
	i := Inventory{Scope: "tgw", ASN: 64512, Underlays: map[string][]netip.Prefix{"tgw": {netip.MustParsePrefix("10.1.0.0/24")}}, peers: []types.TransitGatewayConnectPeer{p}}
	match, err := c.Peer(&i, g, l)
	if err != nil || match == nil || !i.ApplianceInUse("10.0.0.1", nil) || i.ApplianceInUse("10.0.0.1", match) {
		t.Fatalf("could not recover peer: %v", err)
	}
	foreign := types.TransitGatewayConnectPeer{TransitGatewayAttachmentId: aws.String("other"), State: "available", ConnectPeerConfiguration: &types.TransitGatewayConnectPeerConfiguration{PeerAddress: aws.String("10.0.0.1"), InsideCidrBlocks: []string{"169.254.100.8/29"}}}
	i.peers = append(i.peers, foreign)
	match, err = c.Peer(&i, g, l)
	if err != nil || !i.ApplianceInUse("10.0.0.1", match) {
		t.Fatal("missed foreign appliance", err)
	}
	i.peers[1].State = "deleted"
	if i.ApplianceInUse("10.0.0.1", match) {
		t.Fatal("held deleted appliance")
	}
	i.peers = i.peers[:1]
	conflict := func() {
		t.Helper()
		if _, err := c.Peer(&i, g, l); !errors.Is(err, ErrConflict) {
			t.Fatalf("expected conflict: %v", err)
		}
	}
	i.peers = append(i.peers, p)
	conflict()
	i.peers = i.peers[:1]
	l.Status.ConnectPeerID = "other"
	conflict()
	l.Status.ConnectPeerID = "peer"
	i.Underlays[i.Scope] = []netip.Prefix{netip.MustParsePrefix("10.2.0.0/24")}
	conflict() // Never adopt an endpoint outside the current blocks.
	l.Status.TransitGatewayOuterAddress = "10.1.0.2"
	conflict()
	l.Status.TransitGatewayOuterAddress = "10.1.0.1"
	if match, err := c.Peer(&i, g, l); err != nil || match == nil {
		t.Fatalf("cannot retire the recorded peer after a block change: %v", err)
	}
	i.peers[0].ConnectPeerConfiguration.InsideCidrBlocks[0] = "169.254.100.8/29"
	conflict()
	i.peers[0].ConnectPeerConfiguration.InsideCidrBlocks[0] = l.Spec.InsideCIDR
	l.UID = "recreated"
	conflict()
	l.UID = "lease"
	c.cluster = "foreign"
	conflict()
}

func TestRejection(t *testing.T) {
	for code, reason := range map[string]string{
		"UnauthorizedOperation":                  "AWSAccessDenied",
		"RequestLimitExceeded":                   "AWSRateLimited",
		"TransitGatewayConnectPeerLimitExceeded": "CapacityBlocked",
		"TransitGatewayAttachmentLimitExceeded":  "CapacityBlocked",
		"InternalError":                          "",
	} {
		err := &smithy.GenericAPIError{Code: code}
		if Rejection(err) != reason || Rejected(err) != (reason != "") {
			t.Fatal(code)
		}
	}
}
