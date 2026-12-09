package replay

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/kissnab/claude_bridge/internal/brain"
)

type stubDriver struct{ name string }

func (d stubDriver) Name() string                      { return d.name }
func (d stubDriver) Capabilities() brain.Capabilities  { return brain.Capabilities{} }
func (d stubDriver) ReadyCheck() error                 { return nil }
func (d stubDriver) CheckHealth(context.Context) error { return nil }
func (d stubDriver) Invoke(context.Context, brain.InvokeRequest, brain.InvokeSink) brain.InvokeResult {
	return brain.InvokeResult{}
}

// TestParseCandidateNamedAPIAndColonModels 回归 C07：
// 验证命名 API 端点、含冒号模型名、身份文件后缀与既有 CLI 候选写法。
func TestParseCandidateNamedAPIAndColonModels(t *testing.T) {
	idDir := t.TempDir()
	baseID := filepath.Join(idDir, "persona.md")
	altID := filepath.Join(idDir, "alt.md")
	if err := os.WriteFile(baseID, []byte("base"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(altID, []byte("alt"), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := brain.NewRegistry(
		stubDriver{name: "claude"},
		stubDriver{name: "antigravity"},
		stubDriver{name: "api:deepseek"},
		stubDriver{name: "api:local"},
	)
	svc := &Service{
		run: Runtime{
			Reg:          reg,
			IdentityPath: baseID,
		},
	}

	cases := []struct {
		spec     string
		wantProv string
		wantMod  string
		wantID   string
		wantErr  bool
	}{
		{"api:deepseek:deepseek-chat", "api:deepseek", "deepseek-chat", "", false},
		{"api:local:qwen2.5:14b@alt.md", "api:local", "qwen2.5:14b", altID, false},
		{"opus", "claude", "claude-opus-5-5", "", false},
		{"claude:sonnet@alt.md", "claude", "claude-sonnet-5-5", altID, false},
		{"agy:gemini-4-neon-low", "antigravity", "gemini-4-neon-low", "", false},
		{"antigravity:gemini-4-hydrogen-low", "antigravity", "gemini-4-hydrogen-low", "", false},
		{"api:unknown:deepseek-chat", "", "", "", true},
		{"api:deepseek:", "", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.spec, func(t *testing.T) {
			got, err := svc.ParseCandidate(tc.spec)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %+v", tc.spec, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseCandidate(%q) failed: %v", tc.spec, err)
			}
			if got.Provider != tc.wantProv || got.Model != tc.wantMod || got.Identity != tc.wantID {
				t.Fatalf("ParseCandidate(%q) = %+v, want prov=%q model=%q id=%q",
					tc.spec, got, tc.wantProv, tc.wantMod, tc.wantID)
			}
		})
	}
}
