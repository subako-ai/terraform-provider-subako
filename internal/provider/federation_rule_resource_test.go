package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// githubRuleHCL trusts GitHub Actions tokens from one repository's main
// branch, under the given label and with the given extra attributes.
func githubRuleHCL(label, extra string) string {
	return fmt.Sprintf(`
resource "subako_federation_rule" "ci" {
  label    = %q
  issuer   = "https://token.actions.githubusercontent.com"
  audience = "https://api.us.cloud.subako.ai"
  conditions = [
    { type = "equals", claim = ["repository"], value = "acme/app" },
    { type = "one_of", claim = ["ref"], values = ["refs/heads/main", "refs/heads/release"] },
  ]
  permissions = ["agent.read", "session.create"]
%s
}
`, label, extra)
}

// checkRuleSent compares what the server holds for the rule in the state.
func checkRuleSent(api *fakeAPI, field string, want any) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		id := s.RootModule().Resources["subako_federation_rule.ci"].Primary.ID
		api.mu.Lock()
		defer api.mu.Unlock()
		got := fmt.Sprint(api.federationRules[id][field])
		if got != fmt.Sprint(want) {
			return fmt.Errorf("the rule holds %s = %s, want %v", field, got, want)
		}
		return nil
	}
}

// A rule is created with the server's defaults read back, any change
// replaces it, and destroying it disables it.
func TestAFederationRuleIsReplacedOnEveryChangeAndDisabledOnDestroy(t *testing.T) {
	api, server := newFakeAPI(t)
	head := providerBlock(server.URL, api.workspaceID)

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{
				Config: head + githubRuleHCL("ci", ""),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("subako_federation_rule.ci", tfjsonpath.New("workspace_id"),
						knownvalue.StringExact(api.workspaceID)),
					statecheck.ExpectKnownValue("subako_federation_rule.ci", tfjsonpath.New("token_ttl_seconds"),
						knownvalue.Int64Exact(3600)),
					statecheck.ExpectKnownValue("subako_federation_rule.ci", tfjsonpath.New("replay_check"),
						knownvalue.Bool(true)),
					statecheck.ExpectKnownValue("subako_federation_rule.ci", tfjsonpath.New("jwks_url"),
						knownvalue.Null()),
					statecheck.ExpectKnownValue("subako_federation_rule.ci",
						tfjsonpath.New("conditions").AtSliceIndex(1).AtMapKey("values").AtSliceIndex(1),
						knownvalue.StringExact("refs/heads/release")),
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					checkRuleSent(api, "jwks", map[string]any{"type": "discovery"}),
					checkRuleSent(api, "conditions", []any{
						map[string]any{"type": "equals", "claim": []any{"repository"}, "value": "acme/app"},
						map[string]any{"type": "one_of", "claim": []any{"ref"},
							"values": []any{"refs/heads/main", "refs/heads/release"}},
					}),
				),
			},
			{
				// The same configuration plans nothing.
				Config: head + githubRuleHCL("ci", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: head + githubRuleHCL("ci", `
  replay_check      = false
  token_ttl_seconds = 900
  jwks_inline       = jsonencode({ keys = [] })`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("subako_federation_rule.ci",
						plancheck.ResourceActionDestroyBeforeCreate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					checkRuleSent(api, "replay_check", false),
					checkRuleSent(api, "token_ttl_seconds", 900),
					checkRuleSent(api, "jwks", map[string]any{"type": "inline", "jwks": map[string]any{"keys": []any{}}}),
				),
			},
			{
				Config: head + githubRuleHCL("ci", `
  replay_check      = false
  token_ttl_seconds = 900
  jwks_inline       = jsonencode({ keys = [] })`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				ResourceName:      "subako_federation_rule.ci",
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
}

// A rule disabled outside Terraform is planned again, as a deleted one is.
func TestAFederationRuleDisabledElsewhereIsCreatedAgain(t *testing.T) {
	api, server := newFakeAPI(t)
	head := providerBlock(server.URL, api.workspaceID)
	disable := func(s *terraform.State) error {
		id := s.RootModule().Resources["subako_federation_rule.ci"].Primary.ID
		api.mu.Lock()
		defer api.mu.Unlock()
		api.federationRules[id]["disabled_at"] = "2026-01-02T00:00:00Z"
		return nil
	}

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{
				Config:             head + githubRuleHCL("ci", ""),
				Check:              disable,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: head + githubRuleHCL("ci", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("subako_federation_rule.ci",
						plancheck.ResourceActionCreate)},
				},
			},
		},
	})
}

// A condition names the value its type takes, and only that; both key set
// sources cannot be named at once.
func TestAFederationRuleRefusesConditionsAndKeySetsThatContradictThemselves(t *testing.T) {
	api, server := newFakeAPI(t)
	head := providerBlock(server.URL, api.workspaceID)
	rule := func(conditions, extra string) string {
		return head + fmt.Sprintf(`
resource "subako_federation_rule" "ci" {
  label       = "ci"
  issuer      = "https://token.actions.githubusercontent.com"
  audience    = "https://api.us.cloud.subako.ai"
  conditions  = [%s]
  permissions = ["agent.read"]
%s
}
`, conditions, extra)
	}

	resource.UnitTest(t, resource.TestCase{
		TerraformVersionChecks:   versionChecks,
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             checkEmpty(api),
		Steps: []resource.TestStep{
			{
				Config:      rule(`{ type = "one_of", claim = ["ref"], value = "refs/heads/main" }`, ""),
				ExpectError: regexp.MustCompile(`one_of condition takes values`),
			},
			{
				Config:      rule(`{ type = "prefix", claim = ["sub"], values = ["repo:acme/"] }`, ""),
				ExpectError: regexp.MustCompile(`prefix condition takes a value`),
			},
			{
				Config: rule(`{ type = "equals", claim = ["sub"], value = "x" }`, `
  jwks_url    = "https://keys.example.test/jwks"
  jwks_inline = jsonencode({ keys = [] })`),
				ExpectError: regexp.MustCompile(`(?s)Invalid Attribute Combination`),
			},
		},
	})
}
