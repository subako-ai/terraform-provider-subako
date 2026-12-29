package client

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
)

// AgentConfig is everything one published agent version carries:
// `AgentConfigBody`, and the model provider the version publishes against.
// It is held in its canonical form (see Canonical), so two configs that would
// publish the same version compare equal.
type AgentConfig struct {
	ModelProviderID string
	SystemPrompt    *string
	Model           ModelConfig
	MCP             []MCPGrant
	Skills          []SkillGrant
	Sandboxes       []SandboxGrant
	Functions       []FunctionGrant
	Volume          VolumeConfig
	Attachments     Attachments
	Stash           *Stash
	Builtin         BuiltinGrants
}

// configBody is `AgentConfigBody`. A version answers every field, and
// publishing takes the same shape, so one type reads and writes it.
type configBody struct {
	SystemPrompt *string         `json:"system_prompt"`
	Model        json.RawMessage `json:"model"`
	MCP          []MCPGrant      `json:"mcp"`
	Skills       []SkillGrant    `json:"skills"`
	Sandboxes    []SandboxGrant  `json:"sandboxes"`
	Functions    []FunctionGrant `json:"functions"`
	Volume       VolumeConfig    `json:"volume"`
	Attachments  Attachments     `json:"attachments"`
	Stash        stashBody       `json:"stash"`
	Builtin      BuiltinGrants   `json:"builtin"`
}

// publishBody is `PublishAgentVersionBody`: the config with the model
// provider beside it. It is configBody but for the event settings and the tool
// loading of a grant and the mid-conversation tools of a model, which a
// publish leaves out where they say nothing: the server refuses a field it
// does not name, and one that names none of them reads a body without them
// exactly as one that names them reads their defaults.
type publishBody struct {
	ModelProviderID string              `json:"model_provider_id"`
	SystemPrompt    *string             `json:"system_prompt"`
	Model           json.RawMessage     `json:"model"`
	MCP             []publishedMCPGrant `json:"mcp"`
	Skills          []SkillGrant        `json:"skills"`
	Sandboxes       []SandboxGrant      `json:"sandboxes"`
	Functions       []functionGrantJSON `json:"functions"`
	Volume          VolumeConfig        `json:"volume"`
	Attachments     Attachments         `json:"attachments"`
	Stash           stashBody           `json:"stash"`
	Builtin         publishedBuiltin    `json:"builtin"`
}

// publishJSON is the publish body with carried beside the config's own
// fields: what the latest version holds that this provider has no type for,
// sent back as it was read. A field the config does type is the config's.
func (c AgentConfig) publishJSON(carried map[string]json.RawMessage) ([]byte, error) {
	body, err := c.publishBody()
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	if len(carried) == 0 {
		return encoded, nil
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	for name, value := range carried {
		if _, typed := fields[name]; !typed {
			fields[name] = value
		}
	}
	return json.Marshal(fields)
}

// publishBody is the config as a publish sends it: every field of
// versionBody, each event setting, tool loading and mid-conversation tools
// only where it says something.
func (c AgentConfig) publishBody() (publishBody, error) {
	c.Model = publishedModel(c.Model)
	full, err := c.versionBody()
	if err != nil {
		return publishBody{}, err
	}
	mcp := make([]publishedMCPGrant, len(full.MCP))
	for i, grant := range full.MCP {
		if mcp[i], err = grant.published(); err != nil {
			return publishBody{}, err
		}
	}
	functions := make([]functionGrantJSON, len(full.Functions))
	for i, grant := range full.Functions {
		if functions[i], err = grant.published(); err != nil {
			return publishBody{}, err
		}
	}
	return publishBody{
		ModelProviderID: c.ModelProviderID,
		SystemPrompt:    full.SystemPrompt,
		Model:           full.Model,
		MCP:             mcp,
		Skills:          full.Skills,
		Sandboxes:       full.Sandboxes,
		Functions:       functions,
		Volume:          full.Volume,
		Attachments:     full.Attachments,
		Stash:           full.Stash,
		Builtin:         publishedBuiltin(full.Builtin),
	}, nil
}

// versionBody is the config as a version answers it: every field in full,
// the event settings at their defaults included.
func (c AgentConfig) versionBody() (configBody, error) {
	model, err := json.Marshal(c.Model)
	if err != nil {
		return configBody{}, fmt.Errorf("encode model: %w", err)
	}
	return configBody{
		SystemPrompt: c.SystemPrompt,
		Model:        model,
		MCP:          orEmpty(c.MCP),
		Skills:       orEmpty(c.Skills),
		Sandboxes:    orEmpty(c.Sandboxes),
		Functions:    orEmpty(c.Functions),
		Volume:       c.Volume,
		Attachments:  c.Attachments,
		Stash:        stashBody{c.Stash},
		Builtin:      c.Builtin,
	}, nil
}

// Unmanaged is what a version's config holds that this provider has no type
// for. Reading it is no error; what a publish does about it is the
// publisher's to decide, since a publish replaces the whole config.
type Unmanaged struct {
	// Fields are the config's own fields, by name, as the version spells
	// them. A publish that sends them along leaves each as it was.
	Fields map[string]json.RawMessage
	// Nested are the paths of the fields inside one this provider does type.
	// It rebuilds that one from its own type, so a publish would drop them.
	Nested []string
}

// Names are the unmanaged fields' paths, sorted.
func (u Unmanaged) Names() []string {
	names := slices.Collect(maps.Keys(u.Fields))
	names = append(names, u.Nested...)
	slices.Sort(names)
	return names
}

// AgentConfig decodes the config the version was published with, and names
// what it holds that this provider has no type for. A value no type spells
// -- a model format, a widget kind -- is an error: nothing could hold it.
func (v *AgentVersion) AgentConfig() (AgentConfig, Unmanaged, error) {
	config, err := v.typedConfig()
	if err != nil {
		return AgentConfig{}, Unmanaged{}, err
	}
	unmanaged, err := v.unmanaged(config)
	if err != nil {
		return AgentConfig{}, Unmanaged{}, fmt.Errorf("decode agent version %d config: %w", v.Version, err)
	}
	return config, unmanaged, nil
}

// unmanaged is what the version's config holds that config, written back
// out as a version answers it, does not: a version answers every field, so a
// field the written config lacks is one no type here names. The comparison
// is against versionBody, never the publish body, which leaves out fields
// this provider does type.
func (v *AgentVersion) unmanaged(config AgentConfig) (Unmanaged, error) {
	body, err := config.versionBody()
	if err != nil {
		return Unmanaged{}, err
	}
	written, err := json.Marshal(body)
	if err != nil {
		return Unmanaged{}, err
	}
	var read, typed map[string]any
	if err := json.Unmarshal(v.Config, &read); err != nil {
		return Unmanaged{}, err
	}
	if err := json.Unmarshal(written, &typed); err != nil {
		return Unmanaged{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(v.Config, &raw); err != nil {
		return Unmanaged{}, err
	}
	unmanaged := Unmanaged{}
	for _, name := range slices.Sorted(maps.Keys(read)) {
		known, ok := typed[name]
		if !ok {
			if unmanaged.Fields == nil {
				unmanaged.Fields = map[string]json.RawMessage{}
			}
			unmanaged.Fields[name] = raw[name]
			continue
		}
		unmanaged.Nested = append(unmanaged.Nested, untyped(name, read[name], known)...)
	}
	return unmanaged, nil
}

// untyped lists the paths under at of the object fields read holds and typed
// does not. Lists are walked element by element: writing a config back out
// keeps their order.
func untyped(at string, read, typed any) []string {
	switch read := read.(type) {
	case map[string]any:
		typed, ok := typed.(map[string]any)
		if !ok {
			return nil
		}
		var paths []string
		for _, name := range slices.Sorted(maps.Keys(read)) {
			path := at + "." + name
			known, ok := typed[name]
			if !ok {
				paths = append(paths, path)
				continue
			}
			paths = append(paths, untyped(path, read[name], known)...)
		}
		return paths
	case []any:
		typed, ok := typed.([]any)
		if !ok {
			return nil
		}
		var paths []string
		for i := range min(len(read), len(typed)) {
			paths = append(paths, untyped(fmt.Sprintf("%s[%d]", at, i), read[i], typed[i])...)
		}
		return paths
	}
	return nil
}

func (v *AgentVersion) typedConfig() (AgentConfig, error) {
	var body configBody
	if err := json.Unmarshal(v.Config, &body); err != nil {
		return AgentConfig{}, fmt.Errorf("decode agent version %d config: %w", v.Version, err)
	}
	model, err := decodeModel(body.Model)
	if err != nil {
		return AgentConfig{}, fmt.Errorf("decode agent version %d model: %w", v.Version, err)
	}
	return AgentConfig{
		ModelProviderID: v.ModelProviderID,
		SystemPrompt:    body.SystemPrompt,
		Model:           model,
		MCP:             body.MCP,
		Skills:          body.Skills,
		Sandboxes:       body.Sandboxes,
		Functions:       body.Functions,
		Volume:          body.Volume,
		Attachments:     body.Attachments,
		Stash:           body.Stash.enabled,
		Builtin:         body.Builtin,
	}.Canonical(), nil
}

// Equal reports whether two configs would publish the same version. Both
// sides are Canonical, so they compare field by field.
func (c AgentConfig) Equal(other AgentConfig) bool {
	return reflect.DeepEqual(c, other)
}

// Canonical folds every empty list to nil and spells out each default the
// server applies to a value left out, so a config read back from a version
// equals the one that published it.
func (c AgentConfig) Canonical() AgentConfig {
	out := c
	out.Model = canonicalModel(c.Model)
	out.MCP = nil
	for _, grant := range c.MCP {
		grant.Tools = nilIfEmpty(grant.Tools)
		if grant.DefaultEventPolicy == "" {
			grant.DefaultEventPolicy = PolicyDeny
		}
		grant.Events = nilIfEmpty(grant.Events)
		if grant.ToolLoading == "" {
			grant.ToolLoading = ToolLoadingEager
		}
		out.MCP = append(out.MCP, grant)
	}
	out.Skills = nilIfEmpty(slices.Clone(c.Skills))
	out.Sandboxes = nil
	for _, grant := range c.Sandboxes {
		grant.Tools = nilIfEmpty(grant.Tools)
		if grant.Network == "" {
			grant.Network = SandboxNetworkUnrestricted
		}
		out.Sandboxes = append(out.Sandboxes, grant)
	}
	out.Functions = nil
	for _, grant := range c.Functions {
		grant.Tools = nilIfEmpty(grant.Tools)
		grant.HTTPCredentials = nilIfEmpty(grant.HTTPCredentials)
		if grant.Network == nil {
			grant.Network = NoNetwork{}
		}
		if grant.ToolLoading == "" {
			grant.ToolLoading = ToolLoadingEager
		}
		out.Functions = append(out.Functions, grant)
	}
	if out.Volume.Data == "" {
		out.Volume.Data = VolumeDataDisabled
	}
	if out.Attachments == "" {
		out.Attachments = AttachmentsDisabled
	}
	if out.Builtin.SessionDisplayName == "" {
		out.Builtin.SessionDisplayName = DisplayNameNever
	}
	if c.Builtin.AskUser != nil {
		widgets := make([]Widget, len(c.Builtin.AskUser.Widgets))
		for i, widget := range c.Builtin.AskUser.Widgets {
			widgets[i] = canonicalWidget(widget)
		}
		out.Builtin.AskUser = &AskUserGrant{Widgets: widgets}
	}
	if c.Builtin.Time != nil {
		clock := *c.Builtin.Time
		if clock.DefaultEventPolicy == "" {
			clock.DefaultEventPolicy = PolicyDeny
		}
		clock.Events = nilIfEmpty(clock.Events)
		out.Builtin.Time = &clock
	}
	return out
}

func nilIfEmpty[T any](list []T) []T {
	if len(list) == 0 {
		return nil
	}
	return list
}

// orEmpty spells a nil list as an empty one: the server takes a list left
// out, but not one written as null.
func orEmpty[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

// tagOf reads the tag a variant carries under key, without the rest.
func tagOf(data []byte, key string) (string, error) {
	var tags map[string]json.RawMessage
	if err := json.Unmarshal(data, &tags); err != nil {
		return "", err
	}
	raw, ok := tags[key]
	if !ok {
		return "", fmt.Errorf("missing %q", key)
	}
	var tag string
	if err := json.Unmarshal(raw, &tag); err != nil {
		return "", fmt.Errorf("%q is not a string: %w", key, err)
	}
	return tag, nil
}

// oneOf checks that value is one a closed set of spellings holds.
func oneOf(what, value string, allowed ...string) error {
	if slices.Contains(allowed, value) {
		return nil
	}
	return fmt.Errorf("unknown %s %q", what, value)
}

// Model wire formats, as `ModelProviderFormatBody` spells them.
const (
	FormatAnthropic       = "anthropic"
	FormatOpenAIResponses = "openai_responses"
)

// Image input, as `ImageInputBody` spells it.
const (
	ImageInputSupported   = "supported"
	ImageInputUnsupported = "unsupported"
)

// ImageInputs are the spellings of `ImageInputBody`.
var ImageInputs = []string{ImageInputSupported, ImageInputUnsupported}

const (
	MidConversationToolsSupported   = "supported"
	MidConversationToolsUnsupported = "unsupported"
)

var MidConversationTools = []string{MidConversationToolsSupported, MidConversationToolsUnsupported}

// AnthropicEfforts are the spellings of `AnthropicEffortBody`.
var AnthropicEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// ReasoningEfforts are the spellings of `ReasoningEffortBody`.
var ReasoningEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh"}

// ModelConfig is `ModelConfigBody`: one wire format and the settings that
// format carries. The two types below are its only forms -- the unexported
// method seals the interface -- and each writes its own format tag.
type ModelConfig interface {
	json.Marshaler
	// Format is the tag the wire carries, as `ModelProviderFormatBody`
	// spells it.
	Format() string
	sealedModelConfig()
}

// AnthropicModel is `AnthropicModelBody`. A nil Thinking or Effort takes the
// model's own default.
type AnthropicModel struct {
	Model                string
	MaxTokens            int64
	ContextWindow        int64
	ImageInput           string
	MidConversationTools string
	Thinking             AnthropicThinking
	Effort               *string
}

// OpenAIResponsesModel is `OpenaiResponsesModelBody`.
type OpenAIResponsesModel struct {
	Model                string
	MaxTokens            int64
	ContextWindow        int64
	ImageInput           string
	MidConversationTools string
	ReasoningEffort      *string
}

func (AnthropicModel) Format() string       { return FormatAnthropic }
func (OpenAIResponsesModel) Format() string { return FormatOpenAIResponses }

func (AnthropicModel) sealedModelConfig()       {}
func (OpenAIResponsesModel) sealedModelConfig() {}

type anthropicBody struct {
	Format               string          `json:"format"`
	Model                string          `json:"model"`
	MaxTokens            int64           `json:"max_tokens"`
	ContextWindow        int64           `json:"context_window"`
	ImageInput           string          `json:"image_input"`
	MidConversationTools string          `json:"mid_conversation_tools,omitempty"`
	Thinking             json.RawMessage `json:"thinking"`
	Effort               *string         `json:"effort"`
}

type openaiResponsesBody struct {
	Format               string  `json:"format"`
	Model                string  `json:"model"`
	MaxTokens            int64   `json:"max_tokens"`
	ContextWindow        int64   `json:"context_window"`
	ImageInput           string  `json:"image_input"`
	MidConversationTools string  `json:"mid_conversation_tools,omitempty"`
	ReasoningEffort      *string `json:"reasoning_effort"`
}

func (m AnthropicModel) MarshalJSON() ([]byte, error) {
	thinking := json.RawMessage("null")
	if m.Thinking != nil {
		encoded, err := json.Marshal(m.Thinking)
		if err != nil {
			return nil, err
		}
		thinking = encoded
	}
	return json.Marshal(anthropicBody{
		Format:               m.Format(),
		Model:                m.Model,
		MaxTokens:            m.MaxTokens,
		ContextWindow:        m.ContextWindow,
		ImageInput:           imageInputOrDefault(m.ImageInput),
		MidConversationTools: m.MidConversationTools,
		Thinking:             thinking,
		Effort:               m.Effort,
	})
}

func (m OpenAIResponsesModel) MarshalJSON() ([]byte, error) {
	return json.Marshal(openaiResponsesBody{
		Format:               m.Format(),
		Model:                m.Model,
		MaxTokens:            m.MaxTokens,
		ContextWindow:        m.ContextWindow,
		ImageInput:           imageInputOrDefault(m.ImageInput),
		MidConversationTools: m.MidConversationTools,
		ReasoningEffort:      m.ReasoningEffort,
	})
}

// imageInputOrDefault is what the server reads an absent image input as.
func imageInputOrDefault(input string) string {
	if input == "" {
		return ImageInputSupported
	}
	return input
}

// decodeModel reads `ModelConfigBody`. A format this provider has no type
// for is drift between server and provider, so it is refused rather than
// guessed at.
func decodeModel(data []byte) (ModelConfig, error) {
	format, err := tagOf(data, "format")
	if err != nil {
		return nil, err
	}
	switch format {
	case FormatAnthropic:
		body := anthropicBody{MidConversationTools: MidConversationToolsUnsupported}
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, err
		}
		if err := oneOf("image input", body.ImageInput, ImageInputs...); err != nil {
			return nil, err
		}
		if err := oneOf("mid-conversation tools", body.MidConversationTools, MidConversationTools...); err != nil {
			return nil, err
		}
		if body.Effort != nil {
			if err := oneOf("anthropic effort", *body.Effort, AnthropicEfforts...); err != nil {
				return nil, err
			}
		}
		var thinking AnthropicThinking
		if len(body.Thinking) > 0 && string(body.Thinking) != "null" {
			if thinking, err = decodeThinking(body.Thinking); err != nil {
				return nil, err
			}
		}
		return AnthropicModel{
			Model:                body.Model,
			MaxTokens:            body.MaxTokens,
			ContextWindow:        body.ContextWindow,
			ImageInput:           body.ImageInput,
			MidConversationTools: body.MidConversationTools,
			Thinking:             thinking,
			Effort:               body.Effort,
		}, nil
	case FormatOpenAIResponses:
		body := openaiResponsesBody{MidConversationTools: MidConversationToolsUnsupported}
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, err
		}
		if err := oneOf("image input", body.ImageInput, ImageInputs...); err != nil {
			return nil, err
		}
		if err := oneOf("mid-conversation tools", body.MidConversationTools, MidConversationTools...); err != nil {
			return nil, err
		}
		if body.ReasoningEffort != nil {
			if err := oneOf("reasoning effort", *body.ReasoningEffort, ReasoningEfforts...); err != nil {
				return nil, err
			}
		}
		return OpenAIResponsesModel{
			Model:                body.Model,
			MaxTokens:            body.MaxTokens,
			ContextWindow:        body.ContextWindow,
			ImageInput:           body.ImageInput,
			MidConversationTools: body.MidConversationTools,
			ReasoningEffort:      body.ReasoningEffort,
		}, nil
	default:
		return nil, fmt.Errorf("unknown model format %q", format)
	}
}

func canonicalModel(model ModelConfig) ModelConfig {
	switch m := model.(type) {
	case AnthropicModel:
		m.ImageInput = imageInputOrDefault(m.ImageInput)
		m.MidConversationTools = cmp.Or(m.MidConversationTools, MidConversationToolsUnsupported)
		return m
	case OpenAIResponsesModel:
		m.ImageInput = imageInputOrDefault(m.ImageInput)
		m.MidConversationTools = cmp.Or(m.MidConversationTools, MidConversationToolsUnsupported)
		return m
	}
	return model
}

// publishedModel is the model as a publish sends it: without mid-conversation
// tools of `unsupported`.
func publishedModel(model ModelConfig) ModelConfig {
	switch m := model.(type) {
	case AnthropicModel:
		if m.MidConversationTools == MidConversationToolsUnsupported {
			m.MidConversationTools = ""
		}
		return m
	case OpenAIResponsesModel:
		if m.MidConversationTools == MidConversationToolsUnsupported {
			m.MidConversationTools = ""
		}
		return m
	}
	return model
}

// AnthropicThinking is `AnthropicThinkingBody`: how much the model thinks
// before it answers. The four types below are its only forms.
type AnthropicThinking interface {
	json.Marshaler
	sealedAnthropicThinking()
}

// Thinking kinds, as `AnthropicThinkingBody` tags them.
const (
	ThinkingAdaptive     = "adaptive"
	ThinkingDisabled     = "disabled"
	ThinkingBetweenTools = "between_tools"
	ThinkingEnabled      = "enabled"
)

type (
	// AdaptiveThinking lets the model decide how much to think.
	AdaptiveThinking struct{}
	// DisabledThinking turns thinking off.
	DisabledThinking struct{}
	// BetweenToolsThinking thinks between tool calls.
	BetweenToolsThinking struct{}
	// EnabledThinking thinks within a fixed budget.
	EnabledThinking struct {
		BudgetTokens int64
	}
)

func (AdaptiveThinking) sealedAnthropicThinking()     {}
func (DisabledThinking) sealedAnthropicThinking()     {}
func (BetweenToolsThinking) sealedAnthropicThinking() {}
func (EnabledThinking) sealedAnthropicThinking()      {}

type typeTag struct {
	Type string `json:"type"`
}

type enabledThinkingBody struct {
	Type         string `json:"type"`
	BudgetTokens int64  `json:"budget_tokens"`
}

func (AdaptiveThinking) MarshalJSON() ([]byte, error) {
	return json.Marshal(typeTag{ThinkingAdaptive})
}

func (DisabledThinking) MarshalJSON() ([]byte, error) {
	return json.Marshal(typeTag{ThinkingDisabled})
}

func (BetweenToolsThinking) MarshalJSON() ([]byte, error) {
	return json.Marshal(typeTag{ThinkingBetweenTools})
}

func (t EnabledThinking) MarshalJSON() ([]byte, error) {
	return json.Marshal(enabledThinkingBody{Type: ThinkingEnabled, BudgetTokens: t.BudgetTokens})
}

func decodeThinking(data []byte) (AnthropicThinking, error) {
	kind, err := tagOf(data, "type")
	if err != nil {
		return nil, fmt.Errorf("thinking: %w", err)
	}
	if kind == ThinkingEnabled {
		var body enabledThinkingBody
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, fmt.Errorf("thinking: %w", err)
		}
		return EnabledThinking{BudgetTokens: body.BudgetTokens}, nil
	}
	if err := json.Unmarshal(data, &typeTag{}); err != nil {
		return nil, fmt.Errorf("thinking: %w", err)
	}
	switch kind {
	case ThinkingAdaptive:
		return AdaptiveThinking{}, nil
	case ThinkingDisabled:
		return DisabledThinking{}, nil
	case ThinkingBetweenTools:
		return BetweenToolsThinking{}, nil
	}
	return nil, fmt.Errorf("unknown thinking %q", kind)
}

// PolicyDeny is the `PolicyActionBody` that refuses.
const PolicyDeny = "deny"

// Policy actions, as `PolicyActionBody` spells them.
var PolicyActions = []string{"allow", "require_approval", PolicyDeny}

const (
	ToolLoadingEager    = "eager"
	ToolLoadingDeferred = "deferred"
)

var ToolLoadings = []string{ToolLoadingEager, ToolLoadingDeferred}

// MCPGrant is `McpGrantBody`. DefaultEventPolicy covers every event Events
// does not name; left empty it is `deny`, which with no rules is what the
// server reads a grant naming neither as. DefaultMaxEvents is the limit of
// an event DefaultEventPolicy covers, nil where that policy is `deny`.
type MCPGrant struct {
	Name               string
	URL                string
	DefaultPolicy      string
	Tools              []ToolRule
	DefaultEventPolicy string
	DefaultMaxEvents   EventLimit
	Events             []EventRule
	ToolLoading        string
}

type mcpGrantJSON struct {
	Name               string          `json:"name"`
	URL                string          `json:"url"`
	DefaultPolicy      string          `json:"default_policy"`
	Tools              []ToolRule      `json:"tools"`
	DefaultEventPolicy string          `json:"default_event_policy"`
	DefaultMaxEvents   json.RawMessage `json:"default_max_events"`
	Events             []EventRule     `json:"events"`
	ToolLoading        string          `json:"tool_loading"`
}

// MarshalJSON writes the grant in full, as a version answers it: no tool and
// no event rule are empty lists, the default event policy is spelled out,
// and no default limit is null.
func (g MCPGrant) MarshalJSON() ([]byte, error) {
	written, err := g.body()
	if err != nil {
		return nil, err
	}
	if written.DefaultEventPolicy == "" {
		written.DefaultEventPolicy = PolicyDeny
	}
	written.Events = orEmpty(g.Events)
	return json.Marshal(written)
}

func (g MCPGrant) body() (mcpGrantJSON, error) {
	limit, err := limitJSON(g.DefaultMaxEvents)
	if err != nil {
		return mcpGrantJSON{}, err
	}
	return mcpGrantJSON{
		Name:               g.Name,
		URL:                g.URL,
		DefaultPolicy:      g.DefaultPolicy,
		Tools:              orEmpty(g.Tools),
		DefaultEventPolicy: g.DefaultEventPolicy,
		DefaultMaxEvents:   limit,
		Events:             g.Events,
		ToolLoading:        g.ToolLoading,
	}, nil
}

func (g *MCPGrant) UnmarshalJSON(data []byte) error {
	raw := mcpGrantJSON{ToolLoading: ToolLoadingEager}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	limit, err := decodeOptionalLimit(raw.DefaultMaxEvents)
	if err != nil {
		return fmt.Errorf("default_max_events: %w", err)
	}
	if err := oneOf("tool loading", raw.ToolLoading, ToolLoadings...); err != nil {
		return fmt.Errorf("mcp grant %q: %w", raw.Name, err)
	}
	*g = MCPGrant{
		Name:               raw.Name,
		URL:                raw.URL,
		DefaultPolicy:      raw.DefaultPolicy,
		Tools:              raw.Tools,
		DefaultEventPolicy: raw.DefaultEventPolicy,
		DefaultMaxEvents:   limit,
		Events:             raw.Events,
		ToolLoading:        raw.ToolLoading,
	}
	return nil
}

// publishedMCPGrant is an MCPGrant as a publish sends it: without a default
// event policy of `deny`, its absent limit, an empty list of event rules, or
// a tool loading of `eager`.
type publishedMCPGrant struct {
	Name               string          `json:"name"`
	URL                string          `json:"url"`
	DefaultPolicy      string          `json:"default_policy"`
	Tools              []ToolRule      `json:"tools"`
	DefaultEventPolicy string          `json:"default_event_policy,omitempty"`
	DefaultMaxEvents   json.RawMessage `json:"default_max_events,omitempty"`
	Events             []EventRule     `json:"events,omitempty"`
	ToolLoading        string          `json:"tool_loading,omitempty"`
}

func (g MCPGrant) published() (publishedMCPGrant, error) {
	body, err := g.body()
	if err != nil {
		return publishedMCPGrant{}, err
	}
	written := publishedMCPGrant(body)
	if written.DefaultEventPolicy == PolicyDeny {
		written.DefaultEventPolicy = ""
	}
	if g.DefaultMaxEvents == nil {
		written.DefaultMaxEvents = nil
	}
	if written.ToolLoading == ToolLoadingEager {
		written.ToolLoading = ""
	}
	return written, nil
}

// ToolRule is `ToolRuleBody`.
type ToolRule struct {
	Name   string `json:"name"`
	Policy string `json:"policy"`
}

// EventRule is `EventRuleBody`. MaxEvents is the event's limit, nil where
// Policy is `deny`.
type EventRule struct {
	Name      string
	Policy    string
	MaxEvents EventLimit
}

type eventRuleJSON struct {
	Name      string          `json:"name"`
	Policy    string          `json:"policy"`
	MaxEvents json.RawMessage `json:"max_events,omitempty"`
}

// MarshalJSON writes the rule as a version answers it: a denied event has no
// limit to name.
func (r EventRule) MarshalJSON() ([]byte, error) {
	var limit json.RawMessage
	if r.MaxEvents != nil {
		encoded, err := json.Marshal(r.MaxEvents)
		if err != nil {
			return nil, err
		}
		limit = encoded
	}
	return json.Marshal(eventRuleJSON{Name: r.Name, Policy: r.Policy, MaxEvents: limit})
}

func (r *EventRule) UnmarshalJSON(data []byte) error {
	var raw eventRuleJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	limit, err := decodeOptionalLimit(raw.MaxEvents)
	if err != nil {
		return fmt.Errorf("max_events: %w", err)
	}
	*r = EventRule{Name: raw.Name, Policy: raw.Policy, MaxEvents: limit}
	return nil
}

// EventLimit is `EventLimitBody`: how many of an event a subscription brings
// before a person speaks again. The two types below are its only forms.
type EventLimit interface {
	json.Marshaler
	sealedEventLimit()
}

type (
	// UnlimitedEvents brings every event the subscription sees.
	UnlimitedEvents struct{}
	// AtMostEvents brings Count events, then ends the subscription.
	AtMostEvents struct {
		Count int64
	}
)

func (UnlimitedEvents) sealedEventLimit() {}
func (AtMostEvents) sealedEventLimit()    {}

// Event limit kinds, as `EventLimitBody` tags them.
const (
	EventLimitUnlimited = "unlimited"
	EventLimitAtMost    = "at_most"
)

type kindTag struct {
	Kind string `json:"kind"`
}

type atMostBody struct {
	Kind  string `json:"kind"`
	Count int64  `json:"count"`
}

func (UnlimitedEvents) MarshalJSON() ([]byte, error) {
	return json.Marshal(kindTag{EventLimitUnlimited})
}

func (l AtMostEvents) MarshalJSON() ([]byte, error) {
	return json.Marshal(atMostBody{Kind: EventLimitAtMost, Count: l.Count})
}

// limitJSON is a limit as a version answers it, null where there is none.
func limitJSON(limit EventLimit) (json.RawMessage, error) {
	if limit == nil {
		return json.RawMessage("null"), nil
	}
	return json.Marshal(limit)
}

// decodeOptionalLimit reads a limit that may be left out or null.
func decodeOptionalLimit(data json.RawMessage) (EventLimit, error) {
	if len(data) == 0 || string(data) == "null" {
		return nil, nil
	}
	kind, err := tagOf(data, "kind")
	if err != nil {
		return nil, err
	}
	switch kind {
	case EventLimitUnlimited:
		return UnlimitedEvents{}, nil
	case EventLimitAtMost:
		var body atMostBody
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, err
		}
		return AtMostEvents{Count: body.Count}, nil
	}
	return nil, fmt.Errorf("unknown event limit %q", kind)
}

// SkillGrant is `SkillGrantBody`. A nil Version is `latest`.
type SkillGrant struct {
	Name    string
	SkillID string
	Version *int64
}

// versionPin is `VersionPinBody`. A nil number is `latest`.
type versionPin struct {
	Type   string `json:"type"`
	Number *int64 `json:"number,omitempty"`
}

func pinOf(version *int64) versionPin {
	if version == nil {
		return versionPin{Type: "latest"}
	}
	return versionPin{Type: "pinned", Number: version}
}

func (p versionPin) version() (*int64, error) {
	switch p.Type {
	case "latest":
		if p.Number != nil {
			return nil, errors.New("a latest version pin names a number")
		}
		return nil, nil
	case "pinned":
		if p.Number == nil {
			return nil, errors.New("a pinned version pin names no number")
		}
		return p.Number, nil
	}
	return nil, fmt.Errorf("unknown version pin %q", p.Type)
}

type skillGrantJSON struct {
	Name    string     `json:"name"`
	SkillID string     `json:"skill_id"`
	Version versionPin `json:"version"`
}

func (g SkillGrant) MarshalJSON() ([]byte, error) {
	return json.Marshal(skillGrantJSON{Name: g.Name, SkillID: g.SkillID, Version: pinOf(g.Version)})
}

func (g *SkillGrant) UnmarshalJSON(data []byte) error {
	var raw skillGrantJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	version, err := raw.Version.version()
	if err != nil {
		return fmt.Errorf("skill grant %q: %w", raw.Name, err)
	}
	*g = SkillGrant{Name: raw.Name, SkillID: raw.SkillID, Version: version}
	return nil
}

// Sandbox network reaches, as `SandboxNetworkBody` tags them.
const (
	SandboxNetworkUnrestricted = "unrestricted"
	SandboxNetworkNone         = "none"
)

// SandboxNetworks are the tags of `SandboxNetworkBody`.
var SandboxNetworks = []string{SandboxNetworkUnrestricted, SandboxNetworkNone}

// SandboxGrant is `SandboxGrantBody`. Release names the platform image line
// the sandbox boots, the one environment the wire spells.
type SandboxGrant struct {
	Name          string
	Release       string
	Network       string
	DefaultPolicy string
	Tools         []ToolRule
}

type platformEnvironmentBody struct {
	Type    string `json:"type"`
	Release string `json:"release"`
}

type sandboxGrantJSON struct {
	Name          string                  `json:"name"`
	Environment   platformEnvironmentBody `json:"environment"`
	Network       typeTag                 `json:"network"`
	DefaultPolicy string                  `json:"default_policy"`
	Tools         []ToolRule              `json:"tools"`
}

func (g SandboxGrant) MarshalJSON() ([]byte, error) {
	network := g.Network
	if network == "" {
		network = SandboxNetworkUnrestricted
	}
	return json.Marshal(sandboxGrantJSON{
		Name:          g.Name,
		Environment:   platformEnvironmentBody{Type: "platform", Release: g.Release},
		Network:       typeTag{network},
		DefaultPolicy: g.DefaultPolicy,
		Tools:         orEmpty(g.Tools),
	})
}

func (g *SandboxGrant) UnmarshalJSON(data []byte) error {
	var raw sandboxGrantJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := oneOf("sandbox environment", raw.Environment.Type, "platform"); err != nil {
		return fmt.Errorf("sandbox grant %q: %w", raw.Name, err)
	}
	if err := oneOf("sandbox network", raw.Network.Type, SandboxNetworks...); err != nil {
		return fmt.Errorf("sandbox grant %q: %w", raw.Name, err)
	}
	*g = SandboxGrant{
		Name:          raw.Name,
		Release:       raw.Environment.Release,
		Network:       raw.Network.Type,
		DefaultPolicy: raw.DefaultPolicy,
		Tools:         raw.Tools,
	}
	return nil
}

// FunctionGrant is `FunctionGrantBody`. A nil TimeoutSecs takes the server's
// default; a nil Network is NoNetwork.
type FunctionGrant struct {
	Name            string
	Source          FunctionSource
	DefaultPolicy   string
	Tools           []ToolRule
	TimeoutSecs     *int64
	Network         FunctionNetwork
	HTTPCredentials []string
	ToolLoading     string
}

type functionGrantJSON struct {
	Name            string          `json:"name"`
	Source          json.RawMessage `json:"source"`
	DefaultPolicy   string          `json:"default_policy"`
	Tools           []ToolRule      `json:"tools"`
	TimeoutSecs     *int64          `json:"timeout_secs"`
	Network         json.RawMessage `json:"network"`
	HTTPCredentials []string        `json:"http_credentials"`
	ToolLoading     string          `json:"tool_loading,omitempty"`
}

func (g FunctionGrant) MarshalJSON() ([]byte, error) {
	body, err := g.body()
	if err != nil {
		return nil, err
	}
	return json.Marshal(body)
}

// published is the grant as a publish sends it: without a tool loading of
// `eager`.
func (g FunctionGrant) published() (functionGrantJSON, error) {
	body, err := g.body()
	if body.ToolLoading == ToolLoadingEager {
		body.ToolLoading = ""
	}
	return body, err
}

func (g FunctionGrant) body() (functionGrantJSON, error) {
	source, err := json.Marshal(g.Source)
	if err != nil {
		return functionGrantJSON{}, err
	}
	var reach FunctionNetwork = NoNetwork{}
	if g.Network != nil {
		reach = g.Network
	}
	network, err := json.Marshal(reach)
	if err != nil {
		return functionGrantJSON{}, err
	}
	return functionGrantJSON{
		Name:            g.Name,
		Source:          source,
		DefaultPolicy:   g.DefaultPolicy,
		Tools:           orEmpty(g.Tools),
		TimeoutSecs:     g.TimeoutSecs,
		Network:         network,
		HTTPCredentials: orEmpty(g.HTTPCredentials),
		ToolLoading:     g.ToolLoading,
	}, nil
}

func (g *FunctionGrant) UnmarshalJSON(data []byte) error {
	raw := functionGrantJSON{ToolLoading: ToolLoadingEager}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	source, err := decodeFunctionSource(raw.Source)
	if err != nil {
		return fmt.Errorf("function grant %q: %w", raw.Name, err)
	}
	network, err := decodeFunctionNetwork(raw.Network)
	if err != nil {
		return fmt.Errorf("function grant %q: %w", raw.Name, err)
	}
	if err := oneOf("tool loading", raw.ToolLoading, ToolLoadings...); err != nil {
		return fmt.Errorf("function grant %q: %w", raw.Name, err)
	}
	*g = FunctionGrant{
		Name:            raw.Name,
		Source:          source,
		DefaultPolicy:   raw.DefaultPolicy,
		Tools:           raw.Tools,
		TimeoutSecs:     raw.TimeoutSecs,
		Network:         network,
		HTTPCredentials: raw.HTTPCredentials,
		ToolLoading:     raw.ToolLoading,
	}
	return nil
}

// FunctionSource is `FunctionSourceBody`: where a granted package comes
// from. The two types below are its only forms.
type FunctionSource interface {
	json.Marshaler
	sealedFunctionSource()
}

// PlatformFunction is a package the deployment ships.
type PlatformFunction struct {
	Package string
}

// WorkspaceFunction is a package the workspace uploaded. A nil Version
// follows the latest version, resolved when each session is created.
type WorkspaceFunction struct {
	FunctionID string
	Version    *int64
}

func (PlatformFunction) sealedFunctionSource()  {}
func (WorkspaceFunction) sealedFunctionSource() {}

type platformFunctionBody struct {
	Type    string `json:"type"`
	Package string `json:"package"`
}

type workspaceFunctionBody struct {
	Type       string     `json:"type"`
	FunctionID string     `json:"function_id"`
	Version    versionPin `json:"version"`
}

func (s PlatformFunction) MarshalJSON() ([]byte, error) {
	return json.Marshal(platformFunctionBody{Type: "platform", Package: s.Package})
}

func (s WorkspaceFunction) MarshalJSON() ([]byte, error) {
	return json.Marshal(workspaceFunctionBody{Type: "workspace", FunctionID: s.FunctionID, Version: pinOf(s.Version)})
}

func decodeFunctionSource(data []byte) (FunctionSource, error) {
	kind, err := tagOf(data, "type")
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	switch kind {
	case "platform":
		var body platformFunctionBody
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, fmt.Errorf("source: %w", err)
		}
		return PlatformFunction{Package: body.Package}, nil
	case "workspace":
		var body workspaceFunctionBody
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, fmt.Errorf("source: %w", err)
		}
		version, err := body.Version.version()
		if err != nil {
			return nil, fmt.Errorf("source: %w", err)
		}
		return WorkspaceFunction{FunctionID: body.FunctionID, Version: version}, nil
	}
	return nil, fmt.Errorf("unknown function source %q", kind)
}

// FunctionNetwork is `FunctionNetworkBody`: where a package's HTTP requests
// may go. The three types below are its only forms.
type FunctionNetwork interface {
	json.Marshaler
	sealedFunctionNetwork()
}

type (
	// NoNetwork lets no request leave.
	NoNetwork struct{}
	// UnrestrictedNetwork reaches any public host.
	UnrestrictedNetwork struct{}
	// AllowlistNetwork reaches only the hosts a pattern admits.
	AllowlistNetwork struct {
		Hosts []string
	}
)

func (NoNetwork) sealedFunctionNetwork()           {}
func (UnrestrictedNetwork) sealedFunctionNetwork() {}
func (AllowlistNetwork) sealedFunctionNetwork()    {}

type allowlistBody struct {
	Type  string   `json:"type"`
	Hosts []string `json:"hosts"`
}

func (NoNetwork) MarshalJSON() ([]byte, error) {
	return json.Marshal(typeTag{"none"})
}

func (UnrestrictedNetwork) MarshalJSON() ([]byte, error) {
	return json.Marshal(typeTag{"unrestricted"})
}

func (n AllowlistNetwork) MarshalJSON() ([]byte, error) {
	return json.Marshal(allowlistBody{Type: "allowlist", Hosts: orEmpty(n.Hosts)})
}

func decodeFunctionNetwork(data []byte) (FunctionNetwork, error) {
	kind, err := tagOf(data, "type")
	if err != nil {
		return nil, fmt.Errorf("network: %w", err)
	}
	if kind == "allowlist" {
		var body allowlistBody
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, fmt.Errorf("network: %w", err)
		}
		return AllowlistNetwork{Hosts: body.Hosts}, nil
	}
	if err := json.Unmarshal(data, &typeTag{}); err != nil {
		return nil, fmt.Errorf("network: %w", err)
	}
	switch kind {
	case "none":
		return NoNetwork{}, nil
	case "unrestricted":
		return UnrestrictedNetwork{}, nil
	}
	return nil, fmt.Errorf("unknown function network %q", kind)
}

// Volume data roots, as `VolumeDataBody` tags them.
const (
	VolumeDataDisabled = "disabled"
	VolumeDataEnabled  = "enabled"
)

// VolumeData are the tags of `VolumeDataBody`.
var VolumeData = []string{VolumeDataDisabled, VolumeDataEnabled}

// VolumeConfig is `VolumeConfigBody`.
type VolumeConfig struct {
	Data string
}

type volumeConfigJSON struct {
	Data typeTag `json:"data"`
}

func (v VolumeConfig) MarshalJSON() ([]byte, error) {
	data := v.Data
	if data == "" {
		data = VolumeDataDisabled
	}
	return json.Marshal(volumeConfigJSON{Data: typeTag{data}})
}

func (v *VolumeConfig) UnmarshalJSON(data []byte) error {
	var raw volumeConfigJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := oneOf("volume data", raw.Data.Type, VolumeData...); err != nil {
		return err
	}
	*v = VolumeConfig{Data: raw.Data.Type}
	return nil
}

// Attachments is `AttachmentsConfigBody`: whether the agent's sessions carry
// files on their messages, by its tag.
type Attachments string

// The tags of `AttachmentsConfigBody`.
const (
	AttachmentsDisabled Attachments = "disabled"
	AttachmentsEnabled  Attachments = "enabled"
)

// AttachmentsSettings are the tags of `AttachmentsConfigBody`.
var AttachmentsSettings = []string{string(AttachmentsDisabled), string(AttachmentsEnabled)}

func (a Attachments) MarshalJSON() ([]byte, error) {
	if a == "" {
		a = AttachmentsDisabled
	}
	return json.Marshal(typeTag{string(a)})
}

func (a *Attachments) UnmarshalJSON(data []byte) error {
	var raw typeTag
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := oneOf("attachments setting", raw.Type, AttachmentsSettings...); err != nil {
		return err
	}
	*a = Attachments(raw.Type)
	return nil
}

// The tags of `stash`.
const (
	StashDisabled = "disabled"
	StashEnabled  = "enabled"
)

// Stash is `stash` enabled: a tool result larger than ThresholdBytes bytes is
// stashed.
type Stash struct {
	ThresholdBytes int64
}

// stashBody is `stash` as the wire tags it: a nil enabled is disabled, which
// a version left without the field reads as.
type stashBody struct {
	enabled *Stash
}

type enabledStashBody struct {
	Type           string `json:"type"`
	ThresholdBytes int64  `json:"threshold_bytes"`
}

func (s stashBody) MarshalJSON() ([]byte, error) {
	if s.enabled == nil {
		return json.Marshal(typeTag{StashDisabled})
	}
	return json.Marshal(enabledStashBody{Type: StashEnabled, ThresholdBytes: s.enabled.ThresholdBytes})
}

func (s *stashBody) UnmarshalJSON(data []byte) error {
	kind, err := tagOf(data, "type")
	if err != nil {
		return fmt.Errorf("stash: %w", err)
	}
	switch kind {
	case StashDisabled:
		*s = stashBody{}
		return nil
	case StashEnabled:
		var body enabledStashBody
		if err := json.Unmarshal(data, &body); err != nil {
			return fmt.Errorf("stash: %w", err)
		}
		*s = stashBody{&Stash{ThresholdBytes: body.ThresholdBytes}}
		return nil
	}
	return fmt.Errorf("unknown stash %q", kind)
}

// When an agent names its session, as `DisplayNameWhenBody` spells it.
const (
	DisplayNameNever          = "never"
	DisplayNameEmpty          = "empty"
	DisplayNameUntilUserEdits = "until_user_edits"
)

// DisplayNameWhens are the spellings of `DisplayNameWhenBody`.
var DisplayNameWhens = []string{DisplayNameNever, DisplayNameEmpty, DisplayNameUntilUserEdits}

// BuiltinGrants is `BuiltinGrantsBody`. A nil AskUser grants no forms, a nil
// Events no event subscriptions, and a nil Time no clock.
type BuiltinGrants struct {
	SessionDisplayName string
	AskUser            *AskUserGrant
	Events             *EventsGrant
	Time               *TimeGrant
}

// EventsGrant is `EventsGrantBody`: the agent may subscribe its session to
// the events its MCP servers offer, each under that server's event policy. It
// has no settings of its own.
type EventsGrant struct{}

type displayNameGrantJSON struct {
	When string `json:"when"`
}

type builtinGrantsJSON struct {
	SessionDisplayName displayNameGrantJSON `json:"session_display_name"`
	AskUser            *AskUserGrant        `json:"ask_user"`
	Events             *EventsGrant         `json:"events"`
	Time               *TimeGrant           `json:"time"`
}

func (b BuiltinGrants) body() builtinGrantsJSON {
	when := b.SessionDisplayName
	if when == "" {
		when = DisplayNameNever
	}
	return builtinGrantsJSON{
		SessionDisplayName: displayNameGrantJSON{When: when},
		AskUser:            b.AskUser,
		Events:             b.Events,
		Time:               b.Time,
	}
}

// MarshalJSON writes the grants in full, as a version answers them: no
// events grant and no clock are null.
func (b BuiltinGrants) MarshalJSON() ([]byte, error) {
	return json.Marshal(b.body())
}

// publishedBuiltin is BuiltinGrants as a publish sends them: without the
// events grant or the clock where there is none.
type publishedBuiltin BuiltinGrants

func (b publishedBuiltin) MarshalJSON() ([]byte, error) {
	body := BuiltinGrants(b).body()
	var clock *publishedEventPolicy
	if b.Time != nil {
		published, err := b.Time.published()
		if err != nil {
			return nil, err
		}
		clock = &published
	}
	return json.Marshal(struct {
		SessionDisplayName displayNameGrantJSON  `json:"session_display_name"`
		AskUser            *AskUserGrant         `json:"ask_user"`
		Events             *EventsGrant          `json:"events,omitempty"`
		Time               *publishedEventPolicy `json:"time,omitempty"`
	}{body.SessionDisplayName, body.AskUser, body.Events, clock})
}

func (b *BuiltinGrants) UnmarshalJSON(data []byte) error {
	var raw builtinGrantsJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := oneOf("session display name setting", raw.SessionDisplayName.When, DisplayNameWhens...); err != nil {
		return err
	}
	*b = BuiltinGrants{
		SessionDisplayName: raw.SessionDisplayName.When,
		AskUser:            raw.AskUser,
		Events:             raw.Events,
		Time:               raw.Time,
	}
	return nil
}

// TimeGrant is `TimeGrantBody`: the agent reads the current time through
// `builtin:time`. Where it also holds the events grant, the clock's events
// -- `after`, `at` and `cron` -- set timers, under the event policy here,
// read the way an MCP grant's is.
type TimeGrant struct {
	DefaultEventPolicy string
	DefaultMaxEvents   EventLimit
	Events             []EventRule
}

type eventPolicyJSON struct {
	DefaultEventPolicy string          `json:"default_event_policy"`
	DefaultMaxEvents   json.RawMessage `json:"default_max_events"`
	Events             []EventRule     `json:"events"`
}

// MarshalJSON writes the grant in full, as a version answers it: the
// default event policy spelled out, no default limit null, and no event rule
// an empty list.
func (g TimeGrant) MarshalJSON() ([]byte, error) {
	limit, err := limitJSON(g.DefaultMaxEvents)
	if err != nil {
		return nil, err
	}
	policy := g.DefaultEventPolicy
	if policy == "" {
		policy = PolicyDeny
	}
	return json.Marshal(eventPolicyJSON{DefaultEventPolicy: policy, DefaultMaxEvents: limit, Events: orEmpty(g.Events)})
}

func (g *TimeGrant) UnmarshalJSON(data []byte) error {
	var raw eventPolicyJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	limit, err := decodeOptionalLimit(raw.DefaultMaxEvents)
	if err != nil {
		return fmt.Errorf("time default_max_events: %w", err)
	}
	*g = TimeGrant{DefaultEventPolicy: raw.DefaultEventPolicy, DefaultMaxEvents: limit, Events: raw.Events}
	return nil
}

// publishedEventPolicy is an event policy as a publish sends it: without a
// default of `deny`, its absent limit, or an empty list of rules.
type publishedEventPolicy struct {
	DefaultEventPolicy string          `json:"default_event_policy,omitempty"`
	DefaultMaxEvents   json.RawMessage `json:"default_max_events,omitempty"`
	Events             []EventRule     `json:"events,omitempty"`
}

func (g TimeGrant) published() (publishedEventPolicy, error) {
	written := publishedEventPolicy{DefaultEventPolicy: g.DefaultEventPolicy, Events: g.Events}
	if written.DefaultEventPolicy == PolicyDeny {
		written.DefaultEventPolicy = ""
	}
	if g.DefaultMaxEvents != nil {
		limit, err := json.Marshal(g.DefaultMaxEvents)
		if err != nil {
			return publishedEventPolicy{}, err
		}
		written.DefaultMaxEvents = limit
	}
	return written, nil
}

// AskUserGrant is `AskUserGrantBody`: the widgets an agent's forms may use.
type AskUserGrant struct {
	Widgets []Widget
}

type askUserGrantJSON struct {
	Widgets []json.RawMessage `json:"widgets"`
}

func (g AskUserGrant) MarshalJSON() ([]byte, error) {
	widgets := make([]json.RawMessage, len(g.Widgets))
	for i, widget := range g.Widgets {
		encoded, err := json.Marshal(widget)
		if err != nil {
			return nil, err
		}
		widgets[i] = encoded
	}
	return json.Marshal(askUserGrantJSON{Widgets: widgets})
}

func (g *AskUserGrant) UnmarshalJSON(data []byte) error {
	var raw askUserGrantJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	widgets := make([]Widget, len(raw.Widgets))
	for i, encoded := range raw.Widgets {
		widget, err := decodeWidget(encoded)
		if err != nil {
			return fmt.Errorf("ask_user widget %d: %w", i, err)
		}
		widgets[i] = widget
	}
	*g = AskUserGrant{Widgets: widgets}
	return nil
}

// Widget is `WidgetGrantBody`: one widget a form may use. The four types
// below are its only forms.
type Widget interface {
	json.Marshaler
	sealedWidget()
}

type (
	// SelectWidget is a pick among options the agent writes.
	SelectWidget struct{}
	// TextWidget is free text.
	TextWidget struct{}
	// ConfirmWidget is yes or no.
	ConfirmWidget struct{}
	// CustomWidget is one the app's own clients draw from its ID. Props and
	// Answer are JSON Schemas, held as compact JSON with sorted keys so equal
	// schemas compare equal.
	CustomWidget struct {
		ID          string
		Description string
		Props       string
		Answer      string
	}
)

func (SelectWidget) sealedWidget()  {}
func (TextWidget) sealedWidget()    {}
func (ConfirmWidget) sealedWidget() {}
func (CustomWidget) sealedWidget()  {}

type customWidgetBody struct {
	Type        string          `json:"type"`
	ID          string          `json:"id"`
	Description string          `json:"description"`
	Props       json.RawMessage `json:"props"`
	Answer      json.RawMessage `json:"answer"`
}

func (SelectWidget) MarshalJSON() ([]byte, error)  { return json.Marshal(typeTag{"select"}) }
func (TextWidget) MarshalJSON() ([]byte, error)    { return json.Marshal(typeTag{"text"}) }
func (ConfirmWidget) MarshalJSON() ([]byte, error) { return json.Marshal(typeTag{"confirm"}) }

func (w CustomWidget) MarshalJSON() ([]byte, error) {
	if !json.Valid([]byte(w.Props)) || !json.Valid([]byte(w.Answer)) {
		return nil, fmt.Errorf("custom widget %q: props and answer must be JSON", w.ID)
	}
	return json.Marshal(customWidgetBody{
		Type:        "custom",
		ID:          w.ID,
		Description: w.Description,
		Props:       json.RawMessage(w.Props),
		Answer:      json.RawMessage(w.Answer),
	})
}

func decodeWidget(data []byte) (Widget, error) {
	kind, err := tagOf(data, "type")
	if err != nil {
		return nil, err
	}
	if kind == "custom" {
		var body customWidgetBody
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, err
		}
		return canonicalWidget(CustomWidget{
			ID:          body.ID,
			Description: body.Description,
			Props:       string(body.Props),
			Answer:      string(body.Answer),
		}), nil
	}
	if err := json.Unmarshal(data, &typeTag{}); err != nil {
		return nil, err
	}
	switch kind {
	case "select":
		return SelectWidget{}, nil
	case "text":
		return TextWidget{}, nil
	case "confirm":
		return ConfirmWidget{}, nil
	}
	return nil, fmt.Errorf("unknown widget %q", kind)
}

// canonicalWidget respells a custom widget's schemas compactly with sorted
// keys. A schema that does not parse is left as written, for the server to
// refuse.
func canonicalWidget(widget Widget) Widget {
	custom, ok := widget.(CustomWidget)
	if !ok {
		return widget
	}
	custom.Props = CanonicalJSON(custom.Props)
	custom.Answer = CanonicalJSON(custom.Answer)
	return custom
}

// CanonicalJSON respells a JSON document compactly with sorted object keys,
// or returns it unchanged when it does not parse.
func CanonicalJSON(document string) string {
	var value any
	decoder := json.NewDecoder(bytes.NewReader([]byte(document)))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return document
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return document
	}
	return string(encoded)
}
