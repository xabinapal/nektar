package tgwconnect

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

type Client struct {
	ec2             *ec2.Client
	region, cluster string
}

func New(ctx context.Context, cluster string, record func(string)) (*Client, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, err
	}
	cfg.APIOptions = append(cfg.APIOptions, func(stack *middleware.Stack) error {
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("NektarRequests", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			record(stack.ID())
			return next.HandleInitialize(ctx, in)
		}), middleware.Before)
	})
	return newClient(cfg, cluster, 15*time.Second), nil
}

// Bound the entire call, including retries, without canceling the parent
// reconciliation context needed to record an ambiguous result.
func newClient(cfg aws.Config, cluster string, limit time.Duration) *Client {
	cfg.APIOptions = append(cfg.APIOptions, func(stack *middleware.Stack) error {
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("NektarTimeout", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			ctx, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			return next.HandleInitialize(ctx, in)
		}), middleware.Before)
	})
	return &Client{ec2.NewFromConfig(cfg), cfg.Region, cluster}
}

var ErrConflict = errors.New("conflicting Connect identity or ownership")

func (c *Client) tags(g *api.NektarGateway, l *api.NektarAddressLease, token string) []types.Tag {
	values := map[string]string{"managed": "true", "cluster-uid": c.cluster, "gateway-uid": string(g.UID)}
	identity := g.Spec.AWS.TransitGatewayID + "/" + g.Spec.AWS.TransportAttachmentID + "/gre"
	if l == nil {
		values["attachment"] = token
		identity += "/" + token
	} else {
		s := l.Spec
		values["assignment"] = fmt.Sprintf("%s/%s/%s/%d", g.Namespace, g.Name, s.NodeRef.UID, s.AssignmentGeneration)
		// Preserve existing identities that already fit an EC2 tag.
		if assignment := values["assignment"]; len(assignment) > 256 {
			values["assignment"] = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(assignment)))
		}
		identity += fmt.Sprintf("/%s/%s/%s/%s/%s/%d", l.UID, s.Scope, s.ConnectAttachmentID, s.ApplianceOuterAddress, s.InsideCIDR, s.LocalASN)
	}
	values["spec-hash"] = fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
	tags := make([]types.Tag, 0, len(values))
	for k, v := range values {
		tags = append(tags, types.Tag{Key: aws.String(api.GroupVersion.Group + "/" + k), Value: aws.String(v)})
	}
	return tags
}

func matches(actual, expected []types.Tag) bool {
	for _, e := range expected {
		if !slices.ContainsFunc(actual, func(a types.Tag) bool { return aws.ToString(a.Key) == *e.Key && aws.ToString(a.Value) == *e.Value }) {
			return false
		}
	}
	return true
}

type Attachment struct {
	ID, State string
}

type Peer struct {
	ID, State, OuterAddress string
	raw                     *types.TransitGatewayConnectPeer
}

// Attachments verifies the whole set before any mutation. A response lost
// during creation can only be recovered under its own checkpointed token.
func (c *Client) Attachments(i *Inventory, g *api.NektarGateway) (map[string]*Attachment, error) {
	want := make(map[string]string)
	ids := make(map[string]bool)
	for _, ref := range g.Status.Attachments {
		if _, ok := want[ref.Token]; ok || ref.Token == "" || ids[ref.ID] {
			return nil, ErrConflict
		}
		want[ref.Token] = ref.ID
		if ref.ID != "" {
			ids[ref.ID] = true
		}
	}
	found := make(map[string]*Attachment)
	for n := range i.attachments {
		a := &i.attachments[n]
		id := aws.ToString(a.TransitGatewayAttachmentId)
		if !ids[id] && (a.State == "deleted" || tag(a.Tags, "gateway-uid") != string(g.UID)) {
			continue
		}
		token := tag(a.Tags, "attachment")
		recorded, ok := want[token]
		if !ok || found[token] != nil || id == "" || (recorded != "" && recorded != id) ||
			!matches(a.Tags, c.tags(g, nil, token)) || a.Options == nil || a.Options.Protocol != "gre" ||
			aws.ToString(a.TransitGatewayId) != g.Spec.AWS.TransitGatewayID ||
			aws.ToString(a.TransportTransitGatewayAttachmentId) != g.Spec.AWS.TransportAttachmentID {
			return nil, ErrConflict
		}
		found[token] = &Attachment{ID: id, State: string(a.State)}
	}
	return found, nil
}

func (c *Client) Peer(i *Inventory, g *api.NektarGateway, l *api.NektarAddressLease) (*Peer, error) {
	var found *Peer
	want := c.tags(g, l, "")
	recorded := l.Status.ConnectPeerID
	for n := range i.peers {
		p := &i.peers[n]
		id := aws.ToString(p.TransitGatewayConnectPeerId)
		if (recorded == "" || id != recorded) && (tag(p.Tags, "assignment") != tag(want, "assignment") || tag(p.Tags, "gateway-uid") != string(g.UID)) {
			continue
		}
		cfg := p.ConnectPeerConfiguration
		if found != nil || id == "" || (recorded != "" && id != recorded) || !matches(p.Tags, want) ||
			aws.ToString(p.TransitGatewayAttachmentId) != l.Spec.ConnectAttachmentID || cfg == nil || cfg.Protocol != "gre" ||
			aws.ToString(cfg.PeerAddress) != l.Spec.ApplianceOuterAddress || len(cfg.InsideCidrBlocks) != 1 || cfg.InsideCidrBlocks[0] != l.Spec.InsideCIDR ||
			!i.gatewayAddress(aws.ToString(cfg.TransitGatewayAddress)) ||
			(l.Status.TransitGatewayOuterAddress != "" && l.Status.TransitGatewayOuterAddress != aws.ToString(cfg.TransitGatewayAddress)) {
			return nil, ErrConflict
		}
		if len(cfg.BgpConfigurations) == 0 {
			return nil, fmt.Errorf("peer ASN unavailable")
		}
		for _, b := range cfg.BgpConfigurations {
			if aws.ToInt64(b.PeerAsn) != int64(l.Spec.LocalASN) || aws.ToInt64(b.TransitGatewayAsn) != i.ASN {
				return nil, ErrConflict
			}
		}
		found = &Peer{ID: id, State: string(p.State), OuterAddress: aws.ToString(cfg.TransitGatewayAddress), raw: p}
	}
	return found, nil
}

// Neither create request has a client token. Let reconciliation resolve
// ambiguous results against tags and identity before any further mutation.
func once(o *ec2.Options) { o.Retryer = aws.NopRetryer{}; o.RetryMaxAttempts = 1 }

func (c *Client) CreateAttachment(ctx context.Context, g *api.NektarGateway, token string) (string, error) {
	out, err := c.ec2.CreateTransitGatewayConnect(ctx, &ec2.CreateTransitGatewayConnectInput{
		Options:                             &types.CreateTransitGatewayConnectRequestOptions{Protocol: "gre"},
		TransportTransitGatewayAttachmentId: &g.Spec.AWS.TransportAttachmentID,
		TagSpecifications:                   []types.TagSpecification{{ResourceType: types.ResourceTypeTransitGatewayAttachment, Tags: c.tags(g, nil, token)}},
	}, once)
	if err != nil {
		return "", err
	}
	if out.TransitGatewayConnect == nil || aws.ToString(out.TransitGatewayConnect.TransitGatewayAttachmentId) == "" {
		return "", fmt.Errorf("missing attachment ID")
	}
	return *out.TransitGatewayConnect.TransitGatewayAttachmentId, nil
}

func (c *Client) CreatePeer(ctx context.Context, g *api.NektarGateway, l *api.NektarAddressLease) (string, error) {
	out, err := c.ec2.CreateTransitGatewayConnectPeer(ctx, &ec2.CreateTransitGatewayConnectPeerInput{
		TransitGatewayAttachmentId: &l.Spec.ConnectAttachmentID,
		PeerAddress:                &l.Spec.ApplianceOuterAddress, InsideCidrBlocks: []string{l.Spec.InsideCIDR},
		BgpOptions:        &types.TransitGatewayConnectRequestBgpOptions{PeerAsn: aws.Int64(int64(l.Spec.LocalASN))},
		TagSpecifications: []types.TagSpecification{{ResourceType: types.ResourceTypeTransitGatewayConnectPeer, Tags: c.tags(g, l, "")}},
	}, once)
	if err != nil {
		return "", err
	}
	if out.TransitGatewayConnectPeer == nil || aws.ToString(out.TransitGatewayConnectPeer.TransitGatewayConnectPeerId) == "" {
		return "", fmt.Errorf("missing peer ID")
	}
	return *out.TransitGatewayConnectPeer.TransitGatewayConnectPeerId, nil
}

// Only an explicit rejection permits retrying a create without first
// recovering a resource. Timeouts and server errors are indeterminate.
func Rejected(err error) bool {
	return Rejection(err) != ""
}

func Rejection(err error) string {
	var e smithy.APIError
	if errors.As(err, &e) {
		switch e.ErrorCode() {
		case "UnauthorizedOperation", "AuthFailure", "AccessDenied", "AccessDeniedException":
			return "AWSAccessDenied"
		case "RequestLimitExceeded", "Throttling", "ThrottlingException":
			return "AWSRateLimited"
		case "TransitGatewayConnectPeerLimitExceeded", "TransitGatewayAttachmentLimitExceeded", "TransitGatewayConnectLimitExceeded":
			return "CapacityBlocked"
		case "InvalidParameterValue":
			return "AWSInvalidParameter"
		}
	}
	return ""
}

func (c *Client) DeletePeer(ctx context.Context, id string) error {
	_, err := c.ec2.DeleteTransitGatewayConnectPeer(ctx, &ec2.DeleteTransitGatewayConnectPeerInput{TransitGatewayConnectPeerId: &id}, once)
	return err
}

func (c *Client) DeleteAttachment(ctx context.Context, id string) error {
	_, err := c.ec2.DeleteTransitGatewayConnect(ctx, &ec2.DeleteTransitGatewayConnectInput{TransitGatewayAttachmentId: &id}, once)
	return err
}

// Confirm absence by ID. An empty list, a failed request, or an incomplete
// filtered inventory is insufficient evidence to release a reservation.
func (c *Client) PeerGone(ctx context.Context, id string) (bool, error) {
	out, err := c.ec2.DescribeTransitGatewayConnectPeers(ctx, &ec2.DescribeTransitGatewayConnectPeersInput{TransitGatewayConnectPeerIds: []string{id}})
	if err != nil {
		return notFound(err, "InvalidTransitGatewayConnectPeerID.NotFound")
	}
	return len(out.TransitGatewayConnectPeers) == 1 && aws.ToString(out.TransitGatewayConnectPeers[0].TransitGatewayConnectPeerId) == id && out.TransitGatewayConnectPeers[0].State == "deleted", nil
}

func (c *Client) AttachmentGone(ctx context.Context, id string) (bool, error) {
	out, err := c.ec2.DescribeTransitGatewayConnects(ctx, &ec2.DescribeTransitGatewayConnectsInput{TransitGatewayAttachmentIds: []string{id}})
	if err != nil {
		return notFound(err, "InvalidTransitGatewayAttachmentID.NotFound")
	}
	return len(out.TransitGatewayConnects) == 1 && aws.ToString(out.TransitGatewayConnects[0].TransitGatewayAttachmentId) == id && out.TransitGatewayConnects[0].State == "deleted", nil
}

func notFound(err error, code string) (bool, error) {
	var e smithy.APIError
	if errors.As(err, &e) && strings.EqualFold(e.ErrorCode(), code) {
		return true, nil
	}
	return false, err
}
