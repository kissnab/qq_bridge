package config

import (
	"slices"
	"strings"
	"testing"
)

func TestRolesInheritanceAndCapabilities(t *testing.T) {
	c := baseValidConfig()
	yes := true
	c.Brain.Antigravity.AllowProd = &yes
	c.Brain.Roles = BrainRolesConfig{
		Chat: RoleTarget{"claude", "same"}, ChatLow: RoleTarget{"agy", "same"},
		Digest: RoleTarget{"antigravity", "digest"},
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	r, err := c.ResolveRoles(&LegacyRuntimeOverride{Provider: "obsolete"})
	if err != nil || len(r) != 9 || r["chat_check"].Provider != "antigravity" ||
		r["reflection_compact"].InheritedFrom != "chat_low" || r["summary"].Model != "digest" ||
		r["healthcheck"].Provider != "claude" || r["free_time"].Model != "same" {
		t.Fatal(r, err)
	}
	if len(r["summary"].Warnings) != 0 || !strings.Contains(strings.Join(r["digest"].Warnings, ""), "硬输出上限") {
		t.Fatal(r)
	}
	if refs := c.CheckProviderReferences("agy"); !slices.Equal(refs, []string{"chat_low", "chat_check", "digest", "summary", "reflection_compact"}) {
		t.Fatal(refs)
	}
	c.Brain.Roles.Reflection = RoleTarget{"claude", "night"}
	r, err = c.ResolveRoles(nil)
	if err != nil || r["reflection_compact"].InheritedFrom != "reflection" || r["reflection_compact"].Model != "night" {
		t.Fatal(r, err)
	}
}

func TestRolesValidationDraftAndDeletion(t *testing.T) {
	c := baseValidConfig()
	c.Brain.API = map[string]APIBrainConfig{"draft": {Models: []string{"m"}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Brain.Claude.Models = []string{"bad\nid"}
	if err := c.Validate(); err == nil {
		t.Fatal("accepted multiline model ID")
	}
	c.Brain.Claude.Models = nil
	c.Brain.Roles.Summary = RoleTarget{"claude", "m"}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "roles.chat") {
		t.Fatal(err)
	}
	c.Brain.Roles.Chat = RoleTarget{"claude", "m"}
	for _, target := range []RoleTarget{{"claude", ""}, {"", "m"}, {"claude", " "}, {"api:missing", "m"}, {"antigravity", "m"}, {"api:draft", "m"}} {
		c.Brain.Roles.Summary = target
		if err := c.Validate(); err == nil {
			t.Fatalf("accepted %+v", target)
		}
	}
	yes := true
	ac := APIBrainConfig{AllowProd: &yes, BaseURL: "https://example.com/v1"}
	c.Brain.API["draft"] = ac
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "api_key_env") {
		t.Fatal(err)
	}
	ac.APIKeyEnv = "DRAFT_KEY"
	for _, effort := range []string{"", "none", "minimal", "low", "medium", "high", "xhigh", "invalid"} {
		ac.Compat.ReasoningEffort = effort
		c.Brain.API["draft"] = ac
		if err := c.Validate(); (err != nil) != (effort == "invalid") {
			t.Fatalf("%s: %v", effort, err)
		}
	}
	delete(c.Brain.API, "draft")
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "roles.summary") {
		t.Fatal(err)
	}
	c.Brain.Roles.Summary = RoleTarget{}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyRolesMigrationPreservesCheckAndDigest(t *testing.T) {
	c := baseValidConfig()
	c.Brain.DigestProvider = "claude"
	c.Brain.DigestModel = "override"
	yes := true
	c.Brain.Antigravity.AllowProd = &yes
	row := &LegacyRuntimeOverride{Provider: "agy", ModelChat: "live", ModelChatLow: "cheap", ModelCheck: "probe", ModelDigest: "local"}
	p := c.BuildRolesMigrationPreview(row)
	if p.Disk["chat"].Provider != "claude" || p.Runtime["chat"].Model != "live" ||
		p.Suggested.ChatCheck.Model != "live" || p.Suggested.Healthcheck.Model != "probe" ||
		p.Resolved["summary"].Provider != "claude" || p.Resolved["digest"].Model != "override" ||
		p.Resolved["reflection_compact"].Model != "cheap" || !strings.Contains(strings.Join(p.Notes, ""), "model_check") {
		t.Fatalf("%+v", p)
	}
	for _, k := range RoleNames() {
		a, b := p.Runtime[k], p.Resolved[k]
		if a.Model != b.Model || a.Provider != b.Provider {
			t.Fatalf("%s: %+v vs %+v", k, a, b)
		}
	}
	c.Brain.DigestModel = ""
	c.Brain.DigestProvider = "antigravity"
	r, err := c.ResolveRoles(row)
	if err != nil || r["digest"].Model != "local" || len(r["digest"].Warnings) == 0 {
		t.Fatal(r, err)
	}
}
