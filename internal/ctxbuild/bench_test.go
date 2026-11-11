package ctxbuild

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// 评审 M-03：积压几百、几千条时取舍（Plan）的本地成本。用假的 Digester，不含模型调用。
//
//	go test ./internal/ctxbuild -run xxx -bench PlanBacklog -benchmem
func BenchmarkPlanBacklog(b *testing.B) {
	for _, n := range []int{300, 3000} {
		b.Run(itoa(int64(n)), func(b *testing.B) {
			ctx := context.Background()
			dir := b.TempDir()
			db, err := store.Open(ctx, filepath.Join(dir, "a.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			cfg := DefaultConfig()
			now := time.Date(2026, 11, 8, 21, 4, 0, 0, time.Local)
			bd := New(db, cfg, core.Identity{SelfQQ: self, MaintainerQQ: maint}, fixedClock{now})
			bd.SetDigester(&fakeDigester{text: sample})
			g := core.GroupChat(30001)
			var last int64
			_ = db.Write(ctx, func(tx *store.Tx) error {
				if _, err := tx.EnsureChat(ctx, g, core.ChatGroup, "群", now); err != nil {
					return err
				}
				for i := 0; i < n; i++ {
					text := "第" + itoa(int64(i)) + "条消息，" + strings.Repeat("内容", 20)
					last, _, err = tx.InsertMessage(ctx, store.Message{Chat: g, PlatformID: "p" + itoa(int64(i)), Sender: core.QQPerson(int64(20001 + i%5)), SenderName: "群友",
						Origin: "realtime", Kind: core.KindChat, Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": text}}}, Text: text,
						PlatformTime: now.Add(-time.Minute), ReceivedAt: now})
					if err != nil {
						return err
					}
				}
				return nil
			})
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				pl, err := bd.Plan(ctx, BuildSpec{Att: "att_" + itoa(int64(i)), Ses: "ses_1", NewSession: true, Chat: g, FromSeq: 0, ToSeq: last, Triggers: []int64{last}})
				if err != nil || !pl.NeedDigest {
					b.Fatal(err)
				}
				if _, err := bd.Compose(ctx, pl); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
