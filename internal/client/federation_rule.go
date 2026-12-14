package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

// Where a federation rule finds its issuer's signing keys, as
// `JwksSourceBody` tags it.
const (
	JwksDiscovery = "discovery"
	JwksURL       = "url"
	JwksInline    = "inline"
)

// Condition kinds, as `ConditionBody` tags them.
const (
	ConditionEquals = "equals"
	ConditionOneOf  = "one_of"
	ConditionPrefix = "prefix"
)

// JwksSource is `JwksSourceBody`.
type JwksSource struct {
	Type string          `json:"type"`
	URL  string          `json:"url,omitempty"`
	Jwks json.RawMessage `json:"jwks,omitempty"`
}

// Condition is `ConditionBody`: one test a token's claims must pass. Value
// and Values hold JSON, since a claim may be a string, a number, or a
// boolean.
type Condition struct {
	Type   string            `json:"type"`
	Claim  []string          `json:"claim"`
	Value  json.RawMessage   `json:"value,omitempty"`
	Values []json.RawMessage `json:"values,omitempty"`
}

// FederationRule is `FederationRuleBody`: a workspace's trust in an outside
// OpenID Connect issuer, whose tokens exchange for workload tokens.
type FederationRule struct {
	ID              string      `json:"id"`
	WorkspaceID     string      `json:"workspace_id"`
	Label           string      `json:"label"`
	Issuer          string      `json:"issuer"`
	Jwks            JwksSource  `json:"jwks"`
	Audience        string      `json:"audience"`
	Conditions      []Condition `json:"conditions"`
	Permissions     []string    `json:"permissions"`
	TokenTTLSeconds int64       `json:"token_ttl_seconds"`
	ReplayCheck     bool        `json:"replay_check"`
	DisabledAt      *time.Time  `json:"disabled_at"`
}

// NewFederationRule is `CreateFederationRuleBody`. A nil TokenTTLSeconds or
// ReplayCheck leaves the server's default.
type NewFederationRule struct {
	Label           string      `json:"label"`
	Issuer          string      `json:"issuer"`
	Jwks            JwksSource  `json:"jwks"`
	Audience        string      `json:"audience"`
	Conditions      []Condition `json:"conditions"`
	Permissions     []string    `json:"permissions"`
	TokenTTLSeconds *int64      `json:"token_ttl_seconds,omitempty"`
	ReplayCheck     *bool       `json:"replay_check,omitempty"`
}

func federationRulePath(id string) string {
	return "/v1/federation-rules/" + url.PathEscape(id)
}

// CreateFederationRule answers the new rule's id.
func (c *Client) CreateFederationRule(ctx context.Context, rule NewFederationRule) (string, error) {
	rule.Permissions = orEmpty(rule.Permissions)
	req, err := jsonRequest(http.MethodPost, "/v1/federation-rules", rule)
	if err != nil {
		return "", err
	}
	var out createdID
	if err := c.do(ctx, req, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

func (c *Client) GetFederationRule(ctx context.Context, id string) (*FederationRule, error) {
	var out FederationRule
	err := c.do(ctx, request{method: http.MethodGet, path: federationRulePath(id)}, &out)
	return &out, err
}

// DisableFederationRule stops the rule for good: it admits no more tokens,
// and the workload tokens it issued stop working. A rule has no other way
// to end, and none to start again.
func (c *Client) DisableFederationRule(ctx context.Context, id string) error {
	return c.do(ctx, request{method: http.MethodDelete, path: federationRulePath(id)}, nil)
}
