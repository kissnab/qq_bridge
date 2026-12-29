package media

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func pngBytes(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

type fx struct {
	t    *testing.T
	ctx  context.Context
	db   *store.DB
	s    *Service
	dir  string
	hits atomic.Int32
	url  string
	g    core.ChatKey
}

func setup(t *testing.T) *fx {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &fx{t: t, ctx: ctx, db: db, dir: filepath.Join(dir, "media"), g: core.GroupChat(30001)}
	big := bytes.Repeat([]byte{0x89}, 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		switch r.URL.Path {
		case "/a.png":
			w.Write(pngBytes(3, 2))
		case "/expired":
			http.Error(w, "gone", http.StatusBadRequest) // E08：失效的链接返回 400
		case "/big":
			w.Write(append(pngBytes(1, 1), big...))
		case "/text":
			w.Write([]byte("hello"))
		}
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	cfg := DefaultConfig(f.dir)
	cfg.MaxBytes = 1024
	f.s = New(db, cfg, nil, nil)
	f.s.SetHTTPClient(srv.Client())
	go f.s.Run(ctx)
	_ = db.Write(ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(ctx, f.g, core.ChatGroup, "", time.Now()); err != nil {
			return err
		}
		_, _, err := tx.SetChatStatus(ctx, f.g, store.ChatActive, "t", time.Now())
		return err
	})
	return f
}

func (f *fx) msg(chat core.ChatKey) int64 {
	var seq int64
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		var err error
		seq, _, err = tx.InsertMessage(f.ctx, store.Message{Chat: chat, PlatformID: core.NewID("p"), Sender: core.QQPerson(20001), Origin: "realtime", Kind: core.KindChat,
			Segments:     []core.Segment{{Type: "text", Data: map[string]any{"text": "看"}}, {Type: "image", Data: map[string]any{"summary": "[图片]"}}},
			PlatformTime: time.Now(), ReceivedAt: time.Now()})
		return err
	})
	return seq
}

func (f *fx) ref(seq int64) store.MediaRef {
	f.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		r, ok, _ := store.Get[store.MediaRef](f.ctx, f.db, "msg_seq = ? AND seg_idx = 1", seq)
		if ok {
			return r
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("no result for m%d", seq)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 收到就保存：文件按 sha256 命名，同一张图只存一份；消息段记下 med_id
func TestSaveAndDedupe(t *testing.T) {
	f := setup(t)
	a, b := f.msg(f.g), f.msg(f.g)
	f.s.Ingest(f.ctx, a, 1, f.url+"/a.png")
	f.s.Ingest(f.ctx, b, 1, f.url+"/a.png")
	ra, rb := f.ref(a), f.ref(b)
	if ra.State != "saved" || rb.State != "saved" || ra.MedID == "" || ra.MedID != rb.MedID {
		t.Fatalf("%+v %+v", ra, rb)
	}
	med, _, _ := store.Get[store.Media](f.ctx, f.db, "med_id = ?", ra.MedID)
	if med.Width != 3 || med.Height != 2 || med.MIME != "image/png" {
		t.Fatalf("%+v", med)
	}
	files, _ := os.ReadDir(f.dir)
	if len(files) != 1 || files[0].Name() != med.SHA256+".png" {
		t.Fatalf("%v", files)
	}
	m, _ := f.db.GetMessage(f.ctx, a)
	if m.Segments[1].Data["med_id"] != ra.MedID || m.Segments[1].Data["summary"] != "[图片]" {
		t.Fatalf("%+v", m.Segments)
	}
	// 保留期：90 天没再出现就删除，结果改为 expired
	if n, err := f.s.Cleanup(f.ctx, time.Now().Add(91*24*time.Hour)); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if _, err := os.Stat(f.s.Path(med)); !os.IsNotExist(err) {
		t.Fatal("file kept")
	}
	if r := f.ref(a); r.State != "expired" {
		t.Fatalf("%+v", r)
	}
}

// 失败只记原因：链接失效、太大、不是图片；会话已停用的不下载（01 §5.5）
func TestFailures(t *testing.T) {
	f := setup(t)
	for path, want := range map[string]string{"/expired": "http_400", "/big": "too_large", "/text": "not_image"} {
		seq := f.msg(f.g)
		f.s.Ingest(f.ctx, seq, 1, f.url+path)
		if r := f.ref(seq); r.State != "failed" || r.Reason != want {
			t.Fatalf("%s: %+v", path, r)
		}
	}
	other := core.GroupChat(30002)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := tx.EnsureChat(f.ctx, other, core.ChatGroup, "", time.Now())
		return err
	})
	seq := f.msg(other)
	before := f.hits.Load()
	f.s.Ingest(f.ctx, seq, 1, f.url+"/a.png")
	if r := f.ref(seq); r.State != "failed" || r.Reason != "not_admitted" || f.hits.Load() != before {
		t.Fatalf("%+v hits %d", r, f.hits.Load()-before)
	}
}

// 评审 IMG-01、01 §5.2：下载在途时会话被停用或退出：返回的图片不发布，不写 saved 和 med_id，临时文件清掉；
// 停用前已经保存的同一张图保留
func TestDeactivatedWhileDownloading(t *testing.T) {
	for _, st := range []store.ChatStatus{store.ChatDisabled, store.ChatLeft} {
		f := setup(t)
		// 停用之前已经合法保存过同一张图
		before := f.msg(f.g)
		f.s.Ingest(f.ctx, before, 1, f.url+"/a.png")
		if r := f.ref(before); r.State != "saved" {
			t.Fatalf("%s: %+v", st, r)
		}
		started, release := make(chan struct{}), make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			w.Write(pngBytes(5, 5)) // 另一张图
		}))
		f.s.SetHTTPClient(srv.Client())
		seq := f.msg(f.g)
		f.s.Ingest(f.ctx, seq, 1, srv.URL+"/b.png")
		<-started
		if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
			_, _, err := tx.SetChatStatus(f.ctx, f.g, st, "t", time.Now())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		close(release)
		r := f.ref(seq)
		srv.Close()
		files, _ := os.ReadDir(f.dir)
		m, _ := f.db.GetMessage(f.ctx, seq)
		if r.State != "failed" || r.Reason != "not_admitted" || len(files) != 1 || m.Segments[1].Data["med_id"] != nil {
			t.Fatalf("%s: ref %+v files %d seg %+v", st, r, len(files), m.Segments[1].Data)
		}
		if r := f.ref(before); r.State != "saved" {
			t.Fatalf("%s: earlier image lost: %+v", st, r)
		}
		if n, _ := store.Count[store.Media](f.ctx, f.db, ""); n != 1 {
			t.Fatalf("%s: media rows %d", st, n)
		}
	}
}

func TestMFaceSaveAndView(t *testing.T) {
	f := setup(t)
	var seq int64
	err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		var err error
		seq, _, err = tx.InsertMessage(f.ctx, store.Message{
			Chat: f.g, PlatformID: "sticker", Sender: core.QQPerson(20001), Kind: core.KindChat,
			Origin: "realtime", PlatformTime: time.Now(), ReceivedAt: time.Now(),
			Segments: []core.Segment{
				{Type: "mface"},
				{Type: "mface", Data: map[string]any{"summary": "[猫]", "has_media": true}},
			},
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.s.Ingest(f.ctx, seq, 1, f.url+"/a.png")
	ref := f.ref(seq)
	m, err := f.db.GetMessage(f.ctx, seq)
	if err != nil || ref.State != "saved" || ref.MedID == "" || m.Segments[1].Data["med_id"] != ref.MedID ||
		m.Segments[1].Data["summary"] != "[猫]" || m.Segments[0].Data["med_id"] != nil {
		t.Fatal(m.Segments, ref, err)
	}
	base := "m" + itoa64(seq)
	for _, id := range []string{base + "#1", base} {
		got, err := f.s.View(f.ctx, ViewSpec{Chat: f.g, Ref: id})
		if err != nil || got.Image == nil || got.SegIdx != 1 || got.MedID != ref.MedID {
			t.Fatal(id, got, err)
		}
	}
	got, err := f.s.View(f.ctx, ViewSpec{Chat: f.g, Ref: base + "#0"})
	if err != nil || got.Image != nil || got.Reason != "MEDIA_NOT_FOUND" {
		t.Fatal(got, err)
	}
}
