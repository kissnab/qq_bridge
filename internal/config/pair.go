package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"syscall"
)

// Pair keeps the journal beside the shared data mount. Only WebUI needs
// write access to the two bind-mounted inodes.
type Pair struct {
	ConfigPath, EnvPath, Dir string
}

func NewPair(cfg, env string) Pair {
	return Pair{cfg, env, filepath.Join(filepath.Dir(cfg), "data", ".config-pair")}
}

type Commit struct {
	ID string
	ConfigHash, EnvHash [32]byte
	Pending bool
}

func (p Pair) Lock() (*os.File, error) {
	if err := os.MkdirAll(p.Dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(p.Dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil // Close releases flock
}

func durable(path string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if err = f.Truncate(0); err != nil {
		return err
	}
	if _, err = f.Write(b); err != nil {
		return err
	}
	return f.Sync()
}

func (p Pair) mark(m Commit) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	name := filepath.Join(p.Dir, "commit")
	if err = durable(name+".tmp", b, 0600); err != nil {
		return err
	}
	if err = os.Rename(name+".tmp", name); err != nil {
		return err
	}
	d, err := os.Open(p.Dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (p Pair) marker() (Commit, error) {
	var m Commit
	b, err := os.ReadFile(filepath.Join(p.Dir, "commit"))
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	err = json.Unmarshal(b, &m)
	return m, err
}

func (p Pair) backups() (string, string) {
	return filepath.Join(p.Dir, "config.bak"), filepath.Join(p.Dir, "env.bak")
}

func matches(m Commit, c, e []byte) bool {
	return m.ConfigHash == sha256.Sum256(c) && m.EnvHash == sha256.Sum256(e)
}

// Load reads the last complete pair even after a writer was killed between
// truncates. An explicit operation may only apply its own committed bytes.
func (p Pair) Load(id string) (Config, Secrets, string, error) {
	var cfg Config
	var sec Secrets
	lock, err := p.Lock()
	if err != nil {
		return cfg, sec, "", err
	}
	defer lock.Close()
	m, err := p.marker()
	if err != nil {
		return cfg, sec, "", err
	}
	cp, ep := p.ConfigPath, p.EnvPath
	if m.Pending {
		cp, ep = p.backups()
	}
	c, err := os.ReadFile(cp)
	if err != nil {
		return cfg, sec, "", err
	}
	e, err := os.ReadFile(ep)
	if err != nil {
		return cfg, sec, "", err
	}
	if !matches(m, c, e) {
		if m.Pending {
			return cfg, sec, "", errors.New("配置备份校验失败")
		}
		m.ID = "" // manual edits are accepted only by startup/manual reload
	}
	if id != "" && (m.ID != id || m.Pending) {
		return cfg, sec, "", errors.New("提交版本已变化")
	}
	if fi, statErr := os.Stat(ep); statErr != nil || fi.Mode().Perm() != 0600 {
		return cfg, sec, "", errors.New("凭证文件需要 0600 权限")
	}
	if cfg, err = decodeConfig(cp, c); err == nil {
		sec, err = parseEnv(bytes.NewReader(e))
	}
	return cfg, sec, m.ID, err
}

// RecoverLocked and SaveLocked require the caller to hold Lock across the
// entire read-modify-write, including edits of individual env entries.
func (p Pair) RecoverLocked() error {
	m, err := p.marker()
	if err != nil || !m.Pending {
		return err
	}
	cp, ep := p.backups()
	c, err := os.ReadFile(cp)
	if err != nil {
		return err
	}
	e, err := os.ReadFile(ep)
	if err != nil {
		return err
	}
	if !matches(m, c, e) {
		return errors.New("配置备份校验失败")
	}
	if err = durable(p.ConfigPath, c, 0644); err != nil {
		return err
	}
	if err = durable(p.EnvPath, e, 0600); err != nil {
		return err
	}
	m.Pending = false
	return p.mark(m)
}

func optionalFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

func (p Pair) SaveLocked(id string, c, e []byte) error {
	oldC, err := optionalFile(p.ConfigPath)
	if err != nil {
		return err
	}
	oldE, err := optionalFile(p.EnvPath)
	if err != nil {
		return err
	}
	if c == nil {
		c = oldC
	}
	if e == nil {
		e = oldE
	}
	// Validate the exact serialized bytes before touching live files.
	if _, err = decodeConfig(p.ConfigPath, c); err != nil {
		return err
	}
	if _, err = parseEnv(bytes.NewReader(e)); err != nil {
		return errors.New("凭证校验失败")
	}
	m, err := p.marker()
	if err != nil || m.Pending {
		return errors.New("请先恢复未完成的提交")
	}
	if !matches(m, oldC, oldE) {
		m.ID = ""
	}
	cp, ep := p.backups()
	for path, b := range map[string][]byte{cp: oldC, ep: oldE, p.ConfigPath+".bak": oldC, p.EnvPath+".bak": oldE} {
		if err = durable(path, b, 0600); err != nil {
			return err
		}
	}
	if err = p.mark(Commit{m.ID, sha256.Sum256(oldC), sha256.Sum256(oldE), true}); err != nil {
		return err
	}
	if !bytes.Equal(c, oldC) {
		err = durable(p.ConfigPath, c, 0644)
	}
	if err == nil {
		err = durable(p.EnvPath, e, 0600)
	}
	if err == nil {
		err = p.mark(Commit{id, sha256.Sum256(c), sha256.Sum256(e), false})
	}
	if err != nil {
		return errors.Join(err, p.RecoverLocked())
	}
	return nil
}

// ColdFields always compares to boot, including after multiple hot applies.
func ColdFields(boot, disk Config, before, after Secrets) []string {
	// The form serializes absent collections as empty collections.
	for _, c := range []*Config{&boot, &disk} {
		if len(c.MemoryDisclosure.PersonFamiliarity) == 0 {
			c.MemoryDisclosure.PersonFamiliarity = nil
		}
		if len(c.MemoryDisclosure.ChatMaxLevel) == 0 {
			c.MemoryDisclosure.ChatMaxLevel = nil
		}
		if len(c.Usage.Limits) == 0 {
			c.Usage.Limits = nil
		}
		if len(c.Router.IgnoredSenders) == 0 {
			c.Router.IgnoredSenders = nil
		}
		for _, list := range []*[]string{&c.Identity.Names, &c.Search.Engines, &c.MemoryDisclosure.LockedPeople} {
			if len(*list) == 0 {
				*list = nil
			}
		}
	}
	out := []string{}
	// Only this reflect setting is applied live.
	disk.Reflect.SummaryExtractMemories = boot.Reflect.SummaryExtractMemories
	a, b := reflect.ValueOf(boot), reflect.ValueOf(disk)
	for i := 0; i < a.NumField(); i++ {
		name := a.Type().Field(i).Tag.Get("toml")
		switch name {
		case "stickers", "brain", "autonomy", "schedule", "memory_disclosure":
			continue
		}
		if !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
			out = append(out, name)
		}
	}
	if boot.Autonomy.ApprovalEnabled != disk.Autonomy.ApprovalEnabled {
		out = append(out, "autonomy.approval_enabled")
	}
	if boot.Autonomy.ApprovalExpireDays != disk.Autonomy.ApprovalExpireDays {
		out = append(out, "autonomy.approval_expire_days")
	}
	if boot.Brain.Slots != disk.Brain.Slots {
		out = append(out, "brain.slots")
	}
	if before.OneBotToken != after.OneBotToken {
		out = append(out, ".env.ONEBOT_TOKEN")
	}
	if before.ClaudeIssuedAt != after.ClaudeIssuedAt {
		out = append(out, ".env.CLAUDE_TOKEN_ISSUED_AT")
	}
	hot := map[string]bool{"GEMINI_API_KEY": true}
	for _, c := range []Config{boot, disk} {
		for _, api := range c.Brain.API {
			hot[api.APIKeyEnv] = true
		}
	}
	for _, k := range []string{boot.Embedding.APIKeyEnv, disk.Embedding.APIKeyEnv, "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "ALL_PROXY", "WEBUI_TOKEN", "http_proxy", "https_proxy", "no_proxy", "all_proxy"} {
		delete(hot, k)
	}
	seen := map[string]bool{}
	for _, keys := range []map[string]Secret{before.APIKeys, after.APIKeys} {
		for k := range keys {
			if !seen[k] && !hot[k] && before.APIKey(k) != after.APIKey(k) {
				out = append(out, fmt.Sprintf(".env.%s", k))
			}
			seen[k] = true
		}
	}
	sort.Strings(out)
	return out
}

// ReadConfig also works in ctl/health processes that cannot open .env.
func (p Pair) ReadConfig() (Config, error) {
	lock, err := p.Lock()
	if err != nil {
		return Config{}, err
	}
	defer lock.Close()
	m, err := p.marker()
	if err != nil {
		return Config{}, err
	}
	path := p.ConfigPath
	if m.Pending {
		path, _ = p.backups()
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	return decodeConfig(path, raw)
}
