package provider

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/subako-ai/terraform-provider-subako/internal/client"
)

// anAgent is an agent holding one version's config, granting nothing.
func anAgent(ctx context.Context, t *testing.T) agentModel {
	t.Helper()
	return anAgentGranting(ctx, t, nil, client.BuiltinGrants{})
}

// anAgentGranting is anAgent reaching the MCP servers and holding the
// built-in grants given.
func anAgentGranting(ctx context.Context, t *testing.T, mcp []client.MCPGrant, builtin client.BuiltinGrants) agentModel {
	t.Helper()
	var m agentModel
	prompt := "be brief"
	diags := setAgentConfig(ctx, &m, client.AgentConfig{
		ModelProviderID: platformProviderID,
		SystemPrompt:    &prompt,
		Model:           client.AnthropicModel{Model: "claude-sonnet-5", MaxTokens: 8192, ContextWindow: 1000000},
		MCP:             mcp,
		Builtin:         builtin,
	}.Canonical())
	if diags.HasError() {
		t.Fatalf("building the agent: %v", diags)
	}
	return m
}

func TestWhatCountsAsAConfigChange(t *testing.T) {
	ctx := context.Background()
	state := anAgent(ctx, t)

	same := anAgent(ctx, t)

	unknown := anAgent(ctx, t)
	unknown.ModelProviderID = types.StringUnknown()

	another := anAgent(ctx, t)
	another.SystemPrompt = types.StringValue("be thorough")

	sandboxed := anAgent(ctx, t)
	sandboxed.Sandboxes = types.ListValueMust(sandboxGrantType, []attr.Value{
		types.ObjectValueMust(sandboxGrantType.AttrTypes, map[string]attr.Value{
			"name": types.StringValue("build"),
			"environment": types.ObjectValueMust(sandboxGrantType.AttrTypes["environment"].(types.ObjectType).AttrTypes,
				map[string]attr.Value{"platform": types.ObjectValueMust(
					map[string]attr.Type{"release": types.StringType},
					map[string]attr.Value{"release": types.StringValue("2026")})}),
			"network":        types.StringValue(client.SandboxNetworkNone),
			"default_policy": types.StringValue("allow"),
			"tools":          types.ListValueMust(toolRuleType, []attr.Value{}),
		}),
	})

	server := client.MCPGrant{Name: "gh", URL: "https://mcp", DefaultPolicy: "allow"}
	reaching := anAgentGranting(ctx, t, []client.MCPGrant{server}, client.BuiltinGrants{})
	subscribing := anAgentGranting(ctx, t, []client.MCPGrant{server}, client.BuiltinGrants{Events: &client.EventsGrant{}})
	deferred := server
	deferred.ToolLoading = client.ToolLoadingDeferred
	deferring := anAgentGranting(ctx, t, []client.MCPGrant{deferred}, client.BuiltinGrants{})
	server.DefaultEventPolicy, server.DefaultMaxEvents = "allow", client.AtMostEvents{Count: 50}
	server.Events = []client.EventRule{{Name: "push", Policy: "deny"}}
	allowing := anAgentGranting(ctx, t, []client.MCPGrant{server}, client.BuiltinGrants{})
	server.DefaultMaxEvents = client.UnlimitedEvents{}
	unlimiting := anAgentGranting(ctx, t, []client.MCPGrant{server}, client.BuiltinGrants{})

	clocked := anAgentGranting(ctx, t, nil, client.BuiltinGrants{Time: &client.TimeGrant{}})
	timing := anAgentGranting(ctx, t, nil, client.BuiltinGrants{Time: &client.TimeGrant{
		DefaultEventPolicy: "allow", DefaultMaxEvents: client.AtMostEvents{Count: 1},
	}})

	stashing := anAgent(ctx, t)
	stashing.Stash = enabledStash(49152)
	stashingMore := anAgent(ctx, t)
	stashingMore.Stash = enabledStash(1024)
	stashless := anAgent(ctx, t)
	stashless.Stash = types.ObjectNull(stashType.AttrTypes)

	// A state that holds no event setting for the server, each attribute null.
	policyless := anAgent(ctx, t)
	policyless.MCPServers = types.ListValueMust(mcpServerType, []attr.Value{
		types.ObjectValueMust(mcpServerType.AttrTypes, map[string]attr.Value{
			"name":                 types.StringValue("gh"),
			"url":                  types.StringValue("https://mcp"),
			"default_policy":       types.StringValue("allow"),
			"tools":                types.ListValueMust(toolRuleType, []attr.Value{}),
			"default_event_policy": types.StringNull(),
			"default_max_events":   types.ObjectNull(eventLimitType.AttrTypes),
			"events":               types.ListNull(eventRuleType),
			"tool_loading":         types.StringNull(),
		}),
	})

	filing := func(loading string) agentModel {
		var m agentModel
		if diags := setAgentConfig(ctx, &m, client.AgentConfig{
			ModelProviderID: platformProviderID,
			Model:           client.AnthropicModel{Model: "claude"},
			Functions: []client.FunctionGrant{{Name: "files", Source: client.PlatformFunction{Package: "files"},
				DefaultPolicy: "allow", ToolLoading: loading}},
		}.Canonical()); diags.HasError() {
			t.Fatalf("building the agent: %v", diags)
		}
		return m
	}
	filed, filedLater := filing(client.ToolLoadingEager), filing(client.ToolLoadingDeferred)

	modelled := func(model client.ModelConfig) agentModel {
		var m agentModel
		if diags := setAgentConfig(ctx, &m, client.AgentConfig{ModelProviderID: platformProviderID, Model: model}.Canonical()); diags.HasError() {
			t.Fatalf("building the agent: %v", diags)
		}
		return m
	}
	claude, gpt := modelled(client.AnthropicModel{Model: "claude"}), modelled(client.OpenAIResponsesModel{Model: "gpt"})
	claudeTaking := modelled(client.AnthropicModel{Model: "claude", MidConversationTools: client.MidConversationToolsSupported})
	gptTaking := modelled(client.OpenAIResponsesModel{Model: "gpt", MidConversationTools: client.MidConversationToolsSupported})

	// An agent whose versions were all published elsewhere, or none at all.
	var versionless agentModel
	clearAgentConfig(&versionless)

	for name, tc := range map[string]struct {
		plan, state agentModel
		changed     bool
	}{
		"the same config":                {same, state, false},
		"another system prompt":          {another, state, true},
		"a sandbox granted":              {sandboxed, state, true},
		"a value known only after apply": {unknown, state, true},
		"event subscriptions granted":    {subscribing, reaching, true},
		"a server's events allowed":      {allowing, reaching, true},
		"another default limit":          {unlimiting, allowing, true},
		"a server's tools deferred":      {deferring, reaching, true},
		"a function's tools deferred":    {filedLater, filed, true},
		"anthropic taking tools later":   {claudeTaking, claude, true},
		"openai taking tools later":      {gptTaking, gpt, true},
		"the clock granted":              {clocked, state, true},
		"timers allowed on the clock":    {timing, clocked, true},
		"results stashed":                {stashing, state, true},
		"another stash threshold":        {stashingMore, stashing, true},
		"results no longer stashed":      {state, stashing, true},
		"no stash setting, or disabled":  {state, stashless, false},
		"no event policy, or deny":       {reaching, policyless, false},
		"an agent holding no version":    {state, versionless, true},
	} {
		t.Run(name, func(t *testing.T) {
			changed, diags := configChanged(ctx, tc.plan, tc.state)
			if diags.HasError() {
				t.Fatalf("comparing: %v", diags)
			}
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v", changed, tc.changed)
			}
		})
	}
}

func enabledStash(thresholdBytes int64) types.Object {
	enabled := stashType.AttrTypes[client.StashEnabled].(types.ObjectType)
	return types.ObjectValueMust(stashType.AttrTypes, map[string]attr.Value{
		client.StashDisabled: types.ObjectNull(emptyObjectType.AttrTypes),
		client.StashEnabled: types.ObjectValueMust(enabled.AttrTypes,
			map[string]attr.Value{"threshold_bytes": types.Int64Value(thresholdBytes)}),
	})
}

// The defaults and the read-back build values of the types written out in
// agent_schema.go, so those must be the types the schema gives.
func TestTheWrittenOutTypesAreTheSchemas(t *testing.T) {
	schema := agentSchema()
	for name, want := range map[string]attr.Type{
		"mcp_servers": types.ListType{ElemType: mcpServerType},
		"skills":      types.ListType{ElemType: skillGrantType},
		"sandboxes":   types.ListType{ElemType: sandboxGrantType},
		"functions":   types.ListType{ElemType: functionGrantType},
		"volume":      volumeType,
		"stash":       stashType,
		"builtin":     builtinType,
	} {
		if got := schema.Attributes[name].GetType(); !got.Equal(want) {
			t.Errorf("%s: the schema gives %s, the code writes %s", name, got, want)
		}
	}
}

// A version 0 state upgrades to one the current schema decodes, its thinking
// budget carried over as enabled thinking.
func TestAVersion0StateUpgrades(t *testing.T) {
	v0 := `{
		"id": "a", "workspace_id": "w", "name": "support", "model_provider_id": "mp", "system_prompt": null,
		"model": {
			"anthropic": {"name": "claude", "max_tokens": 8, "context_window": 16, "thinking_budget_tokens": 4},
			"openai_responses": null
		},
		"mcp_servers": [{"name": "gh", "url": "https://mcp", "default_policy": "allow", "tools": null}],
		"skills": null, "allowed_origins": ["*"], "version": 1, "version_id": "v"
	}`
	upgraded, err := upgradeAgentJSONV0([]byte(v0))
	if err != nil {
		t.Fatal(err)
	}
	stateType := agentSchema().Type().TerraformType(context.Background())
	if _, err := tftypes.ValueFromJSONWithOpts(upgraded, stateType, tftypes.ValueFromJSONOpts{}); err != nil {
		t.Fatalf("the upgraded state does not decode: %v\n%s", err, upgraded)
	}
	var state map[string]any
	_ = json.Unmarshal(upgraded, &state)
	thinking := state["model"].(map[string]any)["anthropic"].(map[string]any)["thinking"].(map[string]any)
	if budget := thinking["enabled"].(map[string]any)["budget_tokens"]; budget != 4.0 {
		t.Fatalf("thinking = %v", thinking)
	}
	if loading := state["mcp_servers"].([]any)[0].(map[string]any)["tool_loading"]; loading != "eager" {
		t.Fatalf("mcp_servers[0].tool_loading = %v", loading)
	}

	if tools := state["model"].(map[string]any)["anthropic"].(map[string]any)["mid_conversation_tools"]; tools != "unsupported" {
		t.Fatalf("anthropic mid_conversation_tools = %v", tools)
	}

	openai := `{
		"id": "a", "workspace_id": "w", "name": "support", "model_provider_id": "mp", "system_prompt": null,
		"model": {"anthropic": null, "openai_responses": {"name": "gpt", "max_tokens": 8, "context_window": 16, "reasoning_effort": null}},
		"mcp_servers": null, "skills": null, "allowed_origins": ["*"], "version": 1, "version_id": "v"
	}`
	upgraded, err = upgradeAgentJSONV0([]byte(openai))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tftypes.ValueFromJSONWithOpts(upgraded, stateType, tftypes.ValueFromJSONOpts{}); err != nil {
		t.Fatalf("the upgraded openai state does not decode: %v\n%s", err, upgraded)
	}
	_ = json.Unmarshal(upgraded, &state)
	if tools := state["model"].(map[string]any)["openai_responses"].(map[string]any)["mid_conversation_tools"]; tools != "unsupported" {
		t.Fatalf("openai_responses mid_conversation_tools = %v", tools)
	}

	versionless := `{
		"id": "a", "workspace_id": "w", "name": "support", "model_provider_id": null, "system_prompt": null,
		"model": null, "mcp_servers": null, "skills": null, "allowed_origins": [], "version": null, "version_id": null
	}`
	upgraded, err = upgradeAgentJSONV0([]byte(versionless))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tftypes.ValueFromJSONWithOpts(upgraded, stateType, tftypes.ValueFromJSONOpts{}); err != nil {
		t.Fatalf("the upgraded versionless state does not decode: %v\n%s", err, upgraded)
	}
}

// A state from before mid_conversation_tools decodes, and the config a plan
// fills in at the default is no change against it.
func TestAStateHoldingNoMidConversationToolsDecodesAsUnsupported(t *testing.T) {
	ctx := context.Background()
	schema := agentSchema()
	for format, settings := range map[string]string{
		"anthropic":        `"thinking": null, "effort": null`,
		"openai_responses": `"reasoning_effort": null`,
	} {
		t.Run(format, func(t *testing.T) {
			read := func(more string) agentModel {
				t.Helper()
				state := `{
					"id": "a", "workspace_id": "w", "name": "support", "model_provider_id": "mp", "system_prompt": null,
					"model": {"` + format + `": {"name": "m", "max_tokens": 8, "context_window": 16, "image_input": "supported", ` + settings + more + `}},
					"mcp_servers": [], "skills": [], "sandboxes": [], "functions": [],
					"volume": {"data": "disabled"}, "attachments": "disabled",
					"builtin": {"session_display_name": "never", "ask_user": null},
					"allowed_origins": ["*"], "version": 1, "version_id": "v"
				}`
				raw, err := tftypes.ValueFromJSONWithOpts([]byte(state), schema.Type().TerraformType(ctx), tftypes.ValueFromJSONOpts{})
				if err != nil {
					t.Fatalf("the state does not decode: %v", err)
				}
				var m agentModel
				if diags := (tfsdk.State{Raw: raw, Schema: schema}).Get(ctx, &m); diags.HasError() {
					t.Fatalf("reading the state: %v", diags)
				}
				return m
			}
			held := read("")
			for tools, want := range map[string]bool{"unsupported": false, "supported": true} {
				changed, diags := configChanged(ctx, read(`, "mid_conversation_tools": "`+tools+`"`), held)
				if diags.HasError() {
					t.Fatalf("comparing: %v", diags)
				}
				if changed != want {
					t.Errorf("a plan of %s against it: changed = %v, want %v", tools, changed, want)
				}
			}
		})
	}
}

// A state holding no event attribute and no tool loading decodes under the
// schema, each one read as null, so it needs no upgrade: the read that follows
// fills them in.
func TestAStateHoldingNoEventAttributeOrToolLoadingDecodes(t *testing.T) {
	state := `{
		"id": "a", "workspace_id": "w", "name": "support", "model_provider_id": "mp", "system_prompt": null,
		"model": {
			"anthropic": {"name": "claude", "max_tokens": 8, "context_window": 16, "image_input": "supported",
				"thinking": null, "effort": null},
			"openai_responses": null
		},
		"mcp_servers": [{"name": "gh", "url": "https://mcp", "default_policy": "allow", "tools": []}],
		"skills": [], "sandboxes": [],
		"functions": [{"name": "files", "source": {"platform": {"package": "files"}, "workspace": null},
			"default_policy": "allow", "tools": [], "timeout_secs": null,
			"network": {"none": {}, "unrestricted": null, "allowlist": null}, "http_credentials": []}],
		"volume": {"data": "disabled"}, "attachments": "disabled",
		"builtin": {"session_display_name": "never", "ask_user": null},
		"allowed_origins": ["*"], "version": 1, "version_id": "v"
	}`
	ctx := context.Background()
	schema := agentSchema()
	raw, err := tftypes.ValueFromJSONWithOpts([]byte(state), schema.Type().TerraformType(ctx), tftypes.ValueFromJSONOpts{})
	if err != nil {
		t.Fatalf("the state does not decode: %v", err)
	}
	var m agentModel
	if diags := (tfsdk.State{Raw: raw, Schema: schema}).Get(ctx, &m); diags.HasError() {
		t.Fatalf("reading the state: %v", diags)
	}
	config, diags := agentConfig(ctx, m)
	if diags.HasError() {
		t.Fatalf("reading the config: %v", diags)
	}
	want := client.MCPGrant{Name: "gh", URL: "https://mcp", DefaultPolicy: "allow", DefaultEventPolicy: client.PolicyDeny,
		ToolLoading: client.ToolLoadingEager}
	if !reflect.DeepEqual(config.MCP[0], want) {
		t.Fatalf("mcp_servers[0] read as %+v, want %+v", config.MCP[0], want)
	}
	if loading := config.Functions[0].ToolLoading; loading != client.ToolLoadingEager {
		t.Fatalf("functions[0].tool_loading read as %q", loading)
	}
	if config.Builtin.Events != nil {
		t.Fatal("builtin.events read as granted")
	}
	if config.Builtin.Time != nil {
		t.Fatal("builtin.time read as granted")
	}
	if config.Stash != nil {
		t.Fatal("stash read as enabled")
	}
}
