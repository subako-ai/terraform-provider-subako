package provider

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// writeFunction lays out a built function bundle: its manifest, its module,
// and one asset holding asset.
func writeFunction(t *testing.T, dir, description, asset string) {
	t.Helper()
	files := map[string]string{
		"subako-package.json":   fmt.Sprintf(`{"abi": 1, "name": "words", "description": %q}`, description),
		"module.wasm":           "\x00asm\x01\x00\x00\x00",
		"assets/data/words.txt": asset,
	}
	for rel, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// fullAgentHCL is an agent setting every part of the config, granting the
// function package in dir.
func fullAgentHCL(dir string) string {
	return fmt.Sprintf(`
resource "subako_function" "f" {
  source_dir = %q
}

resource "subako_agent" "a" {
  name              = "everything"
  model_provider_id = %q
  system_prompt     = "be brief"

  model = {
    anthropic = {
      name           = "claude-sonnet-5"
      max_tokens     = 8192
      context_window = 1000000
      image_input    = "unsupported"
      thinking       = { adaptive = {} }
      effort         = "high"
    }
  }

  sandboxes = [{
    name           = "build"
    environment    = { platform = { release = "2026" } }
    network        = "none"
    default_policy = "require_approval"
    tools          = [{ name = "exec", policy = "allow" }]
  }]

  functions = [
    {
      name           = "files"
      source         = { platform = { package = "files" } }
      default_policy = "allow"
    },
    {
      name             = "words"
      source           = { workspace = { function_id = subako_function.f.id, version = 1 } }
      default_policy   = "deny"
      timeout_secs     = 120
      network          = { allowlist = { hosts = ["api.example.test"] } }
      http_credentials = ["https://api.example.test"]
      tool_loading     = "deferred"
    },
  ]

  volume = { data = "enabled" }

  attachments = "enabled"

  builtin = {
    session_display_name = "until_user_edits"
    events               = {}
    ask_user = {
      widgets = [
        { select = {} },
        { custom = {
          id          = "date"
          description = "Pick a date."
          props       = jsonencode({ type = "object", properties = { min = { type = "string" } } })
          answer      = jsonencode({ type = "string", format = "date" })
        } },
      ]
    }
  }
}
`, dir, platformProviderID)
}

// latestConfig is the config the agent's newest version carries.
func latestConfig(api *fakeAPI, s *terraform.State) (map[string]any, error) {
	rs := s.RootModule().Resources["subako_agent.a"]
	api.mu.Lock()
	defer api.mu.Unlock()
	agent, ok := api.agents[rs.Primary.ID]
	if !ok {
		return nil, fmt.Errorf("agent %s is not on the server", rs.Primary.ID)
	}
	return agent.Versions[len(agent.Versions)-1]["config"].(map[string]any), nil
}

// checkLatestConfig compares one field of the newest version's config, as
// JSON.
func checkLatestConfig(api *fakeAPI, field string, want any) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		config, err := latestConfig(api, s)
		if err != nil {
			return err
		}
		got, _ := json.Marshal(config[field])
		wanted, _ := json.Marshal(want)
		if string(got) != string(wanted) {
			return fmt.Errorf("the version holds %s %s, want %s", field, got, wanted)
		}
		return nil
	}
}

// Every part of the config is published as written and reads back as the
// same plan, so a second plan is empty and an import sees what was applied.
func TestAFullConfigReadsBackAsWritten(t *testing.T) {
	api, server := newFakeAPI(t)
	dir := t.TempDir()
	writeFunction(t, dir, "Looks words up.", "hello\n")
	config := providerBlock(server.URL, api.workspaceID) + fullAgentHCL(dir)

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 1),
					checkLatestConfig(api, "sandboxes", []any{map[string]any{
						"name": "build", "environment": map[string]any{"type": "platform", "release": "2026"},
						"network": map[string]any{"type": "none"}, "default_policy": "require_approval",
						"tools": []any{map[string]any{"name": "exec", "policy": "allow"}},
					}}),
					checkLatestConfig(api, "volume", map[string]any{"data": map[string]any{"type": "enabled"}}),
					checkLatestConfig(api, "attachments", map[string]any{"type": "enabled"}),
					func(s *terraform.State) error {
						config, err := latestConfig(api, s)
						if err != nil {
							return err
						}
						if events, _ := json.Marshal(config["builtin"].(map[string]any)["events"]); string(events) != `{}` {
							return fmt.Errorf("the version holds builtin.events %s, want {}", events)
						}
						functions := config["functions"].([]any)
						files, _ := json.Marshal(functions[0])
						if want := `{"default_policy":"allow","http_credentials":[],"name":"files","network":{"type":"none"},` +
							`"source":{"package":"files","type":"platform"},"timeout_secs":null,"tool_loading":"eager","tools":[]}`; string(files) != want {
							return fmt.Errorf("the files grant is %s, want %s", files, want)
						}
						words := functions[1].(map[string]any)
						if words["tool_loading"] != "deferred" {
							return fmt.Errorf("the words grant holds tool_loading %v", words["tool_loading"])
						}
						source := words["source"].(map[string]any)
						if source["type"] != "workspace" || source["function_id"] != s.RootModule().Resources["subako_function.f"].Primary.ID {
							return fmt.Errorf("the words grant names source %v", source)
						}
						model, _ := json.Marshal(config["model"])
						if want := `{"context_window":1000000,"effort":"high","format":"anthropic","image_input":"unsupported",` +
							`"max_tokens":8192,"mid_conversation_tools":"unsupported","model":"claude-sonnet-5","thinking":{"type":"adaptive"}}`; string(model) != want {
							return fmt.Errorf("the model is %s, want %s", model, want)
						}
						return nil
					},
				),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("subako_agent.a",
						tfjsonpath.New("functions").AtSliceIndex(0).AtMapKey("network").AtMapKey("none"),
						knownvalue.MapExact(map[string]knownvalue.Check{})),
					statecheck.ExpectKnownValue("subako_agent.a",
						tfjsonpath.New("mcp_servers"), knownvalue.ListExact([]knownvalue.Check{})),
				},
			},
			{
				Config:   config,
				PlanOnly: true,
			},
			{
				ResourceName:      "subako_agent.a",
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
}

// eventsAgentHCL is an agent reaching one MCP server, carrying the server's
// event settings and the built-in grants line given.
func eventsAgentHCL(policy, builtin string) string {
	return fmt.Sprintf(`
resource "subako_agent" "a" {
  name              = "support"
  model_provider_id = %q
  model             = { anthropic = { name = "claude-sonnet-5", max_tokens = 8192, context_window = 1000000 } }

  mcp_servers = [{
    name           = "github"
    url            = "https://mcp.example.test/"
    default_policy = "allow"
%s
  }]
%s
}
`, platformProviderID, policy, builtin)
}

// checkLatestEvents compares the event settings of the newest version's
// config, as JSON: its one MCP grant's default policy, default limit and
// rules, and the built-in grant.
func checkLatestEvents(api *fakeAPI, policy, limit, rules, grant string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		config, err := latestConfig(api, s)
		if err != nil {
			return err
		}
		server := config["mcp"].([]any)[0].(map[string]any)
		got, _ := json.Marshal(server["default_event_policy"])
		if string(got) != policy {
			return fmt.Errorf("the version holds mcp[0].default_event_policy %s, want %s", got, policy)
		}
		got, _ = json.Marshal(server["default_max_events"])
		if string(got) != limit {
			return fmt.Errorf("the version holds mcp[0].default_max_events %s, want %s", got, limit)
		}
		got, _ = json.Marshal(server["events"])
		if string(got) != rules {
			return fmt.Errorf("the version holds mcp[0].events %s, want %s", got, rules)
		}
		got, _ = json.Marshal(config["builtin"].(map[string]any)["events"])
		if string(got) != grant {
			return fmt.Errorf("the version holds builtin.events %s, want %s", got, grant)
		}
		return nil
	}
}

// An agent's event settings are published as written and read back as the
// same plan. Left out, they are what the server reads them as -- every event
// denied, no subscriptions granted -- so spelling that out publishes nothing.
func TestEventSettingsReadBackAsWritten(t *testing.T) {
	api, server := newFakeAPI(t)
	head := providerBlock(server.URL, api.workspaceID)
	emptyPlan := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
	setting := func(name string) tfjsonpath.Path {
		return tfjsonpath.New("mcp_servers").AtSliceIndex(0).AtMapKey(name)
	}
	written := `    default_event_policy = "require_approval"
    default_max_events   = { at_most = { count = 50 } }
    events = [
      { name = "push", policy = "allow", max_events = { unlimited = {} } },
      { name = "issue.opened", policy = "deny" },
    ]`

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{
				Config: head + eventsAgentHCL("", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 1),
					checkLatestEvents(api, `"deny"`, `null`, `[]`, `null`),
				),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("subako_agent.a", setting("default_event_policy"), knownvalue.StringExact("deny")),
					statecheck.ExpectKnownValue("subako_agent.a", setting("events"), knownvalue.ListExact([]knownvalue.Check{})),
					statecheck.ExpectKnownValue("subako_agent.a", tfjsonpath.New("builtin").AtMapKey("events"), knownvalue.Null()),
					statecheck.ExpectKnownValue("subako_agent.a", setting("default_max_events"), knownvalue.Null()),
				},
			},
			{
				Config: head + eventsAgentHCL(`    default_event_policy = "deny"
    events               = []`, `  builtin = {}`),
				ConfigPlanChecks: emptyPlan,
				Check:            checkVersionCount(api, 1),
			},
			{
				Config: head + eventsAgentHCL(written, `  builtin = { events = {} }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 2),
					checkLatestEvents(api, `"require_approval"`, `{"count":50,"kind":"at_most"}`,
						`[{"max_events":{"kind":"unlimited"},"name":"push","policy":"allow"},{"name":"issue.opened","policy":"deny"}]`, `{}`),
				),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("subako_agent.a", tfjsonpath.New("builtin").AtMapKey("events"),
						knownvalue.MapExact(map[string]knownvalue.Check{})),
					statecheck.ExpectKnownValue("subako_agent.a", setting("default_max_events"),
						knownvalue.ObjectExact(map[string]knownvalue.Check{
							"at_most":   knownvalue.ObjectExact(map[string]knownvalue.Check{"count": knownvalue.Int64Exact(50)}),
							"unlimited": knownvalue.Null(),
						})),
				},
			},
			{
				Config:           head + eventsAgentHCL(written, `  builtin = { events = {} }`),
				ConfigPlanChecks: emptyPlan,
				Check:            checkVersionCount(api, 2),
			},
			{
				ResourceName:      "subako_agent.a",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				Config: head + eventsAgentHCL("", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 3),
					checkLatestEvents(api, `"deny"`, `null`, `[]`, `null`),
				),
			},
		},
	})
}

func checkLatestToolLoading(api *fakeAPI, want string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		config, err := latestConfig(api, s)
		if err != nil {
			return err
		}
		got, _ := json.Marshal(config["mcp"].([]any)[0].(map[string]any)["tool_loading"])
		if string(got) != want {
			return fmt.Errorf("the version holds mcp[0].tool_loading %s, want %s", got, want)
		}
		return nil
	}
}

func TestToolLoadingReadsBackAsWritten(t *testing.T) {
	api, server := newFakeAPI(t)
	head := providerBlock(server.URL, api.workspaceID)
	holds := func(want string) []statecheck.StateCheck {
		return []statecheck.StateCheck{statecheck.ExpectKnownValue("subako_agent.a",
			tfjsonpath.New("mcp_servers").AtSliceIndex(0).AtMapKey("tool_loading"), knownvalue.StringExact(want))}
	}

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{
				Config:            head + eventsAgentHCL("", ""),
				Check:             resource.ComposeAggregateTestCheckFunc(checkVersionCount(api, 1), checkLatestToolLoading(api, `"eager"`)),
				ConfigStateChecks: holds("eager"),
			},
			{
				Config:           head + eventsAgentHCL(`    tool_loading = "eager"`, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				Check:            checkVersionCount(api, 1),
			},
			{
				Config:            head + eventsAgentHCL(`    tool_loading = "deferred"`, ""),
				Check:             resource.ComposeAggregateTestCheckFunc(checkVersionCount(api, 2), checkLatestToolLoading(api, `"deferred"`)),
				ConfigStateChecks: holds("deferred"),
			},
			{
				ResourceName:      "subako_agent.a",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				Config:            head + eventsAgentHCL("", ""),
				Check:             resource.ComposeAggregateTestCheckFunc(checkVersionCount(api, 3), checkLatestToolLoading(api, `"eager"`)),
				ConfigStateChecks: holds("eager"),
			},
		},
	})
}

// modelSettingHCL is an agent whose model speaks format and carries the
// setting given.
func modelSettingHCL(format, setting string) string {
	return fmt.Sprintf(`
resource "subako_agent" "a" {
  name              = "support"
  model_provider_id = %q
  model = {
    %s = {
      name           = "m"
      max_tokens     = 8192
      context_window = 1000000
      %s
    }
  }
}
`, platformProviderID, format, setting)
}

func TestMidConversationToolsReadBackAsWritten(t *testing.T) {
	for _, format := range []string{"anthropic", "openai_responses"} {
		t.Run(format, func(t *testing.T) {
			api, server := newFakeAPI(t)
			head := providerBlock(server.URL, api.workspaceID)
			emptyPlan := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
			stored := func(want string) resource.TestCheckFunc {
				return func(s *terraform.State) error {
					config, err := latestConfig(api, s)
					if err != nil {
						return err
					}
					if got := config["model"].(map[string]any)["mid_conversation_tools"]; got != want {
						return fmt.Errorf("the version holds model.mid_conversation_tools %v, want %s", got, want)
					}
					return nil
				}
			}
			holds := func(want string) []statecheck.StateCheck {
				return []statecheck.StateCheck{statecheck.ExpectKnownValue("subako_agent.a",
					tfjsonpath.New("model").AtMapKey(format).AtMapKey("mid_conversation_tools"), knownvalue.StringExact(want))}
			}

			resource.UnitTest(t, resource.TestCase{
				TerraformVersionChecks:   versionChecks,
				ProtoV6ProviderFactories: factories,
				CheckDestroy:             checkEmpty(api),
				Steps: []resource.TestStep{
					{
						Config:            head + modelSettingHCL(format, ""),
						Check:             resource.ComposeAggregateTestCheckFunc(checkVersionCount(api, 1), stored("unsupported")),
						ConfigStateChecks: holds("unsupported"),
					},
					{
						Config:           head + modelSettingHCL(format, `mid_conversation_tools = "unsupported"`),
						ConfigPlanChecks: emptyPlan,
						Check:            checkVersionCount(api, 1),
					},
					{
						Config:            head + modelSettingHCL(format, `mid_conversation_tools = "supported"`),
						Check:             resource.ComposeAggregateTestCheckFunc(checkVersionCount(api, 2), stored("supported")),
						ConfigStateChecks: holds("supported"),
					},
					{
						ResourceName:      "subako_agent.a",
						ImportState:       true,
						ImportStateVerify: true,
					},
					{
						Config:            head + modelSettingHCL(format, ""),
						Check:             resource.ComposeAggregateTestCheckFunc(checkVersionCount(api, 3), stored("unsupported")),
						ConfigStateChecks: holds("unsupported"),
					},
				},
			})
		})
	}
}

// checkLatestClock compares the newest version's `builtin.time`, as JSON.
func checkLatestClock(api *fakeAPI, want string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		config, err := latestConfig(api, s)
		if err != nil {
			return err
		}
		got, _ := json.Marshal(config["builtin"].(map[string]any)["time"])
		if string(got) != want {
			return fmt.Errorf("the version holds builtin.time %s, want %s", got, want)
		}
		return nil
	}
}

// The clock is published as written and reads back as the same plan: `{}`
// grants it with every timer denied, and its event policy is read the way an
// MCP server's is.
func TestTheClockReadsBackAsWritten(t *testing.T) {
	api, server := newFakeAPI(t)
	head := providerBlock(server.URL, api.workspaceID)
	emptyPlan := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
	clock := func(name string) tfjsonpath.Path { return tfjsonpath.New("builtin").AtMapKey("time").AtMapKey(name) }
	timers := `  builtin = {
    events = {}
    time = {
      default_event_policy = "require_approval"
      default_max_events   = { at_most = { count = 24 } }
      events               = [{ name = "after", policy = "deny" }]
    }
  }`

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{
				Config: head + eventsAgentHCL("", `  builtin = { time = {} }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 1),
					checkLatestClock(api, `{"default_event_policy":"deny","default_max_events":null,"events":[]}`),
				),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("subako_agent.a", clock("default_event_policy"), knownvalue.StringExact("deny")),
					statecheck.ExpectKnownValue("subako_agent.a", clock("default_max_events"), knownvalue.Null()),
					statecheck.ExpectKnownValue("subako_agent.a", clock("events"), knownvalue.ListExact([]knownvalue.Check{})),
				},
			},
			{
				Config:           head + eventsAgentHCL("", `  builtin = { time = { default_event_policy = "deny", events = [] } }`),
				ConfigPlanChecks: emptyPlan,
				Check:            checkVersionCount(api, 1),
			},
			{
				Config: head + eventsAgentHCL("", timers),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 2),
					checkLatestClock(api, `{"default_event_policy":"require_approval",`+
						`"default_max_events":{"count":24,"kind":"at_most"},"events":[{"name":"after","policy":"deny"}]}`),
				),
			},
			{
				Config:           head + eventsAgentHCL("", timers),
				ConfigPlanChecks: emptyPlan,
				Check:            checkVersionCount(api, 2),
			},
			{
				ResourceName:      "subako_agent.a",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				Config: head + eventsAgentHCL("", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 3),
					checkLatestClock(api, `null`),
				),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("subako_agent.a", tfjsonpath.New("builtin").AtMapKey("time"), knownvalue.Null()),
				},
			},
		},
	})
}

func TestTheStashReadsBackAsWritten(t *testing.T) {
	api, server := newFakeAPI(t)
	head := providerBlock(server.URL, api.workspaceID)
	stash := tfjsonpath.New("stash")
	emptyPlan := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
	disabled := statecheck.ExpectKnownValue("subako_agent.a", stash, knownvalue.ObjectExact(map[string]knownvalue.Check{
		"disabled": knownvalue.MapExact(map[string]knownvalue.Check{}),
		"enabled":  knownvalue.Null(),
	}))

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{
				Config: head + minimalAgentHCL("be brief", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 1),
					checkLatestConfig(api, "stash", map[string]any{"type": "disabled"}),
				),
				ConfigStateChecks: []statecheck.StateCheck{disabled},
			},
			{
				Config:           head + minimalAgentHCL("be brief", `  stash = { disabled = {} }`),
				ConfigPlanChecks: emptyPlan,
				Check:            checkVersionCount(api, 1),
			},
			{
				Config: head + minimalAgentHCL("be brief", `  stash = { enabled = { threshold_bytes = 49152 } }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 2),
					checkLatestConfig(api, "stash", map[string]any{"type": "enabled", "threshold_bytes": 49152}),
				),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("subako_agent.a", stash, knownvalue.ObjectExact(map[string]knownvalue.Check{
						"disabled": knownvalue.Null(),
						"enabled":  knownvalue.ObjectExact(map[string]knownvalue.Check{"threshold_bytes": knownvalue.Int64Exact(49152)}),
					})),
				},
			},
			{
				Config:           head + minimalAgentHCL("be brief", `  stash = { enabled = { threshold_bytes = 49152 } }`),
				ConfigPlanChecks: emptyPlan,
				Check:            checkVersionCount(api, 2),
			},
			{
				ResourceName:      "subako_agent.a",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				Config: head + minimalAgentHCL("be brief", `  stash = { enabled = { threshold_bytes = 1024 } }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 3),
					checkLatestConfig(api, "stash", map[string]any{"type": "enabled", "threshold_bytes": 1024}),
				),
			},
			{
				Config: head + minimalAgentHCL("be brief", `  stash = { disabled = {} }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 4),
					checkLatestConfig(api, "stash", map[string]any{"type": "disabled"}),
				),
				ConfigStateChecks: []statecheck.StateCheck{disabled},
			},
			{
				Config: head + minimalAgentHCL("be brief", `  stash = { enabled = { threshold_bytes = 1024 } }`),
				Check:  checkVersionCount(api, 5),
			},
			{
				Config: head + minimalAgentHCL("be brief", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 6),
					checkLatestConfig(api, "stash", map[string]any{"type": "disabled"}),
				),
				ConfigStateChecks: []statecheck.StateCheck{disabled},
			},
		},
	})
}

// A version holding event settings is one the provider types whole, so a
// change to the agent's config is published, with the event settings the
// configuration names.
func TestAVersionHoldingEventSettingsIsRepublished(t *testing.T) {
	api, server := newFakeAPI(t)
	head := providerBlock(server.URL, api.workspaceID)
	granted := `  builtin = { events = {} }
  system_prompt = %q`
	allowed := `    default_event_policy = "allow"
    default_max_events   = { unlimited = {} }`

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{Config: head + eventsAgentHCL("", fmt.Sprintf(`  system_prompt = %q`, "be brief"))},
			{
				// Granted elsewhere, so the plan puts the version back.
				PreConfig: editLatestConfig(api, func(config map[string]any) {
					config["builtin"].(map[string]any)["events"] = map[string]any{}
					config["mcp"].([]any)[0].(map[string]any)["default_event_policy"] = "allow"
					config["mcp"].([]any)[0].(map[string]any)["default_max_events"] = map[string]any{"kind": "unlimited"}
				}),
				Config: head + eventsAgentHCL("", fmt.Sprintf(`  system_prompt = %q`, "be brief")),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 2),
					checkLatestEvents(api, `"deny"`, `null`, `[]`, `null`),
				),
			},
			{
				Config: head + eventsAgentHCL(allowed, fmt.Sprintf(granted, "be brief")),
				Check:  checkVersionCount(api, 3),
			},
			{
				Config: head + eventsAgentHCL(allowed, fmt.Sprintf(granted, "be thorough")),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 4),
					checkLatestConfig(api, "system_prompt", "be thorough"),
					checkLatestEvents(api, `"allow"`, `{"kind":"unlimited"}`, `[]`, `{}`),
				),
			},
		},
	})
}

// A configuration whose event settings say nothing publishes to a server
// whose agent config names none, and reads back as the same plan; one that
// sets any is refused by that server.
func TestAConfigWithoutEventSettingsPublishesToAServerWithoutThem(t *testing.T) {
	api, server := newFakeAPI(t)
	api.withoutEventSettings = true
	head := providerBlock(server.URL, api.workspaceID)
	emptyPlan := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
	refused := regexp.MustCompile(`unknown\s+field`)

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{
				Config: head + eventsAgentHCL("", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 1),
					checkLatestEvents(api, `null`, `null`, `null`, `null`),
				),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("subako_agent.a",
						tfjsonpath.New("mcp_servers").AtSliceIndex(0).AtMapKey("default_event_policy"), knownvalue.StringExact("deny")),
				},
			},
			{
				Config: head + eventsAgentHCL(`    default_event_policy = "deny"
    events               = []`, `  builtin = {}`),
				ConfigPlanChecks: emptyPlan,
				Check:            checkVersionCount(api, 1),
			},
			{Config: head + eventsAgentHCL(`    default_event_policy = "allow"
    default_max_events   = { unlimited = {} }`, ""), ExpectError: refused},
			{Config: head + eventsAgentHCL(`    events = [{ name = "push", policy = "allow", max_events = { unlimited = {} } }]`, ""), ExpectError: refused},
			{Config: head + eventsAgentHCL("", `  builtin = { events = {} }`), ExpectError: refused},
			{Config: head + eventsAgentHCL(`    tool_loading = "deferred"`, ""), ExpectError: refused},
			{Config: head + eventsAgentHCL("", `  functions = [{ name = "files", source = { platform = { package = "files" } }, default_policy = "allow", tool_loading = "deferred" }]`), ExpectError: refused},
			{Config: head + modelSettingHCL("anthropic", `mid_conversation_tools = "supported"`), ExpectError: refused},
		},
	})
}

// minimalAgentHCL is an agent granting nothing, carrying the lifecycle and
// prompt given.
func minimalAgentHCL(prompt, lifecycle string) string {
	return fmt.Sprintf(`
resource "subako_agent" "a" {
  name              = "support"
  model_provider_id = %q
  system_prompt     = %q
  model             = { anthropic = { name = "claude-sonnet-5", max_tokens = 8192, context_window = 1000000 } }
%s
}
`, platformProviderID, prompt, lifecycle)
}

// grantSandboxElsewhere publishes a version granting a sandbox, as the
// console would.
func grantSandboxElsewhere(api *fakeAPI) func() {
	return func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		for _, agent := range api.agents {
			latest := agent.Versions[len(agent.Versions)-1]
			config := map[string]any{}
			for k, v := range latest["config"].(map[string]any) {
				config[k] = v
			}
			config["sandboxes"] = []any{map[string]any{
				"name": "console", "environment": map[string]any{"type": "platform", "release": "2026"},
				"network": map[string]any{"type": "unrestricted"}, "default_policy": "allow", "tools": []any{},
			}}
			edited := map[string]any{}
			for k, v := range latest {
				edited[k] = v
			}
			edited["config"] = config
			edited["id"] = newID()
			edited["version"] = len(agent.Versions) + 1
			agent.Versions = append(agent.Versions, edited)
		}
	}
}

// editLatestConfig changes the config of each agent's newest version in
// place, as a server that has since grown a setting would answer it.
func editLatestConfig(api *fakeAPI, edit func(config map[string]any)) func() {
	return func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		for _, agent := range api.agents {
			edit(agent.Versions[len(agent.Versions)-1]["config"].(map[string]any))
		}
	}
}

// A setting the provider has no type for stops neither a read nor a publish.
// One of the config's own is sent back with the next publish as it was read;
// one inside a setting the provider rebuilds cannot be, so the next version
// is published without it.
func TestASettingTheProviderDoesNotManageIsKeptOrLeftOut(t *testing.T) {
	api, server := newFakeAPI(t)
	api.laterConfigFields = map[string]any{"memory": map[string]any{"type": "disabled"}}
	head := providerBlock(server.URL, api.workspaceID)

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{Config: head + minimalAgentHCL("be brief", "")},
			{
				PreConfig: editLatestConfig(api, func(config map[string]any) {
					config["memory"] = map[string]any{"type": "enabled"}
				}),
				Config: head + minimalAgentHCL("be brief", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: checkVersionCount(api, 1),
			},
			{
				Config: head + minimalAgentHCL("be thorough", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 2),
					checkLatestConfig(api, "system_prompt", "be thorough"),
					checkLatestConfig(api, "memory", map[string]any{"type": "enabled"}),
				),
			},
			{
				PreConfig: editLatestConfig(api, func(config map[string]any) {
					config["volume"].(map[string]any)["scratch"] = map[string]any{"type": "enabled"}
				}),
				Config: head + minimalAgentHCL("be thorough", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: head + minimalAgentHCL("be exact", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 3),
					checkLatestConfig(api, "system_prompt", "be exact"),
					checkLatestConfig(api, "memory", map[string]any{"type": "enabled"}),
					func(s *terraform.State) error {
						config, err := latestConfig(api, s)
						if err != nil {
							return err
						}
						if _, held := config["volume"].(map[string]any)["scratch"]; held {
							return fmt.Errorf("the version still holds volume.scratch")
						}
						return nil
					},
				),
			},
		},
	})
}

// Terraform owns the whole config, so a grant added elsewhere is undone by
// the next apply -- unless the configuration leaves it to that other tool,
// in which case a publish carries it along.
func TestAGrantAddedElsewhereIsUndoneUnlessIgnored(t *testing.T) {
	api, server := newFakeAPI(t)
	head := providerBlock(server.URL, api.workspaceID)
	ignoring := `  lifecycle {
    ignore_changes = [sandboxes]
  }`

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{Config: head + minimalAgentHCL("be brief", "")},
			{
				PreConfig: grantSandboxElsewhere(api),
				Config:    head + minimalAgentHCL("be brief", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectUnknownValue("subako_agent.a", tfjsonpath.New("version")),
						plancheck.ExpectKnownValue("subako_agent.a", tfjsonpath.New("sandboxes"),
							knownvalue.ListExact([]knownvalue.Check{})),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 3),
					checkLatestConfig(api, "sandboxes", []any{}),
				),
			},
			{
				PreConfig: grantSandboxElsewhere(api),
				Config:    head + minimalAgentHCL("be thorough", ignoring),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkVersionCount(api, 5),
					checkLatestConfig(api, "system_prompt", "be thorough"),
					func(s *terraform.State) error {
						config, err := latestConfig(api, s)
						if err != nil {
							return err
						}
						if sandboxes := config["sandboxes"].([]any); len(sandboxes) != 1 {
							return fmt.Errorf("the version holds sandboxes %v, want the one granted elsewhere", sandboxes)
						}
						return nil
					},
				),
			},
		},
	})
}

func thinkingHCL(thinking string) string {
	return fmt.Sprintf(`
resource "subako_agent" "a" {
  name              = "support"
  model_provider_id = %q
  model = {
    anthropic = {
      name           = "claude-sonnet-5"
      max_tokens     = 8192
      context_window = 1000000
      %s
    }
  }
}
`, platformProviderID, thinking)
}

func checkLatestThinking(api *fakeAPI, want any) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		config, err := latestConfig(api, s)
		if err != nil {
			return err
		}
		got, _ := json.Marshal(config["model"].(map[string]any)["thinking"])
		wanted, _ := json.Marshal(want)
		if string(got) != string(wanted) {
			return fmt.Errorf("the version thinks %s, want %s", got, wanted)
		}
		return nil
	}
}

func TestEachThinkingVariantPublishesItsKind(t *testing.T) {
	api, server := newFakeAPI(t)
	head := providerBlock(server.URL, api.workspaceID)
	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{
				Config: head + thinkingHCL(`thinking = { enabled = { budget_tokens = 2048 } }`),
				Check:  checkLatestThinking(api, map[string]any{"type": "enabled", "budget_tokens": 2048}),
			},
			{
				Config: head + thinkingHCL(`thinking = { between_tools = {} }`),
				Check:  checkLatestThinking(api, map[string]any{"type": "between_tools"}),
			},
			{
				Config: head + thinkingHCL(`thinking = { disabled = {} }`),
				Check:  checkLatestThinking(api, map[string]any{"type": "disabled"}),
			},
			{
				Config: head + thinkingHCL(""),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkLatestThinking(api, nil),
					checkVersionCount(api, 4),
				),
			},
		},
	})
}

// A version holding a value this provider has no spelling for cannot be
// planned against: no attribute could hold it.
func TestAVersionHoldingAValueNoTypeSpellsFailsThePlan(t *testing.T) {
	api, server := newFakeAPI(t)
	config := providerBlock(server.URL, api.workspaceID) + minimalAgentHCL("be brief", "")
	volumeData := func(kind string) func() {
		return editLatestConfig(api, func(config map[string]any) {
			config["volume"] = map[string]any{"data": map[string]any{"type": kind}}
		})
	}
	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig:   volumeData("archived"),
				Config:      config,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`unknown volume data "archived"`),
			},
			{
				// Put back, so the agent can be destroyed.
				PreConfig: volumeData("disabled"),
				Config:    config,
			},
		},
	})
}

func functionHCL(dir string) string {
	return fmt.Sprintf(`
resource "subako_function" "f" {
  source_dir = %q
}
`, dir)
}

func checkFunctionVersions(api *fakeAPI, want int) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs := s.RootModule().Resources["subako_function.f"]
		api.mu.Lock()
		defer api.mu.Unlock()
		function, ok := api.functions[rs.Primary.ID]
		if !ok {
			return fmt.Errorf("function %s is not on the server", rs.Primary.ID)
		}
		if got := len(function.Versions); got != want {
			return fmt.Errorf("the server holds %d versions, want %d", got, want)
		}
		return nil
	}
}

// A function package's latest version fingerprints as the directory pushed
// it, so only a change to the manifest, the module, or an asset pushes.
func TestChangingAFunctionsFilesPushesAVersion(t *testing.T) {
	api, server := newFakeAPI(t)
	dir := t.TempDir()
	writeFunction(t, dir, "Looks words up.", "hello\n")
	config := providerBlock(server.URL, api.workspaceID) + functionHCL(dir)

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{
				Config: config,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("subako_function.f", tfjsonpath.New("name"), knownvalue.StringExact("words")),
					statecheck.ExpectKnownValue("subako_function.f", tfjsonpath.New("latest_version"), knownvalue.Int64Exact(1)),
				},
				Check: checkFunctionVersions(api, 1),
			},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("subako_function.f", plancheck.ResourceActionNoop),
					},
				},
			},
			{
				PreConfig: func() { writeFunction(t, dir, "Looks words up.", "goodbye\n") },
				Config:    config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("subako_function.f", plancheck.ResourceActionUpdate),
						plancheck.ExpectUnknownValue("subako_function.f", tfjsonpath.New("latest_version")),
					},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("subako_function.f", tfjsonpath.New("latest_version"), knownvalue.Int64Exact(2)),
				},
				Check: checkFunctionVersions(api, 2),
			},
			{
				PreConfig: func() { writeFunction(t, dir, "Looks words up, fast.", "goodbye\n") },
				Config:    config,
				Check:     checkFunctionVersions(api, 3),
			},
			{
				ResourceName:            "subako_function.f",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"source_dir"},
			},
		},
	})
}

func TestAFunctionDirectoryHoldingAnythingElseFailsThePlan(t *testing.T) {
	api, server := newFakeAPI(t)
	dir := t.TempDir()
	writeFunction(t, dir, "d", "a")
	if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:      providerBlock(server.URL, api.workspaceID) + functionHCL(dir),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`is not part of a function bundle`),
		}},
	})
}
