package ops

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/store"
)

type fixedClock time.Time

func (c fixedClock) Now() time.Time { return time.Time(c) }

// 令牌在 30、7、1 天前告警，1 天时立即级（12 §3.2、§6.1）；没有填入日期时提示无法提醒
func TestTokenReminder(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := NewAlerter(db, nil, nil, nil)
	issued := time.Date(2026, 1, 10, 0, 0, 0, 0, time.Local)
	cases := []struct {
		now   time.Time
		key   string
		level string
	}{
		{issued.AddDate(0, 6, 0), "", ""},
		{issued.AddDate(1, 0, -20), "token_expiring:2026-01-10:30", "normal"},
		{issued.AddDate(1, 0, -5), "token_expiring:2026-01-10:7", "normal"},
		{issued.AddDate(1, 0, 0).Add(-12 * time.Hour), "token_expiring:2026-01-10:1", "urgent"},
	}
	for _, c := range cases {
		h := TokenReminder(a, "2026-01-10", fixedClock(c.now))
		if err := h.Run(ctx, store.Job{}); err != nil {
			t.Fatal(err)
		}
		if c.key == "" {
			if n, _ := store.Count[store.Alert](ctx, db, "type = ?", "token_expiring"); n != 0 {
				t.Fatalf("%v: unexpected alert", c.now)
			}
			continue
		}
		al, ok, _ := store.Get[store.Alert](ctx, db, "dedupe_key = ?", c.key)
		if !ok || al.Level != c.level {
			t.Fatalf("%v: %+v", c.now, al)
		}
	}
	_ = TokenReminder(a, "", nil).Run(ctx, store.Job{})
	if _, ok, _ := store.Get[store.Alert](ctx, db, "dedupe_key = ? AND state = ?", "token_issued_unknown", "open"); !ok {
		t.Fatal("no issued-unknown alert")
	}
}
