package provider

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/subako-ai/terraform-provider-subako/internal/client"
)

// fakeAPI is an in-memory stand-in for the subset of `/v1` the provider
// calls, keeping the wire shapes the server's `/openapi.json` documents.
type fakeAPI struct {
	mu sync.Mutex

	// bearer is the one token the server takes.
	bearer      string
	workspaceID string
	agents      map[string]*fakeAgent
	skills      map[string]*fakeSkill
	functions   map[string]*fakeFunction
	// oauthClients holds each OAuth client as the server answers it, and
	// oauthSecrets every token endpoint auth sent for one, in order.
	oauthClients map[string]map[string]any
	oauthSecrets map[string][]map[string]any
	vaults       map[string]*fakeVault
	// federationRules holds each rule as the server answers it; a disabled
	// one stays, with its disabled_at set.
	federationRules map[string]map[string]any
	providers       map[string]*fakeProvider
	// apiKeys records the model provider key each provider holds, by
	// provider id.
	apiKeys map[string]string
	// keyRotations counts the updates that carried a key, by provider id.
	keyRotations map[string]int
	// authUpdates counts the updates that carried any auth, by provider id.
	authUpdates map[string]int
	// refuseProviderUpdates makes every model provider update answer 500,
	// for a test that needs one to fail.
	refuseProviderUpdates bool
	// secrets records every credential payload sent, by credential id.
	secrets map[string]map[string]any
	// securityPuts counts every allowlist replacement.
	securityPuts int
	// laterConfigFields are agent config fields this provider has no type
	// for, each with the default the server reads it as: the server a
	// provider meets once the API has grown.
	laterConfigFields map[string]any
	// withoutEventSettings makes the server one whose agent config names no
	// event setting, no clock, no tool loading and no mid-conversation tools:
	// it refuses a publish naming one and answers none.
	withoutEventSettings bool
}

type fakeAgent struct {
	Agent    map[string]any
	Versions []map[string]any
	Origins  []string
}

type fakeSkill struct {
	ID          string
	DisplayName string
	Versions    []map[string]any
}

type fakeFunction struct {
	ID          string
	DisplayName string
	Versions    []map[string]any
}

type fakeVault struct {
	Vault       map[string]any
	Credentials []map[string]any
}

type fakeProvider struct {
	Body map[string]any
}

func newFakeAPI(t *testing.T) (*fakeAPI, *httptest.Server) {
	t.Helper()
	api := &fakeAPI{
		bearer:          "sbk_ak_test",
		workspaceID:     newID(),
		agents:          map[string]*fakeAgent{},
		skills:          map[string]*fakeSkill{},
		functions:       map[string]*fakeFunction{},
		oauthClients:    map[string]map[string]any{},
		oauthSecrets:    map[string][]map[string]any{},
		vaults:          map[string]*fakeVault{},
		federationRules: map[string]map[string]any{},
		providers:       map[string]*fakeProvider{},
		apiKeys:         map[string]string{},
		keyRotations:    map[string]int{},
		authUpdates:     map[string]int{},
		secrets:         map[string]map[string]any{},
	}
	api.providers[platformProviderID] = &fakeProvider{Body: map[string]any{
		"type": "platform", "id": platformProviderID, "format": "anthropic",
		"display_name": "Anthropic", "description": "", "created_at": "2026-01-01T00:00:00Z",
		"models": []any{map[string]any{"model": "claude-sonnet-5", "display_name": "Sonnet", "description": ""}},
	}}
	server := httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(server.Close)
	return api, server
}

// platformProviderID is the platform provider these tests point agents at.
// Every id the server answers with is a UUID in its canonical spelling, and
// the provider takes no other.
const platformProviderID = "01a07f90-238c-7de3-b55e-6fe53de063cf"

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type route struct {
	method  string
	pattern *regexp.Regexp
	handle  func(a *fakeAPI, r *http.Request, args []string) (int, any)
}

func on(method, pattern string, handle func(a *fakeAPI, r *http.Request, args []string) (int, any)) route {
	return route{method: method, pattern: regexp.MustCompile("^" + pattern + "$"), handle: handle}
}

const seg = `([^/]+)`

var routes = []route{
	on("GET", "/v1/workspaces/"+seg, (*fakeAPI).getWorkspace),
	on("POST", "/v1/agents", (*fakeAPI).createAgent),
	on("GET", "/v1/agents/"+seg, (*fakeAPI).getAgent),
	on("PATCH", "/v1/agents/"+seg, (*fakeAPI).renameAgent),
	on("DELETE", "/v1/agents/"+seg, (*fakeAPI).deleteAgent),
	on("GET", "/v1/agents/"+seg+"/security", (*fakeAPI).getSecurity),
	on("PUT", "/v1/agents/"+seg+"/security", (*fakeAPI).putSecurity),
	on("POST", "/v1/agents/"+seg+"/versions", (*fakeAPI).publish),
	on("GET", "/v1/agents/"+seg+"/versions", (*fakeAPI).listAgentVersions),
	on("POST", "/v1/skills", (*fakeAPI).createSkill),
	on("GET", "/v1/skills/"+seg, (*fakeAPI).getSkill),
	on("PATCH", "/v1/skills/"+seg, (*fakeAPI).renameSkill),
	on("DELETE", "/v1/skills/"+seg, (*fakeAPI).deleteSkill),
	on("POST", "/v1/skills/"+seg+"/versions", (*fakeAPI).pushSkill),
	on("GET", "/v1/skills/"+seg+"/versions", (*fakeAPI).listSkillVersions),
	on("POST", "/v1/functions", (*fakeAPI).createFunction),
	on("GET", "/v1/functions/"+seg, (*fakeAPI).getFunction),
	on("PATCH", "/v1/functions/"+seg, (*fakeAPI).renameFunction),
	on("DELETE", "/v1/functions/"+seg, (*fakeAPI).deleteFunction),
	on("POST", "/v1/functions/"+seg+"/versions", (*fakeAPI).pushFunction),
	on("GET", "/v1/functions/"+seg+"/versions", (*fakeAPI).listFunctionVersions),
	on("POST", "/v1/oauth-clients", (*fakeAPI).createOAuthClient),
	on("GET", "/v1/oauth-clients/"+seg, (*fakeAPI).getOAuthClient),
	on("PATCH", "/v1/oauth-clients/"+seg, (*fakeAPI).updateOAuthClient),
	on("DELETE", "/v1/oauth-clients/"+seg, (*fakeAPI).deleteOAuthClient),
	on("POST", "/v1/vaults", (*fakeAPI).createVault),
	on("GET", "/v1/vaults/"+seg, (*fakeAPI).getVault),
	on("PATCH", "/v1/vaults/"+seg, (*fakeAPI).updateVault),
	on("DELETE", "/v1/vaults/"+seg, (*fakeAPI).deleteVault),
	on("POST", "/v1/vaults/"+seg+"/credentials", (*fakeAPI).addCredential),
	on("GET", "/v1/vaults/"+seg+"/credentials", (*fakeAPI).listCredentials),
	on("DELETE", "/v1/vaults/"+seg+"/credentials/"+seg, (*fakeAPI).deleteCredential),
	on("POST", "/v1/model-providers", (*fakeAPI).createProvider),
	on("GET", "/v1/model-providers", (*fakeAPI).listProviders),
	on("GET", "/v1/model-providers/"+seg, (*fakeAPI).getProvider),
	on("PATCH", "/v1/model-providers/"+seg, (*fakeAPI).updateProvider),
	on("DELETE", "/v1/model-providers/"+seg, (*fakeAPI).deleteProvider),
	on("GET", "/v1/workload-identity", (*fakeAPI).getWorkloadIdentity),
	on("POST", "/v1/federation-rules", (*fakeAPI).createFederationRule),
	on("GET", "/v1/federation-rules/"+seg, (*fakeAPI).getFederationRule),
	on("DELETE", "/v1/federation-rules/"+seg, (*fakeAPI).disableFederationRule),
}

func errBody(code, message string) map[string]any {
	return map[string]any{"error": map[string]any{"code": code, "message": message}}
}

var notFound = errBody("not_found", "not found")

func (a *fakeAPI) serve(w http.ResponseWriter, req *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if req.Header.Get("Authorization") != "Bearer "+a.bearer {
		writeJSON(w, http.StatusUnauthorized, errBody("unauthorized", "bad token"))
		return
	}
	// As `WorkspaceScoped` does: a header is welcome on every route, and only
	// one naming another workspace is refused.
	if named := req.Header.Get("Kikuvi-Workspace"); named != "" && named != a.workspaceID {
		writeJSON(w, http.StatusForbidden, errBody("forbidden", "Kikuvi-Workspace names another workspace"))
		return
	}
	// Every public POST takes a key, and the provider sends one on each.
	if req.Method == http.MethodPost && req.Header.Get("Idempotency-Key") == "" {
		writeJSON(w, http.StatusBadRequest, errBody("invalid_request", "Idempotency-Key header is required"))
		return
	}
	for _, rt := range routes {
		if rt.method != req.Method {
			continue
		}
		m := rt.pattern.FindStringSubmatch(req.URL.Path)
		if m == nil {
			continue
		}
		status, body := rt.handle(a, req, m[1:])
		writeJSON(w, status, body)
		return
	}
	writeJSON(w, http.StatusNotFound, errBody("not_found", "no route "+req.Method+" "+req.URL.Path))
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	if body == nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func decode(r *http.Request) map[string]any {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	return body
}

// page answers the newest-first single-item page the provider asks for, or
// every item for a full walk.
func page(r *http.Request, items []map[string]any) map[string]any {
	out := append([]map[string]any(nil), items...)
	if r.URL.Query().Get("order") == "desc" {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	if r.URL.Query().Get("limit") == "1" && len(out) > 1 {
		out = out[:1]
	}
	return map[string]any{"items": out, "next_cursor": nil}
}

func (a *fakeAPI) getWorkspace(_ *http.Request, args []string) (int, any) {
	if args[0] != a.workspaceID {
		return 404, notFound
	}
	return 200, map[string]any{"id": a.workspaceID, "organization_id": "org", "name": "acme", "created_at": "2026-01-01T00:00:00Z"}
}

func (a *fakeAPI) createAgent(r *http.Request, _ []string) (int, any) {
	body := decode(r)
	agentID := newID()
	a.agents[agentID] = &fakeAgent{
		Agent:   map[string]any{"id": agentID, "workspace_id": a.workspaceID, "name": body["name"], "created_at": "2026-01-01T00:00:00Z"},
		Origins: []string{},
	}
	return 201, a.agents[agentID].Agent
}

func (a *fakeAPI) getAgent(_ *http.Request, args []string) (int, any) {
	agent, ok := a.agents[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, agent.Agent
}

func (a *fakeAPI) renameAgent(r *http.Request, args []string) (int, any) {
	agent, ok := a.agents[args[0]]
	if !ok {
		return 404, notFound
	}
	agent.Agent["name"] = decode(r)["name"]
	return 200, agent.Agent
}

func (a *fakeAPI) deleteAgent(_ *http.Request, args []string) (int, any) {
	if _, ok := a.agents[args[0]]; !ok {
		return 404, notFound
	}
	delete(a.agents, args[0])
	return 204, nil
}

func (a *fakeAPI) getSecurity(_ *http.Request, args []string) (int, any) {
	agent, ok := a.agents[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, map[string]any{"allowed_origins": agent.Origins}
}

func (a *fakeAPI) putSecurity(r *http.Request, args []string) (int, any) {
	agent, ok := a.agents[args[0]]
	if !ok {
		return 404, notFound
	}
	var body struct {
		AllowedOrigins []string `json:"allowed_origins"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	a.securityPuts++
	agent.Origins = append([]string{}, body.AllowedOrigins...)
	return 200, map[string]any{"allowed_origins": agent.Origins}
}

// publishedConfig reads a publish body as the server does: a field the
// config does not name is refused, and the version answers every field, one
// left out at the default the server reads it as. A server withoutEvents
// names no event setting, no clock, no tool loading, and no mid-conversation
// tools.
func publishedConfig(body map[string]any, later map[string]any, withoutEvents bool) (map[string]any, error) {
	config := map[string]any{}
	for k, v := range body {
		if k != "model_provider_id" {
			config[k] = v
		}
	}
	fields := map[string]any{
		"system_prompt": nil, "model": required, "mcp": []any{}, "skills": []any{},
		"sandboxes": []any{}, "functions": []any{},
		"volume":      map[string]any{"data": map[string]any{"type": "disabled"}},
		"attachments": map[string]any{"type": "disabled"},
		"stash":       map[string]any{"type": "disabled"},
		"builtin":     map[string]any{"session_display_name": map[string]any{"when": "never"}, "ask_user": nil},
	}
	builtin := map[string]any{"session_display_name": map[string]any{"when": "never"}, "ask_user": nil}
	mcp := map[string]any{"name": required, "url": required, "default_policy": required, "tools": []any{}}
	functions := map[string]any{"name": required, "source": required, "default_policy": required, "tools": []any{},
		"timeout_secs": nil, "network": map[string]any{"type": "none"}, "http_credentials": []any{}}
	if !withoutEvents {
		fields["builtin"].(map[string]any)["events"] = nil
		fields["builtin"].(map[string]any)["time"] = nil
		builtin["events"], builtin["time"] = nil, nil
		mcp["default_event_policy"], mcp["default_max_events"], mcp["events"] = "deny", nil, []any{}
		mcp["tool_loading"] = "eager"
		functions["tool_loading"] = "eager"
	}
	for name, def := range later {
		fields[name] = def
	}
	if err := fill(config, ".", fields); err != nil {
		return nil, err
	}
	model, _ := config["model"].(map[string]any)
	if !isWellFormedAnthropicModel(model) {
		return nil, fmt.Errorf("model: not an anthropic model the server takes")
	}
	modelFields := map[string]any{
		"format": required, "model": required, "max_tokens": required, "context_window": required,
		"image_input": "supported",
	}
	if !withoutEvents {
		modelFields["mid_conversation_tools"] = "unsupported"
	}
	switch model["format"] {
	case client.FormatAnthropic:
		modelFields["thinking"], modelFields["effort"] = nil, nil
	case client.FormatOpenAIResponses:
		modelFields["reasoning_effort"] = nil
	default:
		return nil, fmt.Errorf("model: unknown format %v", model["format"])
	}
	if err := fill(model, "model", modelFields); err != nil {
		return nil, err
	}
	grants := map[string]map[string]any{
		"mcp":    mcp,
		"skills": {"name": required, "skill_id": required, "version": required},
		"sandboxes": {"name": required, "environment": required, "network": map[string]any{"type": "unrestricted"},
			"default_policy": required, "tools": []any{}},
		"functions": functions,
	}
	for key, fields := range grants {
		list, ok := config[key].([]any)
		if !ok {
			return nil, fmt.Errorf("%s: not a list", key)
		}
		for i, grant := range list {
			object, _ := grant.(map[string]any)
			if err := fill(object, fmt.Sprintf("%s[%d]", key, i), fields); err != nil {
				return nil, err
			}
		}
	}
	if err := fill(config["volume"].(map[string]any), "volume", map[string]any{
		"data": map[string]any{"type": "disabled"},
	}); err != nil {
		return nil, err
	}
	if err := fill(config["builtin"].(map[string]any), "builtin", builtin); err != nil {
		return nil, err
	}
	stash, _ := config["stash"].(map[string]any)
	switch stash["type"] {
	case "disabled":
		if err := fill(stash, "stash", map[string]any{"type": required}); err != nil {
			return nil, err
		}
	case "enabled":
		if err := fill(stash, "stash", map[string]any{"type": required, "threshold_bytes": required}); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("stash: unknown type %v", stash["type"])
	}
	if clock, ok := config["builtin"].(map[string]any)["time"].(map[string]any); ok {
		if err := fill(clock, "builtin.time", map[string]any{
			"default_event_policy": "deny", "default_max_events": nil, "events": []any{},
		}); err != nil {
			return nil, err
		}
	}
	return config, nil
}

// required marks a field fill refuses to leave out.
var required = &struct{}{}

// fill gives object each field it leaves out its default, and refuses a
// field fields does not name or a required one left out.
func fill(object map[string]any, at string, fields map[string]any) error {
	if object == nil {
		return fmt.Errorf("%s: not an object", at)
	}
	for key := range object {
		if _, ok := fields[key]; !ok {
			return fmt.Errorf("%s: unknown field `%s`", at, key)
		}
	}
	for key, def := range fields {
		if _, ok := object[key]; ok {
			continue
		}
		if def == required {
			return fmt.Errorf("%s: missing field `%s`", at, key)
		}
		object[key] = def
	}
	return nil
}

// isWellFormedAnthropicModel refuses an anthropic model the live API refuses: one without context_window, or whose thinking has no AnthropicThinkingBody tag.
func isWellFormedAnthropicModel(model map[string]any) bool {
	if model["format"] != client.FormatAnthropic {
		return true
	}
	if _, ok := model["context_window"].(float64); !ok {
		return false
	}
	if thinking, ok := model["thinking"].(map[string]any); ok {
		switch thinking["type"] {
		case "adaptive", "disabled", "between_tools", "enabled":
		default:
			return false
		}
	}
	return true
}

func (a *fakeAPI) publish(r *http.Request, args []string) (int, any) {
	agent, ok := a.agents[args[0]]
	if !ok {
		return 404, notFound
	}
	body := decode(r)
	config, err := publishedConfig(body, a.laterConfigFields, a.withoutEventSettings)
	if err != nil {
		return 400, errBody("invalid_request", "malformed request body: "+err.Error())
	}
	version := map[string]any{
		"id":                newID(),
		"agent_id":          args[0],
		"version":           len(agent.Versions) + 1,
		"model_provider_id": body["model_provider_id"],
		"config":            config,
		"created_at":        "2026-01-01T00:00:00Z",
	}
	agent.Versions = append(agent.Versions, version)
	return 201, version
}

func (a *fakeAPI) listAgentVersions(r *http.Request, args []string) (int, any) {
	agent, ok := a.agents[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, page(r, agent.Versions)
}

var frontmatterName = regexp.MustCompile(`(?m)^name:\s*(\S+)\s*$`)

// unpack reads an upload the way the server does: every file, its digest,
// and the frontmatter name SKILL.md declares.
func unpack(body []byte) (manifest []any, name string, err error) {
	gz, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	tr := tar.NewReader(gz)
	type file struct {
		path   string
		size   int
		digest string
	}
	var files []file
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", err
		}
		content, _ := io.ReadAll(tr)
		sum := sha256.Sum256(content)
		files = append(files, file{path: h.Name, size: len(content), digest: hex.EncodeToString(sum[:])})
		if h.Name == "SKILL.md" {
			if m := frontmatterName.FindSubmatch(content); m != nil {
				name = string(m[1])
			}
		}
	}
	if name == "" {
		return nil, "", fmt.Errorf("no frontmatter name")
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	for _, f := range files {
		manifest = append(manifest, map[string]any{"path": f.path, "size": f.size, "sha256": f.digest})
	}
	return manifest, name, nil
}

func (a *fakeAPI) pushVersion(skill *fakeSkill, r *http.Request) (int, any) {
	if r.Header.Get("Content-Type") != "application/gzip" {
		return 400, errBody("invalid_request", "not gzip")
	}
	body, _ := io.ReadAll(r.Body)
	manifest, name, err := unpack(body)
	if err != nil {
		return 400, errBody("invalid_request", err.Error())
	}
	version := map[string]any{
		"id":           newID(),
		"skill_id":     skill.ID,
		"version":      len(skill.Versions) + 1,
		"frontmatter":  map[string]any{"name": name, "description": "d"},
		"manifest":     manifest,
		"bundle_bytes": len(body),
	}
	skill.Versions = append(skill.Versions, version)
	return 201, version
}

func (a *fakeAPI) createSkill(r *http.Request, _ []string) (int, any) {
	skill := &fakeSkill{ID: newID()}
	status, body := a.pushVersion(skill, r)
	if status == 201 {
		a.skills[skill.ID] = skill
	}
	return status, body
}

func (a *fakeAPI) pushSkill(r *http.Request, args []string) (int, any) {
	skill, ok := a.skills[args[0]]
	if !ok {
		return 404, notFound
	}
	return a.pushVersion(skill, r)
}

func (s *fakeSkill) body() map[string]any {
	latest := s.Versions[len(s.Versions)-1]
	return map[string]any{
		"id":             s.ID,
		"display_name":   s.DisplayName,
		"name":           latest["frontmatter"].(map[string]any)["name"],
		"latest_version": latest["version"],
	}
}

func (a *fakeAPI) getSkill(_ *http.Request, args []string) (int, any) {
	skill, ok := a.skills[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, skill.body()
}

func (a *fakeAPI) renameSkill(r *http.Request, args []string) (int, any) {
	skill, ok := a.skills[args[0]]
	if !ok {
		return 404, notFound
	}
	skill.DisplayName, _ = decode(r)["display_name"].(string)
	return 200, skill.body()
}

// granted reports whether any agent version names id, a skill or function
// package the server refuses to delete under.
func (a *fakeAPI) granted(skillID string) bool {
	for _, agent := range a.agents {
		for _, v := range agent.Versions {
			encoded, _ := json.Marshal(v["config"])
			if strings.Contains(string(encoded), skillID) {
				return true
			}
		}
	}
	return false
}

func (a *fakeAPI) deleteSkill(_ *http.Request, args []string) (int, any) {
	if _, ok := a.skills[args[0]]; !ok {
		return 404, notFound
	}
	if a.granted(args[0]) {
		return 409, errBody("conflict", "skill is still granted")
	}
	delete(a.skills, args[0])
	return 204, nil
}

func (a *fakeAPI) listSkillVersions(r *http.Request, args []string) (int, any) {
	skill, ok := a.skills[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, page(r, skill.Versions)
}

// unpackFunction reads a function bundle the way the server does: the
// manifest's name and description, the module's digest, and each asset's
// path under `assets/`, size, and digest.
func unpackFunction(body []byte) (manifest map[string]any, module string, assets []any, err error) {
	gz, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, "", nil, err
	}
	tr := tar.NewReader(gz)
	var files []map[string]any
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", nil, err
		}
		content, _ := io.ReadAll(tr)
		sum := sha256.Sum256(content)
		digest := hex.EncodeToString(sum[:])
		switch {
		case h.Name == "subako-package.json":
			var stated struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			}
			if err := json.Unmarshal(content, &stated); err != nil {
				return nil, "", nil, err
			}
			manifest = map[string]any{"name": stated.Name, "description": stated.Description, "functions": []any{}}
		case h.Name == "module.wasm":
			module = digest
		case strings.HasPrefix(h.Name, "assets/"):
			files = append(files, map[string]any{"path": strings.TrimPrefix(h.Name, "assets/"), "size": len(content), "sha256": digest})
		default:
			return nil, "", nil, fmt.Errorf("bundle entry %s is not allowed", h.Name)
		}
	}
	if manifest == nil || module == "" {
		return nil, "", nil, fmt.Errorf("bundle is missing subako-package.json or module.wasm")
	}
	sort.Slice(files, func(i, j int) bool { return files[i]["path"].(string) < files[j]["path"].(string) })
	for _, f := range files {
		assets = append(assets, f)
	}
	return manifest, module, assets, nil
}

func (a *fakeAPI) pushFunctionVersion(function *fakeFunction, r *http.Request) (int, any) {
	if r.Header.Get("Content-Type") != "application/gzip" {
		return 400, errBody("invalid_request", "not gzip")
	}
	body, _ := io.ReadAll(r.Body)
	manifest, module, files, err := unpackFunction(body)
	if err != nil {
		return 400, errBody("invalid_request", err.Error())
	}
	var assets any
	if len(files) > 0 {
		assets = map[string]any{"sha256": "archive", "bytes": 1, "files": files}
	}
	version := map[string]any{
		"id":            newID(),
		"function_id":   function.ID,
		"version":       len(function.Versions) + 1,
		"manifest":      manifest,
		"module_sha256": module,
		"module_bytes":  1,
		"assets":        assets,
		"created_at":    "2026-01-01T00:00:00Z",
	}
	function.Versions = append(function.Versions, version)
	return 201, version
}

func (a *fakeAPI) createFunction(r *http.Request, _ []string) (int, any) {
	function := &fakeFunction{ID: newID()}
	status, body := a.pushFunctionVersion(function, r)
	if status == 201 {
		a.functions[function.ID] = function
	}
	return status, body
}

func (a *fakeAPI) pushFunction(r *http.Request, args []string) (int, any) {
	function, ok := a.functions[args[0]]
	if !ok {
		return 404, notFound
	}
	return a.pushFunctionVersion(function, r)
}

func (f *fakeFunction) body() map[string]any {
	latest := f.Versions[len(f.Versions)-1]
	name := latest["manifest"].(map[string]any)["name"]
	displayName := f.DisplayName
	if displayName == "" {
		displayName = name.(string)
	}
	return map[string]any{
		"id":             f.ID,
		"display_name":   displayName,
		"name":           name,
		"description":    latest["manifest"].(map[string]any)["description"],
		"latest_version": latest["version"],
		"created_at":     "2026-01-01T00:00:00Z",
		"updated_at":     "2026-01-01T00:00:00Z",
	}
}

func (a *fakeAPI) getFunction(_ *http.Request, args []string) (int, any) {
	function, ok := a.functions[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, function.body()
}

func (a *fakeAPI) renameFunction(r *http.Request, args []string) (int, any) {
	function, ok := a.functions[args[0]]
	if !ok {
		return 404, notFound
	}
	function.DisplayName, _ = decode(r)["display_name"].(string)
	return 200, function.body()
}

func (a *fakeAPI) deleteFunction(_ *http.Request, args []string) (int, any) {
	if _, ok := a.functions[args[0]]; !ok {
		return 404, notFound
	}
	if a.granted(args[0]) {
		return 409, errBody("conflict", "a published agent version still grants this package")
	}
	delete(a.functions, args[0])
	return 204, nil
}

func (a *fakeAPI) listFunctionVersions(r *http.Request, args []string) (int, any) {
	function, ok := a.functions[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, page(r, function.Versions)
}

// normalizedEndpoint spells a URL as the server stores one: a lowercase
// host, and `/` for an empty path.
func normalizedEndpoint(raw any) (string, bool) {
	text, _ := raw.(string)
	u, err := url.Parse(text)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Fragment != "" {
		return "", false
	}
	u.Host = strings.ToLower(u.Host)
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), true
}

// tokenEndpointAuth reads a `TokenEndpointAuthBody` as the server does,
// answering the method it names.
func tokenEndpointAuth(raw any) (string, bool) {
	auth, _ := raw.(map[string]any)
	switch auth["method"] {
	case "none":
		return "none", len(auth) == 1
	case "client_secret_post", "client_secret_basic":
		secret, _ := auth["client_secret"].(string)
		return auth["method"].(string), secret != "" && len(auth) == 2
	}
	return "", false
}

func (a *fakeAPI) createOAuthClient(r *http.Request, _ []string) (int, any) {
	body := decode(r)
	authorization, okA := normalizedEndpoint(body["authorization_endpoint"])
	token, okT := normalizedEndpoint(body["token_endpoint"])
	method, okM := tokenEndpointAuth(body["token_endpoint_auth"])
	if !okA || !okT || !okM {
		return 400, errBody("invalid_request", "malformed request body")
	}
	id := newID()
	a.oauthClients[id] = map[string]any{
		"id": id, "workspace_id": a.workspaceID, "display_name": body["display_name"],
		"authorization_endpoint": authorization, "token_endpoint": token, "client_id": body["client_id"],
		"token_endpoint_auth_method": method, "scopes": body["scopes"],
		"authorization_params": body["authorization_params"],
		"created_at":           "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z",
	}
	a.oauthSecrets[id] = append(a.oauthSecrets[id], body["token_endpoint_auth"].(map[string]any))
	return 201, map[string]any{"id": id}
}

func (a *fakeAPI) getOAuthClient(_ *http.Request, args []string) (int, any) {
	oauthClient, ok := a.oauthClients[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, oauthClient
}

func (a *fakeAPI) updateOAuthClient(r *http.Request, args []string) (int, any) {
	oauthClient, ok := a.oauthClients[args[0]]
	if !ok {
		return 404, notFound
	}
	body := decode(r)
	for key, value := range body {
		switch key {
		case "display_name", "scopes", "authorization_params":
			oauthClient[key] = value
		case "token_endpoint_auth":
			method, ok := tokenEndpointAuth(value)
			if !ok {
				return 400, errBody("invalid_request", "malformed token_endpoint_auth")
			}
			oauthClient["token_endpoint_auth_method"] = method
			a.oauthSecrets[args[0]] = append(a.oauthSecrets[args[0]], value.(map[string]any))
		default:
			return 400, errBody("invalid_request", "unknown field `"+key+"`")
		}
	}
	return 200, oauthClient
}

func (a *fakeAPI) deleteOAuthClient(_ *http.Request, args []string) (int, any) {
	if _, ok := a.oauthClients[args[0]]; !ok {
		return 404, notFound
	}
	delete(a.oauthClients, args[0])
	return 204, nil
}

func (a *fakeAPI) createVault(r *http.Request, _ []string) (int, any) {
	body := decode(r)
	vaultID := newID()
	a.vaults[vaultID] = &fakeVault{Vault: map[string]any{
		"id": vaultID, "workspace_id": a.workspaceID, "display_name": body["display_name"],
		"metadata": body["metadata"], "created_at": "2026-01-01T00:00:00Z",
	}}
	return 201, map[string]any{"id": vaultID}
}

func (a *fakeAPI) getVault(_ *http.Request, args []string) (int, any) {
	vault, ok := a.vaults[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, vault.Vault
}

func (a *fakeAPI) updateVault(r *http.Request, args []string) (int, any) {
	vault, ok := a.vaults[args[0]]
	if !ok {
		return 404, notFound
	}
	for k, v := range decode(r) {
		if v != nil {
			vault.Vault[k] = v
		}
	}
	return 200, vault.Vault
}

func (a *fakeAPI) deleteVault(_ *http.Request, args []string) (int, any) {
	if _, ok := a.vaults[args[0]]; !ok {
		return 404, notFound
	}
	delete(a.vaults, args[0])
	return 204, nil
}

// normalizedOrigin spells an origin as the server stores one: a lowercase
// host, no default port, nothing past the authority.
func normalizedOrigin(raw any) (string, bool) {
	text, _ := raw.(string)
	u, err := url.Parse(text)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" && !(u.Scheme == "https" && port == "443") && !(u.Scheme == "http" && port == "80") {
		host += ":" + port
	}
	return u.Scheme + "://" + host, true
}

func (a *fakeAPI) addCredential(r *http.Request, args []string) (int, any) {
	vault, ok := a.vaults[args[0]]
	if !ok {
		return 404, notFound
	}
	body := decode(r)
	payload := body["payload"].(map[string]any)
	credentialID := newID()
	credential := map[string]any{
		"id": credentialID, "vault_id": args[0], "protocol": body["protocol"],
		"auth_scheme": payload["auth_scheme"], "oauth_client_id": nil,
		"display_name": body["display_name"], "status": "active",
	}
	switch body["protocol"] {
	case "mcp":
		for _, c := range vault.Credentials {
			if c["target"] == body["target"] {
				return 409, errBody("conflict", "credential target already exists")
			}
		}
		credential["target"] = body["target"]
	case "http":
		taken := map[string]bool{}
		for _, c := range vault.Credentials {
			origins, _ := c["origins"].([]any)
			for _, origin := range origins {
				taken[origin.(string)] = true
			}
		}
		var origins []any
		for _, raw := range body["origins"].([]any) {
			origin, ok := normalizedOrigin(raw)
			if !ok {
				return 400, errBody("invalid_request", "Invalid http credential origin")
			}
			if taken[origin] {
				return 409, errBody("conflict", "another credential in the vault is sent to "+origin)
			}
			origins = append(origins, origin)
		}
		var names []any
		for _, header := range payload["headers"].([]any) {
			names = append(names, map[string]any{"name": strings.ToLower(header.(map[string]any)["name"].(string))})
		}
		credential["origins"] = origins
		credential["headers"] = names
	default:
		return 400, errBody("invalid_request", "unknown protocol")
	}
	vault.Credentials = append(vault.Credentials, credential)
	a.secrets[credentialID] = payload
	return 201, map[string]any{"id": credentialID}
}

func (a *fakeAPI) listCredentials(r *http.Request, args []string) (int, any) {
	vault, ok := a.vaults[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, page(r, vault.Credentials)
}

func (a *fakeAPI) deleteCredential(_ *http.Request, args []string) (int, any) {
	vault, ok := a.vaults[args[0]]
	if !ok {
		return 404, notFound
	}
	for i, c := range vault.Credentials {
		if c["id"] == args[1] {
			vault.Credentials = append(vault.Credentials[:i], vault.Credentials[i+1:]...)
			return 204, nil
		}
	}
	return 404, notFound
}

func (a *fakeAPI) createProvider(r *http.Request, _ []string) (int, any) {
	if r.Header.Get("Kikuvi-Workspace") != a.workspaceID {
		return 400, errBody("invalid_request", "Kikuvi-Workspace header is required")
	}
	body := decode(r)
	sent, ok := body["auth"].(map[string]any)
	if !ok {
		return 400, errBody("invalid_request", "auth is required")
	}
	providerID := newID()
	a.providers[providerID] = &fakeProvider{Body: map[string]any{
		"type": "byok", "id": providerID, "format": body["format"], "workspace_id": a.workspaceID,
		"display_name": body["display_name"], "description": body["description"],
		"created_at": "2026-01-01T00:00:00Z", "auth": a.holdAuth(providerID, sent),
	}}
	return 201, a.providers[providerID].Body
}

// holdAuth keeps an auth sent for a provider, answering it as
// `ModelProviderAuthBody` does: a key never comes back, an auth that is no
// key leaves none held, and an Anthropic identity's absent workspace is null.
func (a *fakeAPI) holdAuth(providerID string, sent map[string]any) map[string]any {
	held := map[string]any{}
	for k, v := range sent {
		held[k] = v
	}
	if held["type"] == "api_key" {
		a.apiKeys[providerID], _ = held["api_key"].(string)
		delete(held, "api_key")
		return held
	}
	// Any other auth replaces the key with a credential that holds no secret.
	delete(a.apiKeys, providerID)
	if _, named := held["workspace_id"]; !named && held["type"] == "anthropic_workload_identity" {
		held["workspace_id"] = nil
	}
	return held
}

func (a *fakeAPI) getWorkloadIdentity(r *http.Request, _ []string) (int, any) {
	if r.Header.Get("Kikuvi-Workspace") != a.workspaceID {
		return 400, errBody("invalid_request", "Kikuvi-Workspace header is required")
	}
	return 200, map[string]any{
		"issuer":    "https://oidc.subako.test",
		"subject":   "workspace:" + a.workspaceID,
		"aws":       map[string]any{"audience": "sts.amazonaws.com"},
		"anthropic": map[string]any{"audience": "https://api.anthropic.com"},
		"openai":    map[string]any{"audience": "https://api.openai.com/v1"},
	}
}

func (a *fakeAPI) listProviders(r *http.Request, _ []string) (int, any) {
	var items []map[string]any
	for _, key := range sortedKeys(a.providers) {
		items = append(items, a.providers[key].Body)
	}
	return 200, page(r, items)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (a *fakeAPI) getProvider(r *http.Request, args []string) (int, any) {
	if r.Header.Get("Kikuvi-Workspace") != a.workspaceID {
		return 400, errBody("invalid_request", "Kikuvi-Workspace header is required")
	}
	p, ok := a.providers[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, p.Body
}

// updateProvider applies `UpdateModelProviderBody`: an absent field leaves
// that part of the provider as it stands, and an auth sent replaces the held
// one whole. Neither the base URL nor a key is ever returned, so neither
// joins the body this answers with.
func (a *fakeAPI) updateProvider(r *http.Request, args []string) (int, any) {
	p, ok := a.providers[args[0]]
	if !ok {
		return 404, notFound
	}
	if a.refuseProviderUpdates {
		return 500, map[string]any{"error": map[string]any{"code": "internal", "message": "refused"}}
	}
	body := decode(r)
	if sent, ok := body["auth"].(map[string]any); ok {
		p.Body["auth"] = a.holdAuth(args[0], sent)
		a.authUpdates[args[0]]++
		if sent["type"] == "api_key" {
			a.keyRotations[args[0]]++
		}
	}
	for k, v := range body {
		if v == nil || k == "auth" || k == "base_url" {
			continue
		}
		p.Body[k] = v
	}
	return 200, p.Body
}

// seedProvider puts a workspace model provider on the server that no
// configuration has ever managed, the way an import's subject arrives.
func (a *fakeAPI) seedProvider(format, displayName, key string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	providerID := newID()
	a.apiKeys[providerID] = key
	a.providers[providerID] = &fakeProvider{Body: map[string]any{
		"type": "byok", "id": providerID, "format": format, "workspace_id": a.workspaceID,
		"display_name": displayName, "description": "", "created_at": "2026-01-01T00:00:00Z",
		"auth": map[string]any{"type": "api_key"},
	}}
	return providerID
}

func (a *fakeAPI) deleteProvider(_ *http.Request, args []string) (int, any) {
	if _, ok := a.providers[args[0]]; !ok {
		return 404, notFound
	}
	delete(a.providers, args[0])
	return 204, nil
}

func (a *fakeAPI) createFederationRule(r *http.Request, _ []string) (int, any) {
	body := decode(r)
	conditions, ok := body["conditions"].([]any)
	if !ok || len(conditions) == 0 {
		return 400, errBody("invalid_request", "at least one condition is required")
	}
	jwks, ok := body["jwks"].(map[string]any)
	if !ok {
		jwks = map[string]any{"type": "discovery"}
	}
	ttl, ok := body["token_ttl_seconds"]
	if !ok {
		ttl = 3600
	}
	replay, ok := body["replay_check"]
	if !ok {
		replay = true
	}
	id := newID()
	a.federationRules[id] = map[string]any{
		"id": id, "workspace_id": a.workspaceID, "label": body["label"], "issuer": body["issuer"],
		"jwks": jwks, "audience": body["audience"], "conditions": conditions,
		"permissions": body["permissions"], "token_ttl_seconds": ttl, "replay_check": replay,
		"created_by": newID(), "created_at": "2026-01-01T00:00:00Z", "disabled_at": nil,
		"last_used_at": nil, "last_failure": nil,
	}
	return 201, map[string]any{"id": id}
}

func (a *fakeAPI) getFederationRule(_ *http.Request, args []string) (int, any) {
	rule, ok := a.federationRules[args[0]]
	if !ok {
		return 404, notFound
	}
	return 200, rule
}

func (a *fakeAPI) disableFederationRule(_ *http.Request, args []string) (int, any) {
	rule, ok := a.federationRules[args[0]]
	if !ok {
		return 404, notFound
	}
	if rule["disabled_at"] == nil {
		rule["disabled_at"] = "2026-01-02T00:00:00Z"
	}
	return 200, rule
}
