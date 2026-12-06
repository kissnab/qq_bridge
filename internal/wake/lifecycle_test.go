package wake

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/relations"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

type zeroRunsBrain struct{}

func (zeroRunsBrain) Run(context.Context, brain.RunSpec) brain.Result {
	return brain.Result{ErrorClass: brain.ErrConfig}
}

func TestRunnerErrorBeforeSpawn(t *testing.T) {
	f := setup(t)
	f.o.d.Brain = zeroRunsBrain{}
	r := f.enqueue(f.msg("在吗"))
	w, _, _ := store.Get[store.Wake](f.ctx, f.db, "wak_id = ?", r.Wake)
	w.RangeToSeq = 1
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("运行器启动前配置错误导致 panic：%v", p)
		}
	}()
	f.o.attempt(f.ctx, w, 1, "att_early", f.o.rt.Snapshot())
}

func TestRecoverSettlesOrphanReservation(t *testing.T) {
	f := setup(t)
	_, err := f.o.d.Ledger.Begin(f.ctx, "att_published", usage.ScopePrivate, 1000, true)
	if err != nil {
		t.Fatal(err)
	}
	err = f.db.Write(f.ctx, func(tx *store.Tx) error {
		return store.Insert(f.ctx, tx, &store.Attempt{ID: "att_published", State: "succeeded", Delivery: "spawned", StartedAt: time.Now()})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.o.Recover(f.ctx); err != nil {
		t.Fatal(err)
	}
	r, _, _ := store.Get[store.Reservation](f.ctx, f.db, "att_id = ?", "att_published")
	if r.State == "open" {
		t.Fatal("已发布尝试在结算前中断，Recover 后仍留下 open 预留")
	}
}

func TestRelationsCallbackOutsideWriteLock(t *testing.T) {
	f := setup(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "people"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "people", "20001.md"), []byte("invalid header"), 0600); err != nil {
		t.Fatal(err)
	}
	f.o.d.Builder.SetRelations(relations.New(dir, func(relations.Problem) {
		// app.Build 的同步 onInvalid 调用 Alerter.Open，后者同样调用 DB.Write。
		_ = f.db.Write(f.ctx, func(*store.Tx) error { return nil })
	}, nil))
	_, sysHash, parts, err := f.o.d.Builder.System()
	if err != nil {
		t.Fatal(err)
	}
	err = f.db.Write(f.ctx, func(tx *store.Tx) error {
		if err := store.Insert(f.ctx, tx, &store.Session{ID: "ses_rel", Chat: f.chat, Provider: "claude", State: "active", Model: f.o.model(f.ctx, f.o.rt.Snapshot()), SystemHash: sysHash, SystemParts: []byte(`{}`), ModelUsage: []byte(`{}`), ClaudeSessionID: "cs", OpenedAt: time.Now(), LastUsedAt: time.Now()}); err != nil {
			return err
		}
		return store.Insert(f.ctx, tx, &store.Injection{SesID: "ses_rel", Kind: relations.KindPerson, Key: "qq:20001", Ref: "ver_old", Outcome: "included", At: time.Now()})
	})
	if err != nil {
		t.Fatal(err)
	}
	err = f.db.Write(f.ctx, func(tx *store.Tx) error {
		snap := f.o.rt.Snapshot()
		_, _, _, err := f.o.chooseSession(f.ctx, tx, f.chat, snap.Provider, f.o.model(f.ctx, snap), sysHash, parts)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
