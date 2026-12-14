package app

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
)

// retentionDays 是 00 §4.4 的保留期 [初始值]：raw_events、尝试日志、终态任务。
const retentionDays = 30

// retention 是 retention 任务（09 §4.1）：只删到期的。
func (a *App) retention() scheduler.Handler {
	return scheduler.Handler{Kind: "retention", DailyAt: "04:30", Timeout: 10 * time.Minute, Run: func(ctx context.Context, _ store.Job) error {
		cut := time.Now().AddDate(0, 0, -retentionDays)
		var raw, jobs int64
		err := a.DB.Write(ctx, func(tx *store.Tx) error {
			var err error
			if raw, err = store.Delete[store.RawEvent](ctx, tx, "received_at < ?", store.Ms(cut)); err != nil {
				return err
			}
			jobs, err = store.Delete[store.Job](ctx, tx, "state IN ? AND ended_at > 0 AND ended_at < ?", []string{"done", "failed", "expired", "cancelled"}, store.Ms(cut))
			return err
		})
		if err != nil {
			return err
		}
		// 尝试日志：data/wakes/<唤醒>/<尝试>，按目录的修改时间
		root := filepath.Join(a.Cfg.Paths.Data, "wakes")
		ents, _ := os.ReadDir(root)
		logs := 0
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			if info, err := e.Info(); err == nil && info.ModTime().Before(cut) {
				if os.RemoveAll(filepath.Join(root, e.Name())) == nil {
					logs++
				}
			}
		}
		if a.Replay != nil {
			a.Replay.Cleanup(time.Now()) // 回放空间的目录保留 30 天（11 §8）
		}
		if a.Media != nil {
			if n, err := a.Media.Cleanup(ctx, time.Now()); err != nil {
				a.log.Error("清理过期图片失败", "err", err)
			} else if n > 0 {
				a.log.Info("清理过期图片", "module", "10", "count", n)
			}
		}
		a.log.Info("清理到期数据", "module", "09", "raw_events", raw, "jobs", jobs, "attempt_logs", logs)
		return nil
	}}
}

// sessionSweep 是 session_sweep 任务（03 §6.4），每 5 分钟。
func (a *App) sessionSweep() scheduler.Handler {
	return scheduler.Handler{Kind: "session_sweep", Every: 5 * time.Minute, Run: func(ctx context.Context, _ store.Job) error {
		return a.Wake.SweepSessions(ctx)
	}}
}

// vectorSync 是 vector_sync 后台任务（07 §4.2），每 5 分钟为新发布记忆补建向量。
func (a *App) vectorSync() scheduler.Handler {
	return scheduler.Handler{Kind: core.JobVectorSync, Every: 5 * time.Minute, Timeout: 5 * time.Minute, Run: func(ctx context.Context, _ store.Job) error {
		if a.Memory == nil {
			return nil
		}
		n, err := a.Memory.SyncVectors(ctx)
		if err != nil {
			a.log.Warn("后台补建记忆向量失败（检索自动退回纯 FTS5）", "module", "07", "err", err)
			return nil
		}
		if n > 0 {
			a.log.Info("后台补建记忆向量完成", "module", "07", "count", n)
		}
		return nil
	}}
}

// 周期触发与按天重试分离，防止重试跨日后改变截止点。
func (a *App) registerReflectJobs() {
	a.Sched.Register(a.Reflect.SummaryHandler())
	a.Sched.Register(scheduler.Handler{Kind: core.JobReflectionDaily, DailyAt: a.Cfg.Reflect.CutoffTime, Run: a.Reflect.Daily})
	a.Sched.Register(scheduler.Handler{Kind: core.JobReflection, Timeout: 13*time.Minute, MaxAttempts: 3, Run: a.Reflect.RunJob})
	a.Sched.Register(scheduler.Handler{Kind: core.JobMindExport, Timeout: 5*time.Minute, Run: a.Reflect.ExportJob})
}
