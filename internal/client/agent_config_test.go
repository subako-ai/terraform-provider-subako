package client

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func int64p(n int64) *int64 { return &n }
func strp(s string) *string { return &s }

// versionConfig is a config as a version answers it: every field written
// out, as the server serializes `AgentConfigBody`.
const versionConfig = `{
	"system_prompt": "be brief",
	"model": {
		"format": "anthropic", "model": "claude-sonnet-5", "max_tokens": 8192, "context_window": 1000000,
		"image_input": "unsupported", "mid_conversation_tools": "supported",
		"thinking": {"type": "enabled", "budget_tokens": 1024}, "effort": "high"
	},
	"mcp": [{
		"name": "gh", "url": "https://mcp", "default_policy": "require_approval", "tools": [{"name": "t", "policy": "deny"}],
		"default_event_policy": "require_approval", "default_max_events": {"kind": "at_most", "count": 50}, "events": [
			{"name": "push", "policy": "allow", "max_events": {"kind": "unlimited"}},
			{"name": "issue.opened", "policy": "deny"}
		],
		"tool_loading": "deferred"
	}],
	"skills": [{"name": "docs", "skill_id": "sk", "version": {"type": "pinned", "number": 2}}],
	"sandboxes": [{
		"name": "build", "environment": {"type": "platform", "release": "2026"}, "network": {"type": "none"},
		"default_policy": "allow", "tools": []
	}],
	"functions": [
		{
			"name": "files", "source": {"type": "platform", "package": "files"}, "default_policy": "allow",
			"tools": [], "timeout_secs": null, "network": {"type": "none"}, "http_credentials": []
		},
		{
			"name": "gh", "source": {"type": "workspace", "function_id": "fn", "version": {"type": "latest"}},
			"default_policy": "deny", "tools": [{"name": "merge", "policy": "require_approval"}], "timeout_secs": 120,
			"network": {"type": "allowlist", "hosts": ["api.github.com"]}, "http_credentials": ["https://api.github.com"],
			"tool_loading": "deferred"
		}
	],
	"volume": {"data": {"type": "enabled"}},
	"attachments": {"type": "enabled"},
	"stash": {"type": "enabled", "threshold_bytes": 49152},
	"builtin": {
		"session_display_name": {"when": "until_user_edits"},
		"ask_user": {"widgets": [
			{"type": "select"},
			{"type": "custom", "id": "date", "description": "Pick a date.", "props": {"type": "object"}, "answer": {"type": "string", "format": "date"}}
		]},
		"events": {},
		"time": {
			"default_event_policy": "allow", "default_max_events": {"kind": "at_most", "count": 24},
			"events": [{"name": "after", "policy": "deny"}]
		}
	}
}`

// fullConfig is versionConfig as the provider holds it.
func fullConfig() AgentConfig {
	return AgentConfig{
		ModelProviderID: "mp",
		SystemPrompt:    strp("be brief"),
		Model: AnthropicModel{
			Model: "claude-sonnet-5", MaxTokens: 8192, ContextWindow: 1000000,
			ImageInput: ImageInputUnsupported, MidConversationTools: MidConversationToolsSupported,
			Thinking: EnabledThinking{BudgetTokens: 1024}, Effort: strp("high"),
		},
		MCP: []MCPGrant{{Name: "gh", URL: "https://mcp", DefaultPolicy: "require_approval",
			Tools:              []ToolRule{{Name: "t", Policy: "deny"}},
			DefaultEventPolicy: "require_approval", DefaultMaxEvents: AtMostEvents{Count: 50}, Events: []EventRule{
				{Name: "push", Policy: "allow", MaxEvents: UnlimitedEvents{}}, {Name: "issue.opened", Policy: "deny"},
			}, ToolLoading: ToolLoadingDeferred}},
		Skills: []SkillGrant{{Name: "docs", SkillID: "sk", Version: int64p(2)}},
		Sandboxes: []SandboxGrant{{Name: "build", Release: "2026", Network: SandboxNetworkNone,
			DefaultPolicy: "allow"}},
		Functions: []FunctionGrant{
			{Name: "files", Source: PlatformFunction{Package: "files"}, DefaultPolicy: "allow", Network: NoNetwork{},
				ToolLoading: ToolLoadingEager},
			{
				Name: "gh", Source: WorkspaceFunction{FunctionID: "fn"}, DefaultPolicy: "deny",
				Tools:       []ToolRule{{Name: "merge", Policy: "require_approval"}},
				TimeoutSecs: int64p(120), Network: AllowlistNetwork{Hosts: []string{"api.github.com"}},
				HTTPCredentials: []string{"https://api.github.com"}, ToolLoading: ToolLoadingDeferred,
			},
		},
		Volume:      VolumeConfig{Data: VolumeDataEnabled},
		Attachments: AttachmentsEnabled,
		Stash:       &Stash{ThresholdBytes: 49152},
		Builtin: BuiltinGrants{
			SessionDisplayName: DisplayNameUntilUserEdits,
			AskUser: &AskUserGrant{Widgets: []Widget{
				SelectWidget{},
				CustomWidget{ID: "date", Description: "Pick a date.",
					Props: `{"type":"object"}`, Answer: `{"format":"date","type":"string"}`},
			}},
			Events: &EventsGrant{},
			Time: &TimeGrant{DefaultEventPolicy: "allow", DefaultMaxEvents: AtMostEvents{Count: 24},
				Events: []EventRule{{Name: "after", Policy: PolicyDeny}}},
		},
	}
}

func TestAVersionConfigReadsBackAsWhatWasPublished(t *testing.T) {
	version := AgentVersion{Version: 4, ModelProviderID: "mp", Config: json.RawMessage(versionConfig)}
	got, unmanaged, err := version.AgentConfig()
	if err != nil {
		t.Fatal(err)
	}
	if want := fullConfig(); !got.Equal(want) {
		t.Fatalf("\n got %+v\nwant %+v", got, want)
	}
	if names := unmanaged.Names(); len(names) != 0 {
		t.Fatalf("a config the provider types whole is read as holding %v besides", names)
	}
}

// What the provider publishes is what a version answers, where every setting
// says something, so a config published and read back is the config the
// provider started from.
func TestThePublishBodyIsTheShapeAVersionAnswers(t *testing.T) {
	body, err := fullConfig().publishBody()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var published map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &published); err != nil {
		t.Fatal(err)
	}
	if string(published["model_provider_id"]) != `"mp"` {
		t.Fatalf("model_provider_id = %s", published["model_provider_id"])
	}
	delete(published, "model_provider_id")
	config, _ := json.Marshal(published)

	if got, want := CanonicalJSON(string(config)), CanonicalJSON(versionConfig); got != want {
		t.Fatalf("published config\n got %s\nwant %s", got, want)
	}
}

// Every value left out is written as the server would read it, and an
// empty list as an empty list, which the server takes where it refuses null.
// Every default is published but the event settings', a grant's tool loading
// and a model's mid-conversation tools, which are left out.
func TestAMinimalConfigPublishesEveryDefault(t *testing.T) {
	body, err := AgentConfig{ModelProviderID: "mp", Model: OpenAIResponsesModel{Model: "gpt", MaxTokens: 1, ContextWindow: 2}}.publishBody()
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(body)
	want := `{"attachments":{"type":"disabled"},"builtin":{"ask_user":null,"session_display_name":{"when":"never"}},"functions":[],"mcp":[],` +
		`"model":{"context_window":2,"format":"openai_responses","image_input":"supported","max_tokens":1,"model":"gpt","reasoning_effort":null},` +
		`"model_provider_id":"mp","sandboxes":[],"skills":[],"stash":{"type":"disabled"},"system_prompt":null,"volume":{"data":{"type":"disabled"}}}`
	if got := CanonicalJSON(string(encoded)); got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestCanonicalFoldsEmptyListsAndSpellsOutDefaults(t *testing.T) {
	folded := AgentConfig{
		Model:     AnthropicModel{Model: "claude"},
		MCP:       []MCPGrant{{Name: "x", Tools: []ToolRule{}, Events: []EventRule{}}},
		Skills:    []SkillGrant{},
		Sandboxes: []SandboxGrant{{Name: "s", Tools: []ToolRule{}}},
		Functions: []FunctionGrant{{Name: "f", HTTPCredentials: []string{}}},
	}.Canonical()
	want := AgentConfig{
		Model:       AnthropicModel{Model: "claude", ImageInput: ImageInputSupported, MidConversationTools: MidConversationToolsUnsupported},
		MCP:         []MCPGrant{{Name: "x", DefaultEventPolicy: PolicyDeny, ToolLoading: ToolLoadingEager}},
		Sandboxes:   []SandboxGrant{{Name: "s", Network: SandboxNetworkUnrestricted}},
		Functions:   []FunctionGrant{{Name: "f", Network: NoNetwork{}, ToolLoading: ToolLoadingEager}},
		Volume:      VolumeConfig{Data: VolumeDataDisabled},
		Attachments: AttachmentsDisabled,
		Builtin:     BuiltinGrants{SessionDisplayName: DisplayNameNever},
	}
	if !reflect.DeepEqual(folded, want) {
		t.Fatalf("\n got %+v\nwant %+v", folded, want)
	}
}

// An MCP grant's event settings left out are the ones the server reads them
// as, deny with no rules, so the grant equals the one a version answers.
func TestEventSettingsLeftOutAreWhatAVersionAnswers(t *testing.T) {
	leftOut := eventsConfig(MCPGrant{Name: "gh"}, BuiltinGrants{})
	spelled := eventsConfig(MCPGrant{Name: "gh", DefaultEventPolicy: PolicyDeny, Events: []EventRule{}}, BuiltinGrants{})
	if !leftOut.Equal(spelled) {
		t.Fatalf("event settings left out are %+v, spelled out %+v", leftOut.MCP[0], spelled.MCP[0])
	}
	allowing := eventsConfig(MCPGrant{Name: "gh", DefaultEventPolicy: "allow", DefaultMaxEvents: UnlimitedEvents{}}, BuiltinGrants{})
	naming := eventsConfig(MCPGrant{Name: "gh", Events: []EventRule{{Name: "push", Policy: "allow", MaxEvents: UnlimitedEvents{}}}}, BuiltinGrants{})
	granting := eventsConfig(MCPGrant{Name: "gh"}, BuiltinGrants{Events: &EventsGrant{}})
	if leftOut.Equal(allowing) || leftOut.Equal(naming) || leftOut.Equal(granting) {
		t.Fatal("a config allowing or granting events compared equal to one that does neither")
	}
	if !granting.Equal(eventsConfig(MCPGrant{Name: "gh"}, BuiltinGrants{Events: &EventsGrant{}})) {
		t.Fatal("two configs granting events compared unequal")
	}
}

func eventsConfig(grant MCPGrant, builtin BuiltinGrants) AgentConfig {
	return AgentConfig{Model: AnthropicModel{Model: "m"}, MCP: []MCPGrant{grant}, Builtin: builtin}.Canonical()
}

// A publish names an event setting only where it says something: a server
// refuses a field it does not name, and reads one left out as its default.
func TestAPublishLeavesOutAnEventSettingThatSaysNothing(t *testing.T) {
	const absent = ""
	rule := []EventRule{{Name: "push", Policy: "allow", MaxEvents: AtMostEvents{Count: 3}}, {Name: "wipe", Policy: PolicyDeny}}
	const rules = `[{"name":"push","policy":"allow","max_events":{"kind":"at_most","count":3}},{"name":"wipe","policy":"deny"}]`
	for name, tc := range map[string]struct {
		config                      AgentConfig
		policy, limit, rules, grant string
	}{
		"left out":    {eventsConfig(MCPGrant{Name: "gh"}, BuiltinGrants{}), absent, absent, absent, absent},
		"spelled out": {eventsConfig(MCPGrant{Name: "gh", DefaultEventPolicy: PolicyDeny, Events: []EventRule{}}, BuiltinGrants{}), absent, absent, absent, absent},
		"granted":     {eventsConfig(MCPGrant{Name: "gh"}, BuiltinGrants{Events: &EventsGrant{}}), absent, absent, absent, `{}`},
		"allowed": {eventsConfig(MCPGrant{Name: "gh", DefaultEventPolicy: "allow", DefaultMaxEvents: UnlimitedEvents{}}, BuiltinGrants{}),
			`"allow"`, `{"kind":"unlimited"}`, absent, absent},
		"named": {eventsConfig(MCPGrant{Name: "gh", Events: rule}, BuiltinGrants{}), absent, absent, rules, absent},
		"all three": {eventsConfig(MCPGrant{Name: "gh", DefaultEventPolicy: "require_approval", DefaultMaxEvents: AtMostEvents{Count: 50}, Events: rule}, BuiltinGrants{Events: &EventsGrant{}}),
			`"require_approval"`, `{"kind":"at_most","count":50}`, rules, `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			body, err := tc.config.publishJSON(nil)
			if err != nil {
				t.Fatal(err)
			}
			var published struct {
				MCP     []map[string]json.RawMessage `json:"mcp"`
				Builtin map[string]json.RawMessage   `json:"builtin"`
			}
			if err := json.Unmarshal(body, &published); err != nil {
				t.Fatal(err)
			}
			for at, field := range map[string]struct {
				in   map[string]json.RawMessage
				name string
				want string
			}{
				"mcp[0].default_event_policy": {published.MCP[0], "default_event_policy", tc.policy},
				"mcp[0].default_max_events":   {published.MCP[0], "default_max_events", tc.limit},
				"mcp[0].events":               {published.MCP[0], "events", tc.rules},
				"builtin.events":              {published.Builtin, "events", tc.grant},
			} {
				got, named := field.in[field.name]
				if named != (field.want != absent) || string(got) != field.want {
					t.Errorf("published %s as %q (named: %t), want %q", at, got, named, field.want)
				}
			}
			for _, kept := range []string{"name", "url", "default_policy", "tools"} {
				if _, ok := published.MCP[0][kept]; !ok {
					t.Errorf("published no mcp[0].%s", kept)
				}
			}
		})
	}
}

func TestAPublishLeavesOutEagerToolLoading(t *testing.T) {
	config := eventsConfig(MCPGrant{Name: "gh", ToolLoading: ToolLoadingEager}, BuiltinGrants{})
	config.Functions = []FunctionGrant{{Name: "f", Source: PlatformFunction{Package: "files"}, ToolLoading: ToolLoadingEager}}
	body, err := config.publishJSON(nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "tool_loading") {
		t.Fatalf("published %s, which names tool_loading", body)
	}
}

func TestMidConversationToolsArePublishedOnlyWhereSupported(t *testing.T) {
	for format, model := range map[string]func(tools string) ModelConfig{
		FormatAnthropic:       func(tools string) ModelConfig { return AnthropicModel{Model: "m", MidConversationTools: tools} },
		FormatOpenAIResponses: func(tools string) ModelConfig { return OpenAIResponsesModel{Model: "m", MidConversationTools: tools} },
	} {
		for tools, want := range map[string]string{
			"": "", MidConversationToolsUnsupported: "", MidConversationToolsSupported: `"supported"`,
		} {
			t.Run(format+"/"+tools, func(t *testing.T) {
				body, err := AgentConfig{Model: model(tools)}.Canonical().publishJSON(nil)
				if err != nil {
					t.Fatal(err)
				}
				var published struct {
					Model map[string]json.RawMessage `json:"model"`
				}
				if err := json.Unmarshal(body, &published); err != nil {
					t.Fatal(err)
				}
				got, named := published.Model["mid_conversation_tools"]
				if named != (want != "") || string(got) != want {
					t.Errorf("published model.mid_conversation_tools as %q (named: %t), want %q", got, named, want)
				}
			})
		}
	}
}

func TestAModelAnswerReadsItsMidConversationTools(t *testing.T) {
	for format, toolsOf := range map[string]func(ModelConfig) string{
		FormatAnthropic:       func(m ModelConfig) string { return m.(AnthropicModel).MidConversationTools },
		FormatOpenAIResponses: func(m ModelConfig) string { return m.(OpenAIResponsesModel).MidConversationTools },
	} {
		for name, tc := range map[string]struct{ field, want string }{
			"left out":    {``, MidConversationToolsUnsupported},
			"unsupported": {`, "mid_conversation_tools": "unsupported"`, MidConversationToolsUnsupported},
			"supported":   {`, "mid_conversation_tools": "supported"`, MidConversationToolsSupported},
			"misspelled":  {`, "mid_conversation_tools": "sometimes"`, ""},
		} {
			t.Run(format+"/"+name, func(t *testing.T) {
				answered := `{"model": {"format": "` + format + `", "model": "m", "max_tokens": 1, "context_window": 2,
					"image_input": "supported"` + tc.field + `},
					"volume": {"data": {"type": "disabled"}}, "attachments": {"type": "disabled"},
					"builtin": {"session_display_name": {"when": "never"}, "ask_user": null}}`
				config, unmanaged, err := (&AgentVersion{Config: json.RawMessage(answered)}).AgentConfig()
				if tc.want == "" {
					if err == nil || !strings.Contains(err.Error(), `unknown mid-conversation tools "sometimes"`) {
						t.Fatalf("read with error %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := toolsOf(config.Model); got != tc.want {
					t.Errorf("read as %q, want %q", got, tc.want)
				}
				if names := unmanaged.Names(); len(names) != 0 {
					t.Errorf("read as holding %v besides", names)
				}
			})
		}
	}
}

// A publish names the clock only where it is granted, and its event policy
// only where it says something.
func TestAPublishNamesTheClockOnlyWhereItIsGranted(t *testing.T) {
	const absent = ""
	for name, tc := range map[string]struct {
		clock *TimeGrant
		want  string
	}{
		"not granted":         {nil, absent},
		"granted":             {&TimeGrant{}, `{}`},
		"spelled out as deny": {&TimeGrant{DefaultEventPolicy: PolicyDeny, Events: []EventRule{}}, `{}`},
		"allowing timers": {&TimeGrant{DefaultEventPolicy: "allow", DefaultMaxEvents: UnlimitedEvents{},
			Events: []EventRule{{Name: "cron", Policy: PolicyDeny}}},
			`{"default_event_policy":"allow","default_max_events":{"kind":"unlimited"},"events":[{"name":"cron","policy":"deny"}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			config := AgentConfig{Model: AnthropicModel{Model: "m"}, Builtin: BuiltinGrants{Time: tc.clock}}.Canonical()
			body, err := config.publishJSON(nil)
			if err != nil {
				t.Fatal(err)
			}
			var published struct {
				Builtin map[string]json.RawMessage `json:"builtin"`
			}
			if err := json.Unmarshal(body, &published); err != nil {
				t.Fatal(err)
			}
			got, named := published.Builtin["time"]
			if named != (tc.want != absent) || string(got) != tc.want {
				t.Errorf("published builtin.time as %q (named: %t), want %q", got, named, tc.want)
			}
		})
	}
	granted := AgentConfig{Model: AnthropicModel{Model: "m"}, Builtin: BuiltinGrants{Time: &TimeGrant{}}}.Canonical()
	spelled := AgentConfig{Model: AnthropicModel{Model: "m"}, Builtin: BuiltinGrants{
		Time: &TimeGrant{DefaultEventPolicy: PolicyDeny, Events: []EventRule{}}}}.Canonical()
	if !granted.Equal(spelled) {
		t.Fatal("a clock left at its defaults compared unequal to one spelling them out")
	}
	if granted.Equal(AgentConfig{Model: AnthropicModel{Model: "m"}}.Canonical()) {
		t.Fatal("a config granting the clock compared equal to one that does not")
	}
}

func TestAPublishTagsTheStash(t *testing.T) {
	for name, tc := range map[string]struct {
		stash *Stash
		want  string
	}{
		"not set": {nil, `{"type":"disabled"}`},
		"set":     {&Stash{ThresholdBytes: 49152}, `{"threshold_bytes":49152,"type":"enabled"}`},
	} {
		t.Run(name, func(t *testing.T) {
			config := AgentConfig{Model: AnthropicModel{Model: "m"}, Stash: tc.stash}.Canonical()
			body, err := config.publishJSON(nil)
			if err != nil {
				t.Fatal(err)
			}
			var published map[string]json.RawMessage
			if err := json.Unmarshal(body, &published); err != nil {
				t.Fatal(err)
			}
			if got := CanonicalJSON(string(published["stash"])); got != tc.want {
				t.Errorf("published stash as %s, want %s", got, tc.want)
			}
		})
	}
}

// A version that answers no event setting at all reads as one denying every
// event and granting no subscriptions, and as holding nothing besides.
func TestAVersionAnsweringNoEventSettingReadsAsDenyingThem(t *testing.T) {
	const answered = `{
	"system_prompt": null,
	"model": {"format": "openai_responses", "model": "gpt", "max_tokens": 1, "context_window": 2,
		"image_input": "supported", "reasoning_effort": null},
	"mcp": [{"name": "docs", "url": "https://mcp", "default_policy": "allow", "tools": []}],
	"skills": [], "sandboxes": [], "functions": [],
	"volume": {"data": {"type": "disabled"}},
	"attachments": {"type": "disabled"},
	"builtin": {"session_display_name": {"when": "never"}, "ask_user": null}
}`
	version := AgentVersion{ModelProviderID: "mp", Config: json.RawMessage(answered)}
	got, unmanaged, err := version.AgentConfig()
	if err != nil {
		t.Fatal(err)
	}
	want := MCPGrant{Name: "docs", URL: "https://mcp", DefaultPolicy: "allow", DefaultEventPolicy: PolicyDeny,
		ToolLoading: ToolLoadingEager}
	if !reflect.DeepEqual(got.MCP[0], want) {
		t.Fatalf("mcp[0] read as %+v, want %+v", got.MCP[0], want)
	}
	if got.Builtin.Events != nil {
		t.Fatal("builtin.events read as granted")
	}
	if got.Builtin.Time != nil {
		t.Fatal("builtin.time read as granted")
	}
	if got.Stash != nil {
		t.Fatal("stash read as enabled")
	}
	if names := unmanaged.Names(); len(names) != 0 {
		t.Fatalf("read as holding %v besides", names)
	}
}

// A limit is one of the two kinds `EventLimitBody` spells, and a version
// answering any other is not read as one.
func TestAnEventLimitOfNoKindThisProviderSpellsIsRefused(t *testing.T) {
	for _, limit := range []string{`{"kind": "at_least", "count": 1}`, `{"count": 1}`, `5`} {
		answered := strings.Replace(versionConfig, `{"kind": "unlimited"}`, limit, 1)
		version := AgentVersion{ModelProviderID: "mp", Config: json.RawMessage(answered)}
		if _, _, err := version.AgentConfig(); err == nil {
			t.Errorf("a limit of %s was read", limit)
		}
	}
}

func TestEquivalentWidgetSchemasCompareEqual(t *testing.T) {
	spelled := func(props string) AgentConfig {
		return AgentConfig{Model: AnthropicModel{Model: "m"}, Builtin: BuiltinGrants{AskUser: &AskUserGrant{
			Widgets: []Widget{CustomWidget{ID: "w", Props: props, Answer: "{}"}},
		}}}.Canonical()
	}
	if !spelled(`{ "b": 1, "a": [true] }`).Equal(spelled(`{"a":[true],"b":1}`)) {
		t.Fatal("the same schema spelled two ways compared unequal")
	}
	if spelled(`{"a":1}`).Equal(spelled(`{"a":2}`)) {
		t.Fatal("different schemas compared equal")
	}
}

// A version answers every field, an empty list and a null among them, and
// none of those is a field the provider has no type for.
func TestAVersionGrantingAndSettingNothingHoldsNothingUnmanaged(t *testing.T) {
	const answered = `{
	"system_prompt": null,
	"model": {"format": "openai_responses", "model": "gpt", "max_tokens": 1, "context_window": 2,
		"image_input": "supported", "reasoning_effort": null},
	"mcp": [{"name": "docs", "url": "https://mcp", "default_policy": "allow", "tools": [],
		"default_event_policy": "deny", "events": [], "tool_loading": "eager"}],
	"skills": [{"name": "review", "skill_id": "sk", "version": {"type": "latest"}}],
	"sandboxes": [{"name": "build", "environment": {"type": "platform", "release": "2026"},
		"network": {"type": "unrestricted"}, "default_policy": "allow", "tools": []}],
	"functions": [{"name": "files", "source": {"type": "platform", "package": "files"}, "default_policy": "allow",
		"tools": [], "timeout_secs": null, "network": {"type": "allowlist", "hosts": []}, "http_credentials": [],
		"tool_loading": "eager"}],
	"volume": {"data": {"type": "disabled"}},
	"attachments": {"type": "disabled"},
	"stash": {"type": "disabled"},
	"builtin": {"session_display_name": {"when": "never"}, "ask_user": null, "events": null, "time": null}
}`
	version := AgentVersion{ModelProviderID: "mp", Config: json.RawMessage(answered)}
	_, unmanaged, err := version.AgentConfig()
	if err != nil {
		t.Fatal(err)
	}
	if names := unmanaged.Names(); len(names) != 0 {
		t.Fatalf("read as holding %v besides", names)
	}
}

// A value no type here spells cannot be held, so reading one is an error
// wherever it sits.
func TestAVersionConfigHoldingAValueNoTypeSpellsIsRefused(t *testing.T) {
	cases := map[string]struct{ from, to string }{
		"a model format":         {`"format": "anthropic"`, `"format": "gemini"`},
		"a thinking kind":        {`"type": "enabled", "budget_tokens": 1024`, `"type": "eager"`},
		"an effort":              {`"effort": "high"`, `"effort": "ludicrous"`},
		"an image input":         {`"image_input": "unsupported"`, `"image_input": "video"`},
		"a version pin":          {`"type": "pinned", "number": 2`, `"type": "range", "number": 2`},
		"an environment":         {`{"type": "platform", "release": "2026"}`, `{"type": "workspace", "release": "2026"}`},
		"a tool loading":         {"],\n\t\t\"tool_loading\": \"deferred\"", "],\n\t\t\"tool_loading\": \"lazy\""},
		"a function's loading":   {"],\n\t\t\t\"tool_loading\": \"deferred\"", "],\n\t\t\t\"tool_loading\": \"lazy\""},
		"a sandbox network":      {`"network": {"type": "none"}`, `"network": {"type": "vpn"}`},
		"a function source":      {`{"type": "platform", "package": "files"}`, `{"type": "registry", "package": "files"}`},
		"an attachments setting": {`"attachments": {"type": "enabled"}`, `"attachments": {"type": "images"}`},
		"a stash setting":        {`"type": "enabled", "threshold_bytes": 49152`, `"type": "paused", "threshold_bytes": 49152`},
		"a display name setting": {`"when": "until_user_edits"`, `"when": "always"`},
		"a widget":               {`{"type": "select"}`, `{"type": "slider"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(versionConfig, tc.from) {
				t.Fatalf("the fixture holds no %s", tc.from)
			}
			edited := strings.Replace(versionConfig, tc.from, tc.to, 1)
			version := AgentVersion{Config: json.RawMessage(edited)}
			if _, _, err := version.AgentConfig(); err == nil {
				t.Fatalf("decoded %s", edited)
			}
		})
	}
}

// A field this provider has no type for is read past and named: one of the
// config's own as it was spelled, one deeper by where it sits.
func TestAVersionConfigHoldingAFieldNoTypeNamesIsReadAndTheFieldNamed(t *testing.T) {
	cases := map[string]struct{ from, to, at string }{
		"a model setting":           {`"effort": "high"`, `"effort": "high", "speed": "fast"`, "model.speed"},
		"a thinking setting":        {`"budget_tokens": 1024`, `"budget_tokens": 1024, "floor": 1`, "model.thinking.floor"},
		"an mcp grant field":        {`"url": "https://mcp"`, `"url": "https://mcp", "headers": {}`, "mcp[0].headers"},
		"an event rule field":       {`{"name": "issue.opened", "policy": "deny"}`, `{"name": "issue.opened", "policy": "deny", "note": "n"}`, "mcp[0].events[1].note"},
		"an events grant field":     {`"events": {}`, `"events": {"limit": 4}`, "builtin.events.limit"},
		"a function network field":  {`"hosts": ["api.github.com"]`, `"hosts": ["api.github.com"], "ports": [443]`, "functions[1].network.ports"},
		"a volume root":             {`"data": {"type": "enabled"}`, `"data": {"type": "enabled"}, "scratch": {"type": "enabled"}`, "volume.scratch"},
		"a stash field":             {`"threshold_bytes": 49152`, `"threshold_bytes": 49152, "preview_bytes": 512`, "stash.preview_bytes"},
		"an attachments field":      {`"attachments": {"type": "enabled"}`, `"attachments": {"type": "enabled", "max": 3}`, "attachments.max"},
		"a custom widget field":     {`"description": "Pick a date."`, `"description": "Pick a date.", "icon": "cal"`, "builtin.ask_user.widgets[1].icon"},
		"a built-in server":         {`"session_display_name"`, `"memory": {}, "session_display_name"`, "builtin.memory"},
		"a function grant field":    {`"timeout_secs": 120`, `"timeout_secs": 120, "memory_mb": 64`, "functions[1].memory_mb"},
		"a sandbox grant field":     {`"default_policy": "allow", "tools": []`, `"default_policy": "allow", "tools": [], "cpus": 2`, "sandboxes[0].cpus"},
		"a widget kind with fields": {`{"type": "select"}`, `{"type": "select", "options": []}`, "builtin.ask_user.widgets[0].options"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(versionConfig, tc.from) {
				t.Fatalf("the fixture holds no %s", tc.from)
			}
			edited := strings.Replace(versionConfig, tc.from, tc.to, 1)
			version := AgentVersion{ModelProviderID: "mp", Config: json.RawMessage(edited)}
			got, unmanaged, err := version.AgentConfig()
			if err != nil {
				t.Fatal(err)
			}
			if want := fullConfig(); !got.Equal(want) {
				t.Fatalf("\n got %+v\nwant %+v", got, want)
			}
			if len(unmanaged.Fields) != 0 || !slices.Equal(unmanaged.Nested, []string{tc.at}) {
				t.Fatalf("read as holding %v and %v besides, want %s", unmanaged.Fields, unmanaged.Nested, tc.at)
			}
		})
	}
}

// One of the config's own fields is held as it was spelled, and a publish
// sends it back beside the config -- but never in place of a field the
// config types.
func TestAFieldOfTheConfigItselfIsCarriedByAPublish(t *testing.T) {
	edited := strings.Replace(versionConfig, `"system_prompt": "be brief"`, `"system_prompt": "be brief", "subagent": {"type": "enabled"}`, 1)
	if edited == versionConfig {
		t.Fatal("the fixture holds no system prompt to edit beside")
	}
	version := AgentVersion{ModelProviderID: "mp", Config: json.RawMessage(edited)}
	config, unmanaged, err := version.AgentConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(unmanaged.Nested) != 0 || CanonicalJSON(string(unmanaged.Fields["subagent"])) != `{"type":"enabled"}` {
		t.Fatalf("read as holding %v and %v besides", unmanaged.Fields, unmanaged.Nested)
	}
	carried := map[string]json.RawMessage{
		"subagent":      unmanaged.Fields["subagent"],
		"system_prompt": json.RawMessage(`"be someone else"`),
	}
	body, err := config.publishJSON(carried)
	if err != nil {
		t.Fatal(err)
	}
	var sent map[string]json.RawMessage
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatal(err)
	}
	if got := CanonicalJSON(string(sent["subagent"])); got != `{"type":"enabled"}` {
		t.Fatalf("published subagent %s", got)
	}
	if string(sent["system_prompt"]) != `"be brief"` {
		t.Fatalf("published system_prompt %s, the config's own is be brief", sent["system_prompt"])
	}
}
