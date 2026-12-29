package ops

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

// Version 是 bridge 的版本，构建时用 -ldflags 设置。
var Version = "dev"

// Status 是本地状态文件的内容（12 §4.1）。只有统计数字，不含聊天内容、昵称和群名。
type Status struct {
	UpdatedAt time.Time `json:"updated_at"`
	Versions  struct {
		Bridge string `json:"bridge"`
		Schema int    `json:"schema"`
	} `json:"versions"`
	Channel struct {
		State  string    `json:"state"`
		Since  time.Time `json:"since"`
		Reason string    `json:"reason,omitempty"`
	} `json:"channel"`
	Chats struct {
		Active  int `json:"active"`
		Pending int `json:"pending"`
	} `json:"chats"`
	Queue struct {
		Outbox int `json:"outbox"`
	} `json:"queue"`
	Today struct {
		Received   int `json:"received"`
		SentBySelf int `json:"sent_by_self"`
	} `json:"today"`
	Alerts struct {
		Open  int      `json:"open"`
		Types []string `json:"types,omitempty"`
	} `json:"alerts"`
	Brain struct {
		CheckMode         string                        `json:"chat_check_mode,omitempty"`
		ResolvedRoles     config.ResolvedRoles          `json:"resolved_roles,omitempty"`
		Runtime           *config.LegacyRuntimeOverride `json:"runtime,omitempty"`
		HasLegacyOverride bool                          `json:"has_legacy_override,omitempty"`
		Provider          string                        `json:"provider,omitempty"`
		Gen               int64                         `json:"gen,omitempty"`
		State             string                        `json:"state,omitempty"`
		ModelChat         string                        `json:"model_chat,omitempty"`
		DigestProvider    string                        `json:"digest_provider,omitempty"`
		DigestModel       string                        `json:"digest_model,omitempty"`
		DigestIndependent bool                          `json:"digest_independent,omitempty"`
	} `json:"brain,omitempty"`
}

// StatusWriter 汇总运行状态并定期写入状态文件。
type StatusWriter struct {
	writeMu sync.Mutex
	db     *store.DB
	path   string
	clock  core.Clock
	log    *slog.Logger
	runtime func(context.Context) (wake.RuntimeSnapshot, string)
	brain  func(context.Context) (provider string, gen int64, state string, modelChat string)
	digest func(context.Context) (provider string, model string, independent bool)
}

// SetRuntime 从同一代快照读取主聊和角色投影。
func (w *StatusWriter) SetRuntime(f func(context.Context) (wake.RuntimeSnapshot, string)) {
	w.runtime = f
}

// SetBrain 设置读取当前活动大脑状态与模型的回调。
func (w *StatusWriter) SetBrain(f func(context.Context) (provider string, gen int64, state string, modelChat string)) {
	w.brain = f
}

// SetDigest 设置读取当前运行时生效概要目标的回调。
func (w *StatusWriter) SetDigest(f func(context.Context) (provider string, model string, independent bool)) {
	w.digest = f
}

// NewStatusWriter 创建 StatusWriter；path 为 data/status.json。
func NewStatusWriter(db *store.DB, path string, clock core.Clock, log *slog.Logger) *StatusWriter {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	return &StatusWriter{db: db, path: path, clock: clock, log: log.With("module", "12")}
}

// Snapshot 实现 StatusSource。
func (w *StatusWriter) Snapshot(ctx context.Context) Status {
	var s Status
	now := w.clock.Now()
	s.UpdatedAt = now
	s.Versions.Bridge = Version
	s.Versions.Schema, _ = w.db.SchemaVersion(ctx)
	st, since, reason, _ := w.db.ChannelState(ctx)
	s.Channel.State, s.Channel.Since, s.Channel.Reason = st, since, reason
	if cs, err := w.db.ListChats(ctx, ""); err == nil {
		for _, c := range cs {
			switch c.Status {
			case store.ChatActive:
				s.Chats.Active++
			case store.ChatPending:
				s.Chats.Pending++
			}
		}
	}
	s.Queue.Outbox, _ = w.db.CountOutbox(ctx, store.OutPending, store.OutSending)
	y, m, d := now.In(time.Local).Date()
	midnight := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	f, t := false, true
	s.Today.Received, _ = w.db.CountMessagesSince(ctx, midnight, &f)
	s.Today.SentBySelf, _ = w.db.CountMessagesSince(ctx, midnight, &t)
	if as, err := w.db.OpenAlerts(ctx); err == nil {
		s.Alerts.Open = len(as)
		seen := map[string]bool{}
		for _, a := range as {
			if !seen[a.Type] {
				seen[a.Type] = true
				s.Alerts.Types = append(s.Alerts.Types, a.Type)
			}
		}
		sort.Strings(s.Alerts.Types)
	}
	if w.runtime != nil {
		snap, state := w.runtime(ctx)
		row := snap.LegacyOverride()
		s.Brain.CheckMode = checkMode(snap.Config())
		s.Brain.Provider, s.Brain.Gen, s.Brain.State, s.Brain.ModelChat = snap.Provider, snap.Gen, state, snap.ModelChat
		s.Brain.Runtime, s.Brain.ResolvedRoles, s.Brain.HasLegacyOverride = &row, snap.ResolvedRoles, snap.HasLegacyOverride()
		dt := wake.ResolveDigestTarget(snap, snap.Config())
		s.Brain.DigestProvider, s.Brain.DigestModel, s.Brain.DigestIndependent = dt.Provider, dt.Model, dt.Independent
	} else if w.brain != nil {
		s.Brain.Provider, s.Brain.Gen, s.Brain.State, s.Brain.ModelChat = w.brain(ctx)
	}
	if w.digest != nil && w.runtime == nil {
		s.Brain.DigestProvider, s.Brain.DigestModel, s.Brain.DigestIndependent = w.digest(ctx)
	}
	return s
}

// Write 写一次状态文件：先写临时文件再改名，读到的总是完整的文件。
func (w *StatusWriter) Write(ctx context.Context) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	b, err := json.MarshalIndent(w.Snapshot(ctx), "", "  ")
	if err != nil {
		return err
	}
	tmp := w.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, w.path)
}

// Run 每隔 every 写一次（12 §4.1：30 秒）。
func (w *StatusWriter) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := w.Write(ctx); err != nil {
			w.log.Error("写状态文件失败", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ReadStatusFile 读取状态文件（离线自检、容器健康检查用）。
func ReadStatusFile(path string) (Status, error) {
	var s Status
	b, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

// CtlRequest、CtlResponse 是本机控制接口的协议：一行 JSON 请求，一行 JSON 响应（12 §2.3）。
type CtlRequest struct {
	Args []string `json:"args"`
}

type CtlResponse struct {
	Stickers *StickerCtlResponse `json:"stickers,omitempty"`
	Publication *wake.PublishResult `json:"publication,omitempty"`
	Discovery *DiscoveryResult `json:"discovery,omitempty"`
	Text   string  `json:"text"`
	Status *Status `json:"status,omitempty"`
}

// ServeCtl 在 Unix 套接字上监听本机命令，权限 600，只在容器内可见。
func (o *Ops) ServeCtl(ctx context.Context, path string, status StatusSource) error {
	_ = os.Remove(path)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return err
	}
	go func() { <-ctx.Done(); ln.Close() }()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			continue
		}
		go func(c net.Conn) {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Minute))
			var req CtlRequest
			if err := json.NewDecoder(io.LimitReader(c, 64<<10)).Decode(&req); err != nil {
				return
			}
			var resp CtlResponse
			if len(req.Args) == 1 && req.Args[0] == "__status" {
				s := status.Snapshot(ctx)
				resp.Status = &s
			} else if len(req.Args) == 2 && (req.Args[0] == "__apply" || req.Args[0] == "__publication") && o.Publication != nil {
				result := o.Publication(ctx, req.Args[1], req.Args[0] == "__publication")
				resp.Publication = &result
			} else if len(req.Args) == 2 && req.Args[0] == "__stickers" && o.stickerCtl != nil {
				var a StickerCtlRequest
				if json.Unmarshal([]byte(req.Args[1]), &a) == nil {
					result := o.stickerCtl(ctx, a)
					resp.Stickers = &result
				}
			} else if len(req.Args) == 2 && req.Args[0] == "__discover_models" && o.Discover != nil {
				result := o.Discover(ctx, req.Args[1])
				resp.Discovery = &result
			} else if len(req.Args) > 0 && strings.HasPrefix(req.Args[0], "__") {
				resp.Text = "内部命令参数无效"
			} else {
				resp.Text = o.Exec(ctx, EntryLocal, req.Args, "ctl")
			}
			_ = json.NewEncoder(c).Encode(resp)
		}(c)
	}
}

// CallCtl 是 bridge ctl 的客户端。
func CallCtl(path string, args []string, timeout time.Duration) (CtlResponse, error) {
	var resp CtlResponse
	c, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return resp, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	if err := json.NewEncoder(c).Encode(CtlRequest{Args: args}); err != nil {
		return resp, err
	}
	err = json.NewDecoder(c).Decode(&resp)
	return resp, err
}
