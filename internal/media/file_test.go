package media

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func (f *fx) fileRef(owner string) store.FileRef {
	f.t.Helper()
	until := time.Now().Add(3 * time.Second)
	for {
		r, ok, err := store.Get[store.FileRef](f.ctx, f.db, "owner_id = ?", owner)
		if err != nil || time.Now().After(until) {
			f.t.Fatalf("owner %s: %+v %v", owner, r, err)
		}
		if ok && r.State != "pending" {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *fx) checkResolve(chat core.ChatKey, id string, want core.ReasonCode) ResolvedFile {
	f.t.Helper()
	file, reason, err := f.s.ResolveFileForChat(f.ctx, chat, id)
	if err != nil || reason != want {
		f.t.Fatalf("resolve %s in %s: %+v %s %v, want %s", id, chat, file, reason, err, want)
	}
	return file
}

func TestFileIngestViewAndRecall(t *testing.T) {
	f := setup(t)
	a, b := f.msg(f.g), f.msg(f.g)
	other := core.GroupChat(30002)
	f.s.IngestFile(f.ctx, FileIngestSpec{OwnerType: "forward_node", OwnerID: "node", Chat: f.g, MsgSeq: a,
		LocalBytes: pngBytes(3, 2), URL: f.url + "/expired", OrigName: "a.png"})
	ref := f.fileRef("node")
	if ref.State != "saved" || ref.MedID == "" || f.hits.Load() != 0 {
		t.Fatal(ref)
	}
	id := ref.MedID
	file := f.checkResolve(f.g, id, "")
	if file.MsgSeq != a || file.SegIdx != -1 || file.OrigName != "a.png" || file.Kind != "image" || file.MIME != "image/png" {
		t.Fatal(file)
	}
	view, err := f.s.View(f.ctx, ViewSpec{Chat: f.g, Ref: " " + id + " "})
	if err != nil || view.Image == nil || view.Image.MIME != "image/jpeg" || view.MedID != id || view.SegIdx != -1 || view.MsgSeq != a {
		t.Fatal(view, err)
	}
	f.checkResolve(other, id, "MEDIA_NOT_FOUND")
	// 同一内容的顶层消息与转发共享文件。撤回其中一个宿主后仍可从另一个宿主查看。
	f.s.Ingest(f.ctx, b, 1, f.url+"/a.png")
	if r := f.ref(b); r.MedID != id {
		t.Fatal(r)
	}
	recall := func(seq int64) {
		t.Helper()
		if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
			_, err := store.Update[store.Message](f.ctx, tx, map[string]any{"recalled_at": store.Ms(time.Now())}, "msg_seq = ?", seq)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	recall(a)
	f.checkResolve(other, id, "MEDIA_NOT_FOUND")
	if r := f.checkResolve(f.g, id, ""); r.MsgSeq != b || r.SegIdx != 1 {
		t.Fatal(r)
	}
	recall(b)
	f.checkResolve(f.g, id, "MEDIA_NOT_FOUND")
	if res, err := f.s.View(f.ctx, ViewSpec{Chat: f.g, Ref: id}); err != nil || res.Image != nil || res.Reason != "MEDIA_NOT_FOUND" {
		t.Fatal(res, err)
	}
	f.s.IngestFile(f.ctx, FileIngestSpec{OwnerType: "generated", OwnerID: "gen", Chat: f.g, LocalBytes: pngBytes(3, 2)})
	if r := f.fileRef("gen"); r.MedID != id || f.checkResolve(f.g, id, "").MsgSeq != 0 {
		t.Fatal(r)
	}
}

func TestFileStatesAndHostIsolation(t *testing.T) {
	f := setup(t)
	r := store.FileRef{OwnerType: "file_msg", OwnerID: "x", Chat: f.g, MedID: "med_x", State: "saved", At: time.Now()}
	check := func(want core.ReasonCode) {
		t.Helper()
		if err := f.db.Write(f.ctx, func(tx *store.Tx) error { return store.Put(f.ctx, tx, &r) }); err != nil {
			t.Fatal(err)
		}
		f.checkResolve(f.g, r.MedID, want)
	}
	r.MsgSeq = 99999
	check("MEDIA_NOT_FOUND")
	r.MsgSeq = f.msg(f.g)
	r.Chat = core.GroupChat(30002)
	check("MEDIA_NOT_FOUND")
	f.checkResolve(r.Chat, r.MedID, "MEDIA_NOT_FOUND")
	r.Chat = f.g
	check("MEDIA_FILE_MISSING")
	r.State = "pending"
	check("MEDIA_PENDING")
	r.At = time.Now().Add(-2 * pendingWindow)
	check("MEDIA_UNAVAILABLE")
	r.State = "failed"
	check("MEDIA_UNAVAILABLE")
	r.State = "expired"
	check("MEDIA_EXPIRED")

	f.s.IngestFile(f.ctx, FileIngestSpec{OwnerType: "generated", OwnerID: "text", Chat: f.g, ExpectedKind: "text", LocalBytes: []byte("hello")})
	id := f.fileRef("text").MedID
	file := f.checkResolve(f.g, id, "")
	if v, err := f.s.View(f.ctx, ViewSpec{Chat: f.g, Ref: id}); err != nil || v.Image != nil || v.Reason != "MEDIA_UNAVAILABLE" || !strings.Contains(v.Note, "view_image") {
		t.Fatal(v, err)
	}
	if err := os.Remove(file.Path); err != nil {
		t.Fatal(err)
	}
	f.checkResolve(f.g, id, "MEDIA_FILE_MISSING")
}

func TestFileAdmissionAndQueue(t *testing.T) {
	f := setup(t)
	cfg := f.s.cfg
	cfg.Queue = 0
	s := New(f.db, cfg, nil, nil)
	spec := FileIngestSpec{OwnerType: "generated", OwnerID: "test", Chat: core.GroupChat(30002), URL: f.url + "/a.png"}
	for _, want := range []string{"not_admitted", "queue_full", "too_large"} {
		s.IngestFile(f.ctx, spec)
		if r := f.fileRef(spec.OwnerID); r.State != "failed" || r.Reason != want || f.hits.Load() != 0 {
			t.Fatal(r, want)
		}
		spec.Chat = f.g
		if want == "queue_full" {
			spec.LocalBytes = make([]byte, cfg.MaxBytes+1)
		}
	}
}

func TestFileCleanupSharedAndForwardOnly(t *testing.T) {
	for _, reason := range []string{"ttl_expired", "evicted_disk_limit"} {
		t.Run(reason, func(t *testing.T) {
			f := setup(t)
			spec := FileIngestSpec{OwnerType: "forward_node", OwnerID: "node", Chat: f.g, MsgSeq: f.msg(f.g), URL: f.url + "/a.png"}
			f.s.IngestFile(f.ctx, spec)
			id := f.fileRef("node").MedID
			file := f.checkResolve(f.g, id, "")
			now := time.Now().Add(2 * time.Hour)
			if n, err := f.s.Cleanup(f.ctx, now); err != nil || n != 0 {
				t.Fatal(n, err)
			}
			f.checkResolve(f.g, id, "")
			seq := f.msg(f.g)
			f.s.Ingest(f.ctx, seq, 1, spec.URL)
			if r := f.ref(seq); r.MedID != id {
				t.Fatal(r)
			}
			if reason == "ttl_expired" {
				now = now.Add(f.s.cfg.Keep)
			} else if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
				_, err := store.Update[store.Media](f.ctx, tx, map[string]any{"size": int64(f.s.cfg.MaxDiskMB+1) << 20}, "med_id = ?", id)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if n, err := f.s.Cleanup(f.ctx, now); err != nil || n != 1 {
				t.Fatal(n, err)
			}
			a, b := f.fileRef("node"), f.ref(seq)
			if a.State != "expired" || b.State != "expired" || a.Reason != reason || b.Reason != reason {
				t.Fatal(a, b)
			}
			f.checkResolve(f.g, id, "MEDIA_EXPIRED")
			if _, err := os.Stat(file.Path); !os.IsNotExist(err) {
				t.Fatal(err)
			}
		})
	}
}
