package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

func openTest(t *testing.T) *DB {
	t.Helper()
	db, err := Open(context.Background(), filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestMigrateIdempotentAndVersion(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agent.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	v, err := db.SchemaVersion(ctx)
	if err != nil || v != LatestVersion() || v < 1 {
		t.Fatalf("version=%d err=%v", v, err)
	}
	db.Close()
	db, err = Open(ctx, path) // 再次打开不重复迁移
	if err != nil {
		t.Fatal(err)
	}
	// 数据库版本高于程序：拒绝（00 §4.2）
	if err := db.Write(ctx, func(tx *Tx) error {
		_, err := tx.exec(ctx, `INSERT INTO schema_version VALUES(9999,'future',0)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(ctx, path); err == nil {
		t.Fatal("expected ErrSchemaNewer")
	}
}

func TestInsertMessageUniqueAndFTS(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	chat := core.GroupChat(100)
	now := time.Now()
	m := Message{Chat: chat, PlatformID: "42", Sender: core.QQPerson(7), Origin: "realtime", Text: "明天去考试吗", PlatformTime: now, ReceivedAt: now}
	var s1, s2 int64
	var c1, c2 bool
	err := db.Write(ctx, func(tx *Tx) error {
		var err error
		if s1, c1, err = tx.InsertMessage(ctx, m); err != nil {
			return err
		}
		s2, c2, err = tx.InsertMessage(ctx, m)
		return err
	})
	if err != nil || !c1 || c2 || s1 != s2 {
		t.Fatalf("s1=%d c1=%v s2=%d c2=%v err=%v", s1, c1, s2, c2, err)
	}
	got, err := db.SearchText(ctx, chat, "考试", 10)
	if err != nil || len(got) != 1 || got[0] != s1 {
		t.Fatalf("search=%v err=%v", got, err)
	}
	// 其他会话查不到
	if got, _ := db.SearchText(ctx, core.GroupChat(200), "考试", 10); len(got) != 0 {
		t.Fatal("cross-chat search")
	}
	// 改为系统消息后不在搜索结果中
	if err := db.Write(ctx, func(tx *Tx) error { return tx.SetKind(ctx, s1, core.KindSystemSuspect) }); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.SearchText(ctx, chat, "考试", 10); len(got) != 0 {
		t.Fatal("suspect message searchable")
	}
}

func TestAdmissionIntervals(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	chat := core.GroupChat(300)
	t0 := time.UnixMilli(1_000_000_000_000)
	err := db.Write(ctx, func(tx *Tx) error {
		if _, err := tx.EnsureChat(ctx, chat, core.ChatGroup, "", t0); err != nil {
			return err
		}
		if _, _, err := tx.SetChatStatus(ctx, chat, ChatActive, "test", t0.Add(10*time.Minute)); err != nil {
			return err
		}
		if _, _, err := tx.SetChatStatus(ctx, chat, ChatDisabled, "test", t0.Add(20*time.Minute)); err != nil {
			return err
		}
		_, c, err := tx.SetChatStatus(ctx, chat, ChatActive, "test", t0.Add(30*time.Minute))
		if c.Epoch != 3 {
			t.Errorf("epoch=%d", c.Epoch)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		min  int
		want bool
	}{{5, false}, {10, true}, {15, true}, {20, false}, {25, false}, {30, true}, {90, true}}
	_ = db.Write(ctx, func(tx *Tx) error {
		for _, c := range cases {
			got, err := tx.InAdmission(ctx, chat, t0.Add(time.Duration(c.min)*time.Minute))
			if err != nil || got != c.want {
				t.Errorf("t+%dm got=%v want=%v err=%v", c.min, got, c.want, err)
			}
		}
		s, ok, _ := tx.GetSync(ctx, chat)
		if !ok || !s.VerifiedTime.Equal(t0.Add(30*time.Minute)) {
			t.Errorf("verified=%v", s.VerifiedTime)
		}
		return nil
	})
}

func TestUnregisteredReasonRejected(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	err := db.Write(ctx, func(tx *Tx) error {
		return tx.InsertDecision(ctx, Decision{Module: "x", Outcome: "y", Reason: "NOT_A_REASON"})
	})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestBigrams(t *testing.T) {
	if got := Bigrams("明天Go考试!"); got != "明天 go 考试" {
		t.Fatalf("got %q", got)
	}
}
