package wake

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"sync/atomic"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// One reference belongs to the published set. Admission takes additional
// references under the DB writer or RuntimeStore.mu, before retirement.
type connection struct {
	driver brain.Driver
	caps brain.Capabilities
	fingerprint string
	refs atomic.Int64
}

func (c *connection) release() {
	if c.refs.Add(-1) == 0 {
		if closer, ok := c.driver.(io.Closer); ok {
			_ = closer.Close()
		}
	}
}

type driverSet struct {
	cfg config.Config
	sec config.Secrets
	drivers map[string]*connection
	revisions map[string]int64 // retain tombstones
	order []string
}

type DriverFactory func(config.Config, config.Secrets, string) brain.Driver

func fingerprint(cfg config.Config, sec config.Secrets, p string) (string, error) {
	prof, _ := cfg.BrainProfileFor(p)
	var fields any
	switch p {
	case "claude":
		fields = []any{prof.Bin, sec.ClaudeToken.Value()}
	case "antigravity":
		a := cfg.Brain.Antigravity
		key := ""
		if a.AuthMode == "api_key" {
			key = sec.GeminiAPIKey.Value()
		}
		fields = []any{prof.Bin, a.AuthMode, a.ProbeURL, key}
	default:
		a := cfg.Brain.API[strings.TrimPrefix(p, "api:")]
		fields = []any{a.Dialect, a.BaseURL, a.ProbeURL, a.Proxy, a.APIKeyEnv, sec.APIKey(a.APIKeyEnv).Value(),
			a.Compat, a.Gemini, a.ExtraHeaders, a.MaxOutputTokens}
	}
	b, err := json.Marshal(fields)
	return fmt.Sprintf("%x", sha256.Sum256(b)), err
}

func (v *driverSet) add(p, fp string, d brain.Driver) {
	c := &connection{driver: d, caps: d.Capabilities(), fingerprint: fp}
	c.refs.Store(1)
	v.drivers[p] = c
	v.revisions[p]++
}

func (v *driverSet) retireExcept(keep *driverSet) {
	for p, c := range v.drivers {
		if keep == nil || keep.drivers[p] != c {
			c.release()
		}
	}
}

func (r *RuntimeStore) prepare(cfg config.Config, sec config.Secrets) (*driverSet, error) {
	old := r.snap.set
	v := &driverSet{cfg: cfg, sec: sec, drivers: map[string]*connection{}, revisions: maps.Clone(old.revisions),
		order: []string{"claude", "antigravity"}}
	for _, name := range cfg.APINames() {
		v.order = append(v.order, "api:"+name)
	}
	for _, p := range v.order {
		fp, err := fingerprint(cfg, sec, p)
		if err != nil {
			v.retireExcept(old)
			return nil, err
		}
		if c := old.drivers[p]; c != nil && c.fingerprint == fp {
			v.drivers[p] = c
			continue
		}
		d := r.factory(cfg, sec, p)
		if d == nil || d.Name() != p {
			v.retireExcept(old)
			return nil, errors.New("驱动构造失败")
		}
		v.add(p, fp, d)
	}
	for p := range old.drivers {
		if v.drivers[p] == nil {
			v.revisions[p]++
		}
	}
	return v, nil
}

// ConfigurePublication is called once before Init.
func (r *RuntimeStore) ConfigurePublication(pair config.Pair, sec config.Secrets, id string, factory DriverFactory) {
	r.pair, r.bootSecrets, r.factory = pair, sec, factory
	r.last = PublishResult{OpID: id, SavedID: id, Applied: true, ColdFields: []string{}}
}

func (s RuntimeSnapshot) Config() config.Config {
	if s.set == nil {
		return config.Config{}
	}
	return s.set.cfg
}

func (s RuntimeSnapshot) Credentials() config.Secrets {
	if s.set == nil {
		return config.Secrets{}
	}
	sec := s.set.sec
	sec.APIKeys = maps.Clone(sec.APIKeys)
	return sec
}

func (s RuntimeSnapshot) Revision(p string) int64 {
	if s.set == nil {
		return 0
	}
	return s.set.revisions[p]
}

func (s RuntimeSnapshot) Driver(p string) brain.Driver {
	if s.set != nil && s.set.drivers[p] != nil {
		return s.set.drivers[p].driver
	}
	return nil
}

func (s RuntimeSnapshot) identity(p string) string {
	if s.Driver(p) == nil {
		return ""
	}
	return fmt.Sprintf("%s/%d", s.set.drivers[p].fingerprint, s.Revision(p))
}

func (s RuntimeSnapshot) Allows(p string) bool {
	prof, ok := s.Config().BrainProfileFor(p)
	return ok && prof.AllowProd
}

func (s RuntimeSnapshot) Capabilities(p string) brain.Capabilities {
	if s.Driver(p) != nil {
		return s.set.drivers[p].caps
	}
	if s.set != nil && len(s.set.drivers) != 0 {
		return brain.Capabilities{}
	}
	return defaultCapabilities()
}

func (s RuntimeSnapshot) retain(names ...string) func() {
	var held []*connection
	if s.set != nil {
		if len(names) == 0 {
			names = s.set.order
		}
		for _, p := range uniqueStrings(names...) {
			if c := s.set.drivers[p]; c != nil {
				c.refs.Add(1)
				held = append(held, c)
			}
		}
	}
	return func() {
		for _, c := range held {
			c.release()
		}
	}
}

func (r *RuntimeStore) Acquire(names ...string) (RuntimeSnapshot, func()) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s := r.withRoles(r.snap)
	return s, s.retain(names...)
}

type PublishResult struct {
	OpID string `json:"op_id"`
	SavedID string `json:"saved_id"`
	Gen int64 `json:"gen"`
	Applied bool `json:"applied"`
	RestartNeeded bool `json:"restart_needed"`
	ColdFields []string `json:"cold_fields"`
	Summary string `json:"summary"`
	Error string `json:"error,omitempty"`
}

var (
	errGenerationConflict = errors.New("大脑运行版本冲突")
	errInFlight = errors.New("正在进行探测或检查，请稍后再试")
	errRuntimeWrite = errors.New("大脑运行状态提交失败")
)

// No reader takes publishMu from a DB transaction. Timeout retries reuse the
// same result, including failures, without rolling back a later disk save.
func (r *RuntimeStore) Apply(ctx context.Context, id string, query bool) PublishResult {
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	if len(id) > 128 || !query && r.factory == nil {
		return PublishResult{OpID: id, Gen: r.snap.Gen, RestartNeeded: true, Error: "发布入口未配置或操作 ID 无效"}
	}
	if id == "" && query {
		out := r.last
		out.Gen = r.snap.Gen
		return out
	}
	if result, ok := r.results[id]; ok {
		return result
	}
	if query || id == "" {
		return PublishResult{OpID: id, Gen: r.snap.Gen, RestartNeeded: true, Error: "没有该操作记录"}
	}
	_, _ = r.change(ctx, "", ModelOverrides{}, true, "reload", id)
	return r.results[id]
}

func (r *RuntimeStore) change(ctx context.Context, target string, overrides ModelOverrides, force bool, by, id string) (RuntimeSnapshot, error) {
	old := r.snap.set
	v := old
	result := PublishResult{OpID: id, Gen: r.snap.Gen, RestartNeeded: true, ColdFields: []string{}, Error: "配置或提交版本校验失败"}
	if id == "" {
		result.OpID = core.NewID("op")
	}
	defer func() {
		r.results[result.OpID] = result
		if result.Applied || by == "reload" && (id == "" || result.SavedID == id) {
			r.last = result
		}
	}()
	if r.factory != nil {
		cfg, sec, saved, err := r.pair.Load(id)
		if err != nil {
			return RuntimeSnapshot{}, err
		}
		result.SavedID = saved
		result.ColdFields = config.ColdFields(r.cfg, cfg, r.bootSecrets, sec)
		hot := r.cfg
		hot.Autonomy = cfg.Autonomy
		hot.Autonomy.ApprovalEnabled = r.cfg.Autonomy.ApprovalEnabled
		hot.Autonomy.ApprovalExpireDays = r.cfg.Autonomy.ApprovalExpireDays
		hot.Stickers = cfg.Stickers
		hot.Schedule = cfg.Schedule
		hot.MemoryDisclosure = cfg.MemoryDisclosure
		hot.Reflect.SummaryExtractMemories = cfg.Reflect.SummaryExtractMemories
		hot.Brain = cfg.Brain
		hot.Brain.Slots = r.cfg.Brain.Slots
		if err := hot.Validate(); err != nil {
			return RuntimeSnapshot{}, err
		}
		v, err = r.prepare(hot, sec)
		if err != nil {
			return RuntimeSnapshot{}, err
		}
	}
	if by == "reload" {
		target = normalizeProvider(v.cfg.Brain.Provider)
		if v.cfg.Brain.Roles.IsExplicit() {
			target = v.cfg.Brain.Roles.Chat.Provider
			overrides.Chat = v.cfg.Brain.Roles.Chat.Model
		}
	} else if target == "" {
		target = r.snap.Provider
	}
	s, err := r.publish(ctx, v, target, overrides, force, by, result.OpID)
	if err != nil {
		v.retireExcept(old)
		result.Error = "驱动未注册、未就绪或未开启生产授权"
		for _, cause := range []error{errInFlight, errGenerationConflict, errRuntimeWrite} {
			if errors.Is(err, cause) {
				result.Error = cause.Error()
				break
			}
		}
		return RuntimeSnapshot{}, err
	}
	result.Gen, result.Applied, result.Error = s.Gen, true, ""
	result.RestartNeeded = len(result.ColdFields) != 0
	result.Summary = fmt.Sprintf("主聊 %s/%s，%d 个连接", s.Provider, s.ModelChat, len(v.drivers))
	s.Publication = &result
	return s, nil
}

// Gen uniquely identifies the complete revision table. Compare inside the
// ledger write, never against an earlier in-memory read.
func (s RuntimeSnapshot) WindowFence(p string) func(context.Context, *store.Tx) bool {
	gen, revision := s.Gen, s.Revision(p)
	bound := s.set != nil && len(s.set.drivers) != 0
	return func(ctx context.Context, tx *store.Tx) bool {
		if gen == 0 {
			return true
		}
		row, ok, err := store.Get[store.BrainRuntime](ctx, tx, "id = 1")
		return err == nil && ok && row.Gen == gen && (!bound || revision != 0)
	}
}
