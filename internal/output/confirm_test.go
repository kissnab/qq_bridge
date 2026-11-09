package output

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ingest"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestConfirmedReplyRestoresSuspect(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	p := ingest.New(ingest.Deps{DB: db, Identity: cfg.IdentityInfo(), Config: cfg})
	s := New(db, nil, p, cfg.IdentityInfo(), cfg, nil, nil)
	now := time.Now()
	o := store.Outbox{ID: "out_reply", Source: "reply", Chat: core.PrivateChat(maintQQ), Kind: "text", Text: "真实回复", State: store.OutSending, SendStartedAt: now, PublishedAt: now, ExpiresAt: now.Add(time.Minute)}
	var seq int64
	err = db.Write(ctx, func(tx *store.Tx) error {
		if err := tx.InsertOutbox(ctx, o); err != nil {
			return err
		}
		var err error
		seq, _, err = tx.InsertMessage(ctx, store.Message{Chat: o.Chat, PlatformID: "123", FromSelf: true, Kind: core.KindSystemSuspect, Text: o.Text, PlatformTime: now, ReceivedAt: now})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	s.succeeded(ctx, o, []core.Segment{{Type: "text", Data: map[string]any{"text": o.Text}}}, "123", false)
	m, err := db.GetMessage(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := store.Count[store.HeldMessage](ctx, db, "chat = ? AND msg_seq = ?", string(o.Chat), seq)
	if m.Kind != core.KindChat || m.OutID != o.ID || n != 1 {
		t.Fatalf("确认后 kind=%s out=%s held=%d，期望 chat、关联回复并登记补入", m.Kind, m.OutID, n)
	}
}

func TestTextImageConcurrent(t *testing.T) {
	font := "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf" // 评审 C-05：共享的 font.Face 不能并发使用；需要 -race
	if _, err := os.Stat(font); err != nil {
		t.Skip("没有 DejaVu 字体")
	}
	ti, err := NewTextImage(font, font)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 3; j++ {
				_, err := ti.Render("Title", strings.Repeat("A regular long reply with several words. ", 10))
				if err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
}
