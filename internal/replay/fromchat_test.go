package replay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// AC-11-16、17、19、20：从群记录生成样例
func TestFromChat(t *testing.T) {
	f := setup(t)
	g := core.GroupChat(30001)
	t0 := time.Date(2026, 11, 8, 14, 0, 0, 0, time.Local)
	var seqs []int64
	n := 0
	add := func(m store.Message) int64 {
		n++
		m.Chat, m.PlatformID, m.Origin = g, core.NewID("p"), "realtime"
		if m.Kind == "" {
			m.Kind = core.KindChat
		}
		if m.Segments == nil {
			m.Segments = []core.Segment{{Type: "text", Data: map[string]any{"text": m.Text}}}
		}
		m.PlatformTime, m.ReceivedAt = t0.Add(time.Duration(n)*time.Minute), t0.Add(time.Duration(n)*time.Minute)
		var seq int64
		if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
			var err error
			seq, _, err = tx.InsertMessage(f.ctx, m)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, seq)
		return seq
	}
	member := func(qq int64, name, text string) store.Message {
		return store.Message{Sender: core.QQPerson(qq), SenderName: name, Text: text}
	}
	wake := func(trigger int64, state string, outs ...store.OutState) {
		w := store.Wake{ID: core.NewID("wak"), Kind: "chat_mention", Chat: g, State: state, CreatedAt: t0, Triggers: []store.Trigger{{MsgSeq: trigger}}}
		a := store.Attempt{ID: core.NewID("att"), WakID: w.ID, State: "succeeded", Delivery: "spawned", StartedAt: t0}
		_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
			if err := store.Insert(f.ctx, tx, &w); err != nil {
				return err
			}
			if err := store.Insert(f.ctx, tx, &a); err != nil {
				return err
			}
			for i, st := range outs {
				if err := store.Insert(f.ctx, tx, &store.Outbox{ID: core.NewID("out"), Source: "reply", AttID: a.ID, Chat: g, Ordinal: i, Kind: "text",
					Text: "好呀，小林", State: st, PublishedAt: t0, ExpiresAt: t0}); err != nil {
					return err
				}
			}
			return nil
		})
	}
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(f.ctx, g, core.ChatGroup, "真实群名", t0); err != nil {
			return err
		}
		_, _, err := tx.SetChatStatus(f.ctx, g, store.ChatActive, "t", t0)
		return err
	})
	// 未准入的群、私聊：拒绝（AC-11-17）
	if _, err := f.s.FromChat(f.ctx, core.PrivateChat(maint), t0, t0.Add(time.Hour), ""); err == nil {
		t.Fatal("private accepted")
	}
	if _, err := f.s.FromChat(f.ctx, core.GroupChat(30002), t0, t0.Add(time.Hour), ""); err == nil {
		t.Fatal("unknown group accepted")
	}
	add(member(20001, "小林", "大家好"))                                                                        // 1
	add(member(maint, "老板", "我是维护者"))                                                                      // 2
	self1 := add(store.Message{Sender: core.QQPerson(self), FromSelf: true, OutID: "out_old", Text: "我在"}) // 3
	add(store.Message{Sender: core.QQPerson(self), FromSelf: true, Text: "手机发的"})                          // 4
	at := add(store.Message{Sender: core.QQPerson(20002), SenderName: "小林", AtMe: true, Text: " 你好",       // 5：另一个“小林”@她
		Segments: []core.Segment{{Type: "at", Data: map[string]any{"person": string(core.QQPerson(self))}}, {Type: "text", Data: map[string]any{"text": " 你好"}}}})
	wake(at, "succeeded", store.OutSent)
	add(store.Message{Kind: core.KindCommand, Sender: core.QQPerson(maint), Text: "/status"})                      // 不取
	add(store.Message{Sender: core.QQPerson(20003), SenderName: "阿杰", Text: "撤回的", RecalledAt: t0.Add(time.Hour)}) // 不取
	for i := 0; i < 10; i++ {
		add(member(20003, "阿杰", "闲聊"))
	}
	reply := add(store.Message{Sender: core.QQPerson(20001), SenderName: "小林", ReplyToSeq: self1, ReplyToMe: true, Text: "说得对", // 没有唤醒
		Segments: []core.Segment{{Type: "reply", Data: map[string]any{}}, {Type: "text", Data: map[string]any{"text": "说得对"}}}})
	_ = reply
	for i := 0; i < 10; i++ {
		add(member(20003, "阿杰", "闲聊"))
	}
	silent := add(store.Message{Sender: core.QQPerson(20003), SenderName: "阿杰", AtMe: true, Text: "@小林 和你说话",
		Segments: []core.Segment{{Type: "at", Data: map[string]any{"person": string(core.QQPerson(20001))}}, {Type: "text", Data: map[string]any{"text": " 和你说话"}}}})
	wake(silent, "succeeded")
	for i := 0; i < 10; i++ {
		add(member(20003, "阿杰", "闲聊"))
	}
	unsent := add(store.Message{Sender: core.QQPerson(20003), SenderName: "阿杰", NameMention: true, Text: "c小姐在吗"})
	wake(unsent, "succeeded", store.OutFailed)
	out, err := f.s.FromChat(f.ctx, g, t0, t0.Add(3*time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	id := out[len("样例 "):strings.Index(out, "：")]
	ms := f.msgs(id)
	if len(ms) != len(seqs)-2 { // 不含命令和撤回的
		t.Fatalf("%d of %d", len(ms), len(seqs))
	}
	// AC-11-19：她的回复、账号、维护者是普通代号、@ 她、引用她、两个同名的人两个代号
	if ms[2].Speaker != "self" || ms[3].Speaker != "account" || ms[1].Speaker != "member" || ms[1].Alias == "" {
		t.Fatalf("%+v", ms[:4])
	}
	if ms[0].Alias == ms[4].Alias {
		t.Fatal("same-name members share an alias")
	}
	if !strings.Contains(plain(ms[4].Segments), "@她") || ms[4].Signals != "at_me" {
		t.Fatalf("%+v", ms[4])
	}
	var rp store.SampleMessage
	for _, m := range ms {
		if strings.Contains(plain(m.Segments), "说得对") {
			rp = m
		}
	}
	if !strings.Contains(plain(rp.Segments), "[引用 #3]") || rp.Signals != "reply_to_me" {
		t.Fatalf("%+v", rp)
	}
	show, _ := f.s.Show(f.ctx, id)
	for _, bad := range []string{"小林", "老板", "阿杰", "真实群名"} {
		if strings.Contains(show[strings.Index(show, "\n"):], bad) {
			t.Fatalf("%q in sample:\n%s", bad, show)
		}
	}
	smp, _ := f.s.sample(f.ctx, id)
	if smp.State != StateDraft || smp.Source != "chat" {
		t.Fatalf("%+v", smp)
	}
	// AC-11-20：当时的结果
	bs, _ := store.List[store.SampleBaseline](f.ctx, f.db, "seq", 0, "smp_id = ?", id)
	got := map[string]string{}
	for _, b := range bs {
		got[b.Outcome] = b.Reply
	}
	for _, o := range []string{"replied_sent", "not_woken", "silent", "replied_unsent"} {
		if _, ok := got[o]; !ok {
			t.Fatalf("missing %s: %+v", o, bs)
		}
	}
	if strings.Contains(got["replied_sent"], "小林") || !strings.Contains(got["replied_sent"], "好呀") {
		t.Fatalf("baseline not anonymized: %q", got["replied_sent"])
	}
	// 来源只在本机
	if n, _ := store.Count[store.SampleSource](f.ctx, f.db, "smp_id = ?", id); n != int64(len(ms)) {
		t.Fatal("sources")
	}
	// AC-11-18、19、21：回放这个样例，她当时的回复作为一个匿名回答出现在盲评中；候选的输入里没有它，
	// 她的话渲染为 role="self"，账号的为 account，@ 她的触发消息受保护
	if _, err := f.s.Approve(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	out, err = f.s.StartRun(f.ctx, []string{id}, []string{"opus"}, []string{id + ":5"}, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.s.Wait()
	rpl := out[len("回放 "):strings.Index(out, "：")]
	p := string(f.br.specs[0].Prompt)
	if !strings.Contains(p, `role="self"`) || !strings.Contains(p, `role="account"`) || !strings.Contains(p, "@你") || strings.Contains(p, "好呀") ||
		strings.Contains(p, `role="maintainer"`) || !strings.Contains(p, "这是你所在的一个群") {
		t.Fatalf("prompt:\n%s", p)
	}
	if _, err := f.s.Export(f.ctx, rpl); err != nil {
		t.Fatal(err)
	}
	its, _ := store.List[store.ReplayItem](f.ctx, f.db, "", 0, "rpl_id = ?", rpl)
	if len(its) != 2 || its[0].Label == "" || its[1].Label == "" || its[0].Label == its[1].Label {
		t.Fatalf("%+v", its)
	}
}

// AC-11-22、23：样例复制自己的图片；删除样例不动正式图片，正式图片删除后样例的副本仍在
func TestFromChatMedia(t *testing.T) {
	f := setup(t)
	g := core.GroupChat(30001)
	t0 := time.Date(2026, 11, 8, 14, 0, 0, 0, time.Local)
	official := filepath.Join(f.dir, "media", "abc.png")
	os.MkdirAll(filepath.Dir(official), 0o700)
	os.WriteFile(official, []byte("png"), 0o600)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(f.ctx, g, core.ChatGroup, "群", t0); err != nil {
			return err
		}
		if _, _, err := tx.SetChatStatus(f.ctx, g, store.ChatActive, "t", t0); err != nil {
			return err
		}
		if err := store.Insert(f.ctx, tx, &store.Media{ID: "med_1", SHA256: "abc", MIME: "image/png", Ext: ".png", Size: 3, CreatedAt: t0, LastSeenAt: t0}); err != nil {
			return err
		}
		_, _, err := tx.InsertMessage(f.ctx, store.Message{Chat: g, PlatformID: "p1", Sender: core.QQPerson(20001), SenderName: "甲", Origin: "realtime", Kind: core.KindChat,
			Segments: []core.Segment{{Type: "image", Data: map[string]any{"med_id": "med_1"}}}, PlatformTime: t0.Add(time.Minute), ReceivedAt: t0})
		return err
	})
	out, err := f.s.FromChat(f.ctx, g, t0, t0.Add(time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	id := out[len("样例 "):strings.Index(out, "：")]
	ms := f.msgs(id)
	if ms[0].Segments[0].Data["sha256"] != "abc" {
		t.Fatalf("%+v", ms[0].Segments)
	}
	copyPath := filepath.Join(f.dir, "samples", id, "media", "abc.png")
	if n, _ := store.Count[store.SampleMedia](f.ctx, f.db, "smp_id = ?", id); n != 1 {
		t.Fatal("sample_media missing")
	}
	os.Remove(official) // 正式图片按保留期删除
	if _, err := os.Stat(copyPath); err != nil {
		t.Fatal("sample copy gone")
	}
	os.WriteFile(official, []byte("png"), 0o600)
	if _, err := f.s.Delete(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(official); err != nil {
		t.Fatal("official media removed with sample")
	}
}
