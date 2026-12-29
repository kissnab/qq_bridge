// Package reflect 实现会话摘要、按业务日冻结的双阶段复盘和阅读版导出。
package reflect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/wake"
)

type Deps struct {
	DB *store.DB
	Config config.Config
	Clock core.Clock
	Scheduler *scheduler.Scheduler
	Memory *memory.Service
	Digest ctxbuild.Digester
	Brain wake.Brain
	Gateway wake.ToolGateway
	Ledger *usage.Ledger
	Runtime *wake.RuntimeStore
	Gate func(context.Context, string) error
	Slot func(context.Context) (func(), error)
	FreeSlot func(context.Context) (func(), error)
	OnFamiliarityPublished func(context.Context)
	AttentionList func(context.Context, store.Querier, string) ([]store.AttentionState, error)
}

type Service struct {
	Deps
	dir string
	exportMu, runMu sync.Mutex
	summarySlot chan struct{}
	summaryFailures map[string]summaryFailure // 仅持有 summarySlot 时访问
	rename func(string, string) error
}

func New(d Deps) *Service {
	if d.Clock == nil {
		d.Clock = core.SystemClock{}
	}
	if d.Scheduler == nil {
		d.Scheduler = scheduler.New(d.DB, d.Clock, nil)
	}
	if d.Memory == nil {
		d.Memory = memory.New(d.DB, memory.DefaultConfig(), nil, d.Clock, nil)
	}
	return &Service{Deps: d, summarySlot: make(chan struct{}, 1), summaryFailures: make(map[string]summaryFailure), dir: filepath.Join(d.Config.Paths.Data, d.Config.Reflect.ExportDir), rename: os.Rename}
}

func (s *Service) cfg() config.Config {
	if s.Runtime != nil {
		return s.Runtime.Config()
	}
	return s.Config
}

func (s *Service) acquireRuntime() (wake.RuntimeSnapshot, func()) {
	if s.Runtime != nil {
		return s.Runtime.Acquire()
	}
	return s.runtime(), func() {}
}

func (s *Service) runtime() wake.RuntimeSnapshot {
	if s.Runtime != nil {
		return s.Runtime.Snapshot()
	}
	return wake.RuntimeSnapshot{Provider: "claude", ModelChat: s.Config.Brain.Claude.ModelChat, ModelChatLow: s.Config.Brain.Claude.ModelChatLow, ModelDigest: s.Config.Brain.Claude.ModelDigest}
}

func (s *Service) ScheduleTransientSummaryTx(ctx context.Context, tx *store.Tx, o store.Outbox) error {
	if o.Source != "reply" || o.SesID == "" || o.State != store.OutSent {
		return nil
	}
	ses, ok, err := store.Get[store.Session](ctx, tx, "ses_id=?", o.SesID)
	if err != nil || !ok || ses.State != "closed" || ses.CloseReason != "transient_chat_check" {
		return err
	}
	return s.ScheduleSummary(ctx, tx, ses.ID)
}

func (s *Service) ScheduleSummary(ctx context.Context, tx *store.Tx, ses string) error {
	_, err := s.Scheduler.Schedule(ctx, tx, scheduler.JobSpec{Kind: core.JobSummarize, DedupeKey: "summarize:" + ses,
		OnExists: scheduler.Keep, Payload: ses, DueAt: s.Clock.Now(), CreatedBy: "08"})
	return err
}

func (s *Service) scheduleExport(ctx context.Context, tx *store.Tx) error {
	_, err := s.Scheduler.Schedule(ctx, tx, scheduler.JobSpec{Kind: core.JobMindExport, DedupeKey: core.JobMindExport,
		OnExists: scheduler.Earlier, DueAt: s.Clock.Now(), CreatedBy: "08"})
	return err
}

func (s *Service) Changed(ctx context.Context, tx *store.Tx) error {
	st, ok, err := store.Get[store.MindExportState](ctx, tx, "id=1")
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("缺少导出水位")
	}
	if _, err = store.Update[store.MindExportState](ctx, tx, map[string]any{"current_rev": st.CurrentRev + 1}, "id=1"); err != nil {
		return err
	}
	return s.scheduleExport(ctx, tx)
}

func decision(ctx context.Context, tx *store.Tx, id string, reason core.ReasonCode) error {
	return tx.InsertDecision(ctx, store.Decision{Module: "08", SubjectType: "session", SubjectID: id, Outcome: "skipped", Reason: reason})
}
