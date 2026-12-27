package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

const pairConfig = "[identity]\nself_qq=10001\nmaintainer_qq=10002\n[onebot]\nurl='ws://localhost'\n[brain.claude]\nmodel_chat='%s'\n"

func saveTestPair(t *testing.T, p Pair, value string) {
	t.Helper()
	lock, err := p.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := p.SaveLocked(value, []byte(fmt.Sprintf(pairConfig, value)), []byte("TEST_KEY="+value+"\n")); err != nil {
		t.Fatal(err)
	}
}

func TestPairAcrossProcesses(t *testing.T) {
	dir := os.Getenv("BRIDGE_TEST_PAIR_DIR")
	child := dir != ""
	if !child {
		dir = t.TempDir()
	}
	p := NewPair(filepath.Join(dir, "config.toml"), filepath.Join(dir, ".env"))
	if child {
		for i := range 12 {
			saveTestPair(t, p, fmt.Sprintf("model%d", i))
		}
		return
	}
	saveTestPair(t, p, "initial")
	cmd := exec.Command(os.Args[0], "-test.run=^TestPairAcrossProcesses$")
	cmd.Env = append(os.Environ(), "BRIDGE_TEST_PAIR_DIR="+dir)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for range 60 {
		c, sec, id, err := p.Load("")
		if err != nil || id == "" || c.Brain.Claude.ModelChat != id || sec.APIKey("TEST_KEY").Value() != id {
			t.Errorf("pair mismatch: %v", err)
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	_, ep := p.backups()
	for _, path := range []string{ep, p.EnvPath, p.EnvPath+".bak"} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0600 {
			t.Fatalf("bad permissions on %s", path)
		}
	}
}

func TestPairInterruptedAndInvalid(t *testing.T) {
	dir := t.TempDir()
	p := NewPair(filepath.Join(dir, "config.toml"), filepath.Join(dir, ".env"))
	saveTestPair(t, p, "old")
	m, err := p.marker()
	if err != nil {
		t.Fatal(err)
	}
	saveTestPair(t, p, "new")
	m.Pending = true
	if err := p.mark(m); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(p.ConfigPath, 1); err != nil {
		t.Fatal(err)
	}
	if cfg, _, id, err := p.Load(""); err != nil || id != "old" || cfg.Brain.Claude.ModelChat != "old" {
		t.Fatal("startup fallback", err)
	}
	lock, err := p.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.RecoverLocked(); err != nil {
		t.Fatal(err)
	}
	if p.SaveLocked("bad", []byte("["), []byte("TEST_KEY=x")) == nil {
		t.Fatal("invalid pair saved")
	}
	lock.Close()
	if _, sec, _, err := p.Load("old"); err != nil || sec.APIKey("TEST_KEY").Value() != "old" {
		t.Fatal("rollback", err)
	}
}

func TestColdFieldsSinceBoot(t *testing.T) {
	boot := Defaults()
	disk := boot
	disk.Brain.API = map[string]APIBrainConfig{"new": {APIKeyEnv: "MODEL_KEY"}}
	sec := Secrets{APIKeys: map[string]Secret{"MODEL_KEY": NewSecret("key")}}
	if fields := ColdFields(boot, disk, Secrets{}, sec); len(fields) != 0 {
		t.Fatal(fields)
	}
	disk.Brain.Slots++
	disk.Paths.Data += "/other"
	sec.OneBotToken = NewSecret("token")
	sec.APIKeys["HTTPS_PROXY"] = NewSecret("proxy")
	if fields := ColdFields(boot, disk, Secrets{}, sec); !slices.Equal(fields, []string{".env.HTTPS_PROXY", ".env.ONEBOT_TOKEN", "brain.slots", "paths"}) {
		t.Fatal(fields)
	}
}

func TestColdFieldsAutonomyAndSchedule(t *testing.T) {
	boot := Defaults()
	disk := boot
	disk.Autonomy = AutonomyConfig{
		Enabled: true, AttentionEnabled: true, PlansEnabled: true, ActiveSendEnabled: true, FreeTimeEnabled: true,
		AttentionAllowChats: []string{"qq:g:12345"}, PlanAllowChats: []string{"qq:g:12345"},
		ActiveSendAllowChats: []string{"qq:g:12345"}, ApprovalExpireDays: boot.Autonomy.ApprovalExpireDays,
	}
	disk.Schedule = ScheduleConfig{Enabled: true, QuietHours: "22:00-06:00", QuietAllowMentions: true, FreeTimeSlots: []string{"12:30"}}
	check := func(want ...string) {
		t.Helper()
		if got := ColdFields(boot, disk, Secrets{}, Secrets{}); !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	check()
	disk.Autonomy.ApprovalEnabled = true
	check("autonomy.approval_enabled")
	disk.Autonomy.ApprovalExpireDays++
	check("autonomy.approval_enabled", "autonomy.approval_expire_days")
	disk.Autonomy.ApprovalEnabled = false
	check("autonomy.approval_expire_days")
	disk.Autonomy.ApprovalExpireDays--
	check()
}
