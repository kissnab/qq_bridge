package output

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	fk "github.com/kissnab/claude_bridge/internal/testing/fakenapcat"
)

// goFonts 用 Go 自带的字体代替 Noto（没有中文字形，只验证流程）。
func goFonts(t *testing.T) *TextImage {
	dir := t.TempDir()
	r, b := filepath.Join(dir, "r.ttf"), filepath.Join(dir, "b.ttf")
	os.WriteFile(r, goregular.TTF, 0o600)
	os.WriteFile(b, gobold.TTF, 0o600)
	ti, err := NewTextImage(r, b)
	if err != nil {
		t.Fatal(err)
	}
	return ti
}

func (e *env) long(title, text string) string {
	e.t.Helper()
	id := core.NewID("out")
	now := time.Now()
	full := text
	if title != "" {
		full = title + "\n\n" + text
	}
	if err := e.db.Write(e.ctx, func(tx *store.Tx) error {
		return store.Insert(e.ctx, tx, &store.Outbox{ID: id, Source: "reply", AttID: core.NewID("att"), Chat: core.PrivateChat(maintQQ), Kind: "long",
			Text: full, LongTitle: title, State: store.OutPending, PublishedAt: now, ExpiresAt: now.Add(time.Minute)})
	}); err != nil {
		e.t.Fatal(err)
	}
	e.s.Kick()
	return id
}

func images(c fk.Call) int {
	b, _ := json.Marshal(c.Params["message"])
	return strings.Count(string(b), `"type":"image"`)
}

// AC-06-08：长内容 3,000 字：一个发送动作；图片保存并指向这条待发消息；她自己的记录里是全文
func TestLongImage(t *testing.T) {
	e := newEnv(t, nil)
	media := t.TempDir()
	e.s.SetTextImage(goFonts(t), media)
	id := e.long("Notes", strings.Repeat("A long paragraph about the trip. ", 90))
	o := e.waitOut(id, store.OutSent)
	calls := e.fake.Calls("send_private_msg")
	if len(calls) != 1 || images(calls[0]) != 1 || len(e.fake.Calls("send_private_forward_msg")) != 0 {
		t.Fatalf("calls %d", len(calls))
	}
	if o.LongMode != "image" || o.MediaIDs == "" {
		t.Fatalf("%+v", o)
	}
	if _, err := os.Stat(filepath.Join(media, o.MediaIDs+".png")); err != nil {
		t.Fatal(err)
	}
	ms := e.maintMsgs()
	if len(ms) != 1 || ms[0].Segments[0].Type != "long" || !strings.Contains(ms[0].Segments[0].Data["text"].(string), "A long paragraph") {
		t.Fatalf("%+v", ms)
	}
}

// AC-06-09 / AC-06-23：字体缺失或渲染失败（放不下两张）：发送前改用合并转发，一次动作，SEND_LONG_IMAGE_FAILED
func TestLongFallbackForward(t *testing.T) {
	for name, ti := range map[string]*TextImage{"no font": nil, "too tall": goFonts(t)} {
		e := newEnv(t, nil)
		e.s.SetTextImage(ti, t.TempDir())
		text := "para one\n\npara two"
		if ti != nil {
			text = strings.Repeat("line\n\n", 600)
		}
		id := e.long("", text)
		o := e.waitOut(id, store.OutSent)
		if len(e.fake.Calls("send_private_forward_msg")) != 1 || len(e.fake.Calls("send_private_msg")) != 0 || o.LongMode != "forward" {
			t.Fatalf("%s: %+v", name, o)
		}
		if n, _ := store.Count[store.Decision](e.ctx, e.db, "subject_id = ? AND reason_code = ?", id, "SEND_LONG_IMAGE_FAILED"); n != 1 {
			t.Fatalf("%s: decision missing", name)
		}
	}
}

// AC-06-25：段落多于 100 个的长内容走转发时，相邻段落合并成不超过 100 个节点，正文不丢
func TestLongForwardNodes(t *testing.T) {
	e := newEnv(t, nil)
	var paras []string
	for i := range 250 {
		paras = append(paras, "p"+string(rune('a'+i%26)))
	}
	id := e.long("", strings.Join(paras, "\n\n"))
	e.waitOut(id, store.OutSent)
	c := e.fake.Calls("send_private_forward_msg")[0]
	nodes := c.Params["messages"].([]any)
	b, _ := json.Marshal(nodes)
	paraCount := strings.Count(string(b), `"text":"p`) + strings.Count(string(b), `\n\np`) // 节点开头的段落 + 合并进节点的段落
	if len(nodes) > 100 || paraCount != 250 {
		t.Fatalf("%d nodes, %d paragraphs", len(nodes), paraCount)
	}
}

// AC-06-20、21：发送接口没有返回，之后来了一条正文相同、未关联的回声：记为候选，不改为 sent，也不关联（06 §5.6 第 6 条）
func TestUnknownCandidate(t *testing.T) {
	e := newEnv(t, func(f *fk.Fake) {
		f.Handle("send_private_msg", func(map[string]any) (any, int, time.Duration, bool) { return nil, 0, 0, true }) // 没有响应
	})
	id := core.NewID("out")
	now := time.Now()
	_ = e.db.Write(e.ctx, func(tx *store.Tx) error {
		return store.Insert(e.ctx, tx, &store.Outbox{ID: id, Source: "reply", AttID: core.NewID("att"), Chat: core.PrivateChat(maintQQ), Kind: "text",
			Text: "**好**", State: store.OutPending, PublishedAt: now, ExpiresAt: now.Add(time.Minute)})
	})
	e.s.Kick()
	e.waitOut(id, store.OutUnknown)
	ev := e.fake.PrivateMessage(maintQQ, "c小姐", fk.Text("好")) // 整理后的文字是“好”
	ev["post_type"], ev["user_id"], ev["target_id"] = "message_sent", selfQQ, maintQQ
	e.fake.Push(ev)
	deadline := time.Now().Add(3 * time.Second)
	for {
		o, _ := e.db.GetOutbox(e.ctx, id)
		if o.CandidateMsgSeq != 0 {
			if o.State != store.OutUnknown || o.Reason != "SEND_UNKNOWN_CANDIDATE" || o.ConfirmClosedAt.IsZero() {
				t.Fatalf("%+v", o)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no candidate: %+v", o)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ms := e.maintMsgs(); len(ms) != 1 || ms[0].OutID != "" {
		t.Fatalf("echo linked: %+v", ms)
	}
}

// 评审 C-12、06 §4.4：长图明确失败并且是图片类失败：改用合并转发，恰好再发一次；结果不明时不换方式、不重发（AC-06-22）
func TestLongImageMediaFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		h        fk.Handler
		state    store.OutState
		forwards int
	}{
		{"media", func(map[string]any) (any, int, time.Duration, bool) {
			return fk.Failure{Wording: "图片上传失败"}, 1200, 0, false
		}, store.OutSent, 1},
		{"timeout", func(map[string]any) (any, int, time.Duration, bool) { return nil, 0, 0, true }, store.OutUnknown, 0},
		{"muted", func(map[string]any) (any, int, time.Duration, bool) {
			return fk.Failure{Wording: "你已被禁言"}, 1200, 0, false
		}, store.OutFailed, 0},
	} {
		e := newEnv(t, func(f *fk.Fake) { f.Handle("send_private_msg", tc.h) })
		e.s.SetTextImage(goFonts(t), t.TempDir())
		id := e.long("Notes", "A paragraph.")
		o := e.waitOut(id, tc.state)
		time.Sleep(200 * time.Millisecond)
		if n := len(e.fake.Calls("send_private_forward_msg")); n != tc.forwards {
			t.Fatalf("%s: forwards %d", tc.name, n)
		}
		if n := len(e.fake.Calls("send_private_msg")); n != 1 {
			t.Fatalf("%s: image sends %d", tc.name, n)
		}
		if tc.name == "media" && o.LongMode != "forward" {
			t.Fatalf("%s: %+v", tc.name, o)
		}
	}
}

func TestMarkdownAttentionNeverSent(t *testing.T) {
	for _, tc := range []struct{ mode, text string }{
		{"bold", "[**注意力** 分钟=30]"},
		{"italic", "[*注意力* 分钟=30]"},
		{"code", "[`注意力` 分钟=30]"},
		{"image", "正文\n\n[**注意力** 分钟=30]"},
		{"forward", "正文\n\n[*注意力* 分钟=30]"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			e := newEnv(t, nil)
			var id string
			if tc.mode == "image" || tc.mode == "forward" {
				if tc.mode == "image" {
					e.s.SetTextImage(goFonts(t), t.TempDir())
				}
				id = e.long("标题", tc.text)
			} else {
				id = core.NewID("out")
				if err := e.db.Write(e.ctx, func(tx *store.Tx) error {
					return store.Insert(e.ctx, tx, &store.Outbox{ID: id, Source: "reply", AttID: core.NewID("att"),
						Chat: core.PrivateChat(maintQQ), Kind: "text", Text: tc.text, State: store.OutPending,
						PublishedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)})
				}); err != nil {
					t.Fatal(err)
				}
				e.s.Kick()
			}
			o := e.waitOut(id, store.OutBlocked)
			if o.Reason != "SEND_BLOCKED_LEAK" || len(e.fake.Calls("send_private_msg"))+len(e.fake.Calls("send_private_forward_msg")) != 0 {
				t.Fatal(o)
			}
		})
	}
}
