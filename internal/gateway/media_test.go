package gateway

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestTextMediaDelivery(t *testing.T) {
	for _, mode := range []string{"ok", "recall", "disabled", "budget_closing"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			db, err := store.Open(ctx, filepath.Join(t.TempDir(), "gateway.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			g := New(db, nil, nil)
			chat := core.GroupChat(10)
			now := time.Now()
			var seq int64
			if err := db.Write(ctx, func(tx *store.Tx) error {
				if _, err := tx.EnsureChat(ctx, chat, core.ChatGroup, "", now); err != nil {
					return err
				}
				if _, _, err := tx.SetChatStatus(ctx, chat, store.ChatActive, "test", now); err != nil {
					return err
				}
				var err error
				seq, _, err = tx.InsertMessage(ctx, store.Message{Chat: chat, PlatformID: "a", Kind: core.KindChat,
					Sender: core.QQPerson(23), Origin: "realtime", PlatformTime: now, ReceivedAt: now})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			msg := fmt.Sprintf("msg:%d", seq)
			const summary = "<video_summary>secret</video_summary>"
			tool := ToolDef{Name: "view_video", Timeout: 5 * time.Second, Handler: func(ctx context.Context, _ Call) (Result, error) {
				item := Item{Text: summary, Media: true, Sources: []string{msg, "med:med_1", msg}}
				err := db.Write(ctx, func(tx *store.Tx) error {
					switch mode {
					case "recall":
						_, err := store.Update[store.Message](ctx, tx, map[string]any{"recalled_at": store.Ms(now)}, "msg_seq=?", seq)
						return err
					case "disabled":
						_, _, err := tx.SetChatStatus(ctx, chat, store.ChatDisabled, "test", now)
						return err
					}
					return nil
				})
				return Result{Items: []Item{item}}, err
			}}
			checked := false
			spec := OpenSpec{Att: "att_a", Ses: "ses_a", Wak: "wak_a", Chat: chat, Kind: "chat_private",
				VisibilityTx: func(ctx context.Context, tx *store.Tx, k core.ChatKey, sources []string) error {
					checked = true
					if k != chat || strings.Join(sources, ",") != msg+",med:med_1,"+msg {
						t.Errorf("sources %v", sources)
					}
					c, found, err := tx.GetChat(ctx, k)
					if err != nil || !found || c.Status != store.ChatActive {
						return errors.New("inactive")
					}
					m, err := tx.GetMessage(ctx, seq)
					if err != nil || !m.RecalledAt.IsZero() {
						return errors.New("recalled")
					}
					return nil
				}}
			if mode == "budget_closing" {
				spec.Usage = &stubReserver{}
			}
			a := &attempt{spec: spec, perTool: make(map[string]int)}
			got, images, isErr := g.call(ctx, a, tool, []byte("{}"))
			if len(images) != 0 || checked != (mode != "budget_closing") {
				t.Fatal(images, checked)
			}
			calls, err := store.List[store.ToolCall](ctx, db, "", 0, "")
			if err != nil || len(calls) != 1 {
				t.Fatal(calls, err)
			}
			injs, err := store.List[store.Injection](ctx, db, "id", 0, "ses_id=? AND kind='tool_media'", spec.Ses)
			if err != nil {
				t.Fatal(err)
			}
			exposures, err := store.List[store.SessionExposure](ctx, db, "", 0, "ses_id=?", spec.Ses)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "ok" {
				if got != summary || isErr || len(injs) != 2 || injs[0].Key != msg || injs[1].Key != "med:med_1" ||
					len(exposures) != 1 || exposures[0].SourceType != "media" || exposures[0].SourceChat != chat || "msg:"+exposures[0].SourceRef != msg {
					t.Fatal(got, injs, exposures)
				}
				return
			}
			if len(injs)+len(exposures) != 0 || strings.Contains(got, "secret") {
				t.Fatal(got, injs, exposures)
			}
			if mode == "budget_closing" {
				if !isErr || got != controlText[CtlBudgetClosing] || calls[0].Status != mode {
					t.Fatal(got, calls)
				}
			} else if got != controlText[CtlNotFound] || calls[0].Status != "denied" || calls[0].Reason != "MEDIA_NOT_VISIBLE" {
				t.Fatal(got, calls)
			}
		})
	}
}

func TestMediaSourcesFollowTokenLimit(t *testing.T) {
	g := &Gateway{}
	item := Item{Text: "abcdef", Media: true, Sources: []string{"msg:2"}}
	for _, items := range [][]Item{{item}, {{Text: "ab", Sources: []string{"msg:1"}}, item}} {
		p, _, _ := g.buildPayload(context.Background(), OpenSpec{}, items, 2, &store.ToolCall{})
		if len(items) == 1 && (p.mediaTextCount != 1 || strings.Join(p.mediaSources, "") != "msg:2") ||
			len(items) == 2 && (p.mediaTextCount != 0 || len(p.mediaSources) != 0) {
			t.Fatal(p)
		}
	}
}

func TestMixedMediaExposureCompleteness(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "mixed.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	ses := store.Session{ID: "ses_mix", Chat: core.GroupChat(30), State: "active", ExposureComplete: true,
		SystemParts: []byte("{}"), ModelUsage: []byte("{}"), OpenedAt: now}
	var msg string
	if err := db.Write(ctx, func(tx *store.Tx) error {
		if err := store.Insert(ctx, tx, &ses); err != nil {
			return err
		}
		seq, _, err := tx.InsertMessage(ctx, store.Message{Chat: ses.Chat, PlatformID: "a", Sender: core.QQPerson(22),
			Kind: core.KindChat, Origin: "realtime", PlatformTime: now, ReceivedAt: now})
		msg = fmt.Sprintf("msg:%d", seq)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	g := New(db, nil, nil)
	a := &attempt{spec: OpenSpec{Ses: ses.ID, Att: "att_mix", Chat: ses.Chat, Kind: "chat"}, perTool: make(map[string]int)}
	tool := ToolDef{Name: "test_mixed", Timeout: time.Second, Handler: func(context.Context, Call) (Result, error) {
		return Result{Items: []Item{
			{Image: &ImagePart{Data: []byte("jpg"), MIME: "image/jpeg"}, Sources: []string{msg}},
			{Media: true, Text: "summary", Sources: []string{msg, msg}},
			{Media: true, Text: "no message", Sources: []string{"med:med_x"}},
		}}, nil
	}}
	if _, images, failed := g.call(ctx, a, tool, []byte("{}")); failed || len(images) != 1 {
		t.Fatal(failed, images)
	}
	rows, err := store.List[store.SessionExposure](ctx, db, "source_type", 0, "ses_id=?", ses.ID)
	if err != nil || len(rows) != 2 || rows[0].SourceType != "image" || rows[1].SourceType != "media" {
		t.Fatal(rows, err)
	}
	if got, ok, err := store.Get[store.Session](ctx, db, "ses_id=?", ses.ID); err != nil || !ok || got.ExposureComplete {
		t.Fatal(got, err)
	}
}
