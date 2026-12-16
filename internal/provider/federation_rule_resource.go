package provider

import (
	"context"
	"encoding/json"

	"github.com/hashicorp/terraform-plugin-framework-jsontypes/jsontypes"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/subako-ai/terraform-provider-subako/internal/client"
)

var (
	_ resource.ResourceWithConfigure   = (*federationRuleResource)(nil)
	_ resource.ResourceWithImportState = (*federationRuleResource)(nil)
)

func newFederationRuleResource() resource.Resource {
	return &federationRuleResource{}
}

// federationRuleResource is a workspace's trust in an outside OpenID Connect
// issuer: a workload holding one of its tokens exchanges it at
// `/oauth/token` for a short-lived workload token. A rule cannot be edited,
// so every change replaces it, and destroying it disables it for good.
type federationRuleResource struct {
	client *client.Client
}

type federationRuleModel struct {
	ID              types.String         `tfsdk:"id"`
	WorkspaceID     types.String         `tfsdk:"workspace_id"`
	Label           types.String         `tfsdk:"label"`
	Issuer          types.String         `tfsdk:"issuer"`
	JwksURL         types.String         `tfsdk:"jwks_url"`
	JwksInline      jsontypes.Normalized `tfsdk:"jwks_inline"`
	Audience        types.String         `tfsdk:"audience"`
	Conditions      []conditionModel     `tfsdk:"conditions"`
	Permissions     types.Set            `tfsdk:"permissions"`
	TokenTTLSeconds types.Int64          `tfsdk:"token_ttl_seconds"`
	ReplayCheck     types.Bool           `tfsdk:"replay_check"`
}

type conditionModel struct {
	Type   types.String   `tfsdk:"type"`
	Claim  []types.String `tfsdk:"claim"`
	Value  types.String   `tfsdk:"value"`
	Values []types.String `tfsdk:"values"`
}

func (r *federationRuleResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_federation_rule"
}

func (r *federationRuleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		Description: "Trust in an outside OpenID Connect issuer, such as GitHub Actions, Google Cloud, or a " +
			"Kubernetes cluster: a workload holding one of its tokens exchanges it for a short-lived token " +
			"holding `permissions` in this workspace, with no API key. A rule cannot be edited, so any change " +
			"replaces it; destroying it disables it, and the tokens it issued stop working. Managing rules " +
			"takes a signed-in user's credential (`subako login`), not an API key.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "The id a workload names as `federation_rule_id` when it exchanges a token.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"workspace_id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"label": schema.StringAttribute{
				Required:      true,
				PlanModifiers: replace,
				Validators:    []validator.String{charsAtMost(200)},
			},
			"issuer": schema.StringAttribute{
				Required:      true,
				Description:   "The issuer's `iss`, exactly as its tokens spell it.",
				PlanModifiers: replace,
				Validators:    []validator.String{charsBetween(1, 2048)},
			},
			"jwks_url": schema.StringAttribute{
				Optional: true,
				Description: "Where the issuer's key set is, when its discovery document is not at " +
					"`{issuer}/.well-known/openid-configuration`. Leave both this and `jwks_inline` unset to " +
					"use discovery.",
				PlanModifiers: replace,
				Validators: []validator.String{
					charsBetween(1, 2048),
					stringvalidator.ConflictsWith(path.MatchRoot("jwks_inline")),
				},
			},
			"jwks_inline": schema.StringAttribute{
				Optional:   true,
				CustomType: jsontypes.NormalizedType{},
				Description: "The issuer's key set itself, as JSON, for an issuer Subako cannot reach (a " +
					"cluster on a private network). Replace the rule when the issuer rotates its keys.",
				PlanModifiers: replace,
			},
			"audience": schema.StringAttribute{
				Required:      true,
				Description:   "The `aud` a token must carry.",
				PlanModifiers: replace,
				Validators:    []validator.String{charsBetween(1, 512)},
			},
			"conditions": schema.ListNestedAttribute{
				Required: true,
				Description: "Tests a token's claims must all pass. Pin the subject, or a claim naming your " +
					"account, organization, or repository, so that only your own workloads' tokens pass.",
				PlanModifiers: []planmodifier.List{listplanmodifier.RequiresReplace()},
				Validators:    []validator.List{listvalidator.SizeBetween(1, 32)},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"type": schema.StringAttribute{
							Required: true,
							Description: "`equals` (the claim is `value`), `one_of` (it is one of `values`), or " +
								"`prefix` (it is a string starting with `value`).",
							Validators: []validator.String{stringvalidator.OneOf(
								client.ConditionEquals, client.ConditionOneOf, client.ConditionPrefix)},
						},
						"claim": schema.ListAttribute{
							Required:    true,
							ElementType: types.StringType,
							Description: "The claim's path, one object key per element: `[\"sub\"]`, or " +
								"`[\"https://sts.amazonaws.com/\", \"aws_account\"]` for a nested one.",
							Validators: []validator.List{listvalidator.SizeAtLeast(1)},
						},
						"value": schema.StringAttribute{
							Optional:    true,
							Description: "For `equals` and `prefix`.",
						},
						"values": schema.ListAttribute{
							Optional:    true,
							ElementType: types.StringType,
							Description: "For `one_of`.",
						},
					},
				},
			},
			"permissions": schema.SetAttribute{
				Required:      true,
				ElementType:   types.StringType,
				Description:   "What a token the rule issues may do, as an API key's permissions (`agent.read`, `session.create`, ...).",
				PlanModifiers: []planmodifier.Set{setplanmodifier.RequiresReplace()},
			},
			"token_ttl_seconds": schema.Int64Attribute{
				Optional:    true,
				Computed:    true,
				Description: "The longest a workload token lives, 300 to 3600 seconds. 3600 when unset.",
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.RequiresReplace(),
					int64planmodifier.UseStateForUnknown(),
				},
				Validators: []validator.Int64{int64validator.Between(300, 3600)},
			},
			"replay_check": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Description: "Whether a token is refused the second time it is exchanged. True when unset. Set it " +
					"false for a workload that reads the same token from a file for several exchanges.",
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.RequiresReplace(),
					boolplanmodifier.UseStateForUnknown(),
				},
			},
		},
	}
}

func (r *federationRuleResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = clientFrom(req.ProviderData, &resp.Diagnostics)
}

// claimValue is the JSON a condition's value is sent as. Terraform holds
// every claim value as a string.
func claimValue(v types.String) json.RawMessage {
	encoded, _ := json.Marshal(v.ValueString())
	return encoded
}

// claimText reads a value the server holds: a string as itself, and a number
// or boolean another client set as its JSON spelling.
func claimText(raw json.RawMessage) types.String {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return types.StringValue(text)
	}
	return types.StringValue(string(raw))
}

func plannedRule(ctx context.Context, plan federationRuleModel) (client.NewFederationRule, diag.Diagnostics) {
	var permissions []string
	diags := plan.Permissions.ElementsAs(ctx, &permissions, false)
	jwks := client.JwksSource{Type: client.JwksDiscovery}
	switch {
	case !plan.JwksURL.IsNull():
		jwks = client.JwksSource{Type: client.JwksURL, URL: plan.JwksURL.ValueString()}
	case !plan.JwksInline.IsNull():
		jwks = client.JwksSource{Type: client.JwksInline, Jwks: json.RawMessage(plan.JwksInline.ValueString())}
	}
	conditions := make([]client.Condition, 0, len(plan.Conditions))
	for i, c := range plan.Conditions {
		condition := client.Condition{Type: c.Type.ValueString()}
		for _, segment := range c.Claim {
			condition.Claim = append(condition.Claim, segment.ValueString())
		}
		at := path.Root("conditions").AtListIndex(i)
		switch condition.Type {
		case client.ConditionOneOf:
			if len(c.Values) == 0 || !c.Value.IsNull() {
				diags.AddAttributeError(at, "Invalid condition", "A one_of condition takes values, and no value.")
			}
			for _, v := range c.Values {
				condition.Values = append(condition.Values, claimValue(v))
			}
		default:
			if c.Value.IsNull() || c.Values != nil {
				diags.AddAttributeError(at, "Invalid condition",
					"An "+condition.Type+" condition takes a value, and no values.")
			}
			condition.Value = claimValue(c.Value)
		}
		conditions = append(conditions, condition)
	}
	rule := client.NewFederationRule{
		Label:       plan.Label.ValueString(),
		Issuer:      plan.Issuer.ValueString(),
		Jwks:        jwks,
		Audience:    plan.Audience.ValueString(),
		Conditions:  conditions,
		Permissions: permissions,
	}
	if !plan.TokenTTLSeconds.IsUnknown() && !plan.TokenTTLSeconds.IsNull() {
		ttl := plan.TokenTTLSeconds.ValueInt64()
		rule.TokenTTLSeconds = &ttl
	}
	if !plan.ReplayCheck.IsUnknown() && !plan.ReplayCheck.IsNull() {
		check := plan.ReplayCheck.ValueBool()
		rule.ReplayCheck = &check
	}
	return rule, diags
}

func setFederationRule(ctx context.Context, m *federationRuleModel, rule *client.FederationRule) diag.Diagnostics {
	m.WorkspaceID = types.StringValue(rule.WorkspaceID)
	m.Label = types.StringValue(rule.Label)
	m.Issuer = types.StringValue(rule.Issuer)
	m.Audience = types.StringValue(rule.Audience)
	m.JwksURL = types.StringNull()
	m.JwksInline = jsontypes.NewNormalizedNull()
	switch rule.Jwks.Type {
	case client.JwksURL:
		m.JwksURL = types.StringValue(rule.Jwks.URL)
	case client.JwksInline:
		m.JwksInline = jsontypes.NewNormalizedValue(string(rule.Jwks.Jwks))
	}
	m.Conditions = make([]conditionModel, 0, len(rule.Conditions))
	for _, c := range rule.Conditions {
		condition := conditionModel{Type: types.StringValue(c.Type), Value: types.StringNull()}
		for _, segment := range c.Claim {
			condition.Claim = append(condition.Claim, types.StringValue(segment))
		}
		if c.Value != nil {
			condition.Value = claimText(c.Value)
		}
		for _, v := range c.Values {
			condition.Values = append(condition.Values, claimText(v))
		}
		m.Conditions = append(m.Conditions, condition)
	}
	permissions, diags := types.SetValueFrom(ctx, types.StringType, rule.Permissions)
	m.Permissions = permissions
	m.TokenTTLSeconds = types.Int64Value(rule.TokenTTLSeconds)
	m.ReplayCheck = types.BoolValue(rule.ReplayCheck)
	return diags
}

// read refreshes m from the server. A disabled rule admits nothing and
// cannot start again, so it counts as gone.
func (r *federationRuleResource) read(ctx context.Context, m *federationRuleModel) (found bool, diags diag.Diagnostics) {
	id := m.ID.ValueString()
	rule, err := r.client.GetFederationRule(ctx, id)
	if client.IsNotFound(err) {
		return false, diags
	}
	if err != nil {
		apiError(&diags, "read federation rule "+id, err)
		return true, diags
	}
	if rule.DisabledAt != nil {
		return false, diags
	}
	diags.Append(setFederationRule(ctx, m, rule)...)
	return true, diags
}

func (r *federationRuleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan federationRuleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	rule, diags := plannedRule(ctx, plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := r.client.CreateFederationRule(ctx, rule)
	if err != nil {
		apiError(&resp.Diagnostics, "create federation rule", err)
		return
	}
	// Recorded before the read-back, so a failure there taints this rule
	// rather than orphaning it.
	created := plan
	created.ID = types.StringValue(id)
	created.WorkspaceID = types.StringNull()
	if created.TokenTTLSeconds.IsUnknown() {
		created.TokenTTLSeconds = types.Int64Null()
	}
	if created.ReplayCheck.IsUnknown() {
		created.ReplayCheck = types.BoolNull()
	}
	next := plan
	next.ID = created.ID
	finishCreate(ctx, resp, subject{"Federation rule", id}, r.read, next, created)
}

func (r *federationRuleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	refresh(ctx, req, resp, r.read)
}

// Update is never called: every attribute a configuration sets replaces the
// rule.
func (r *federationRuleResource) Update(_ context.Context, _ resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.AddError("Federation rules cannot be updated",
		"Every change to a federation rule replaces it. This is a bug in the provider.")
}

func (r *federationRuleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state federationRuleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	remove(resp, "disable federation rule "+id, func() error { return r.client.DisableFederationRule(ctx, id) })
}

func (r *federationRuleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
