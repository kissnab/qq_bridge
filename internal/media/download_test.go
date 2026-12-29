package media

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/netutil"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestDefaultDownloadBlocksUnsafeURLs(t *testing.T) {
	f := setup(t)
	s := New(f.db, f.s.cfg, nil, nil)
	check := func(raw string) {
		t.Helper()
		seq := f.msg(f.g)
		s.save(f.ctx, job{seq: seq, idx: 1, url: raw})
		if r := f.ref(seq); r.State != "failed" || r.Reason != "blocked_url" {
			t.Fatal(raw, r)
		}
	}
	for _, raw := range []string{f.url, "http://127.0.0.1/a", "http://10.0.0.1/a", "http://169.254.169.254", "file:///tmp/a", "http://[::1]/"} {
		check(raw)
	}
	redirect, _ := http.NewRequest("GET", "http://10.0.0.1/a", nil)
	if err := s.client.CheckRedirect(redirect, []*http.Request{{}}); !errors.Is(err, netutil.ErrBlocked) {
		t.Fatal("default redirect policy", err)
	}
	if f.hits.Load() != 0 {
		t.Fatal("loopback reached")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://192.168.1.1/x", 302)
	}))
	defer srv.Close()
	// 保留安全客户端策略，仅将已校验的公网数字地址接到本地测试服务器。
	s.SetHTTPClient(netutil.NewSafeClient(netutil.SafeClientOptions{
		Timeout: time.Second,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "8.8.8.8:80" {
				return nil, netutil.ErrBlocked
			}
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}))
	check("http://8.8.8.8/a")
}

func TestStreamLimitAndCleanup(t *testing.T) {
	f := setup(t)
	r := bytes.NewReader(make([]byte, 8192))
	if _, reason := f.s.writeTempStream(r, 1024); reason != "too_large" || r.Len() != 8192-1025 {
		t.Fatal(reason, r.Len())
	}
	seq := f.msg(f.g)
	f.s.Ingest(f.ctx, seq, 1, f.url+"/big")
	if ref := f.ref(seq); ref.Reason != "too_large" {
		t.Fatal(ref)
	}
	if files, err := os.ReadDir(f.dir); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}

func TestBinaryUpgradeAcrossChats(t *testing.T) {
	for _, tc := range []struct {
		kind, ext, mime string
		data            []byte
	}{
		{"image", ".png", "image/png", pngBytes(3, 2)},
		{"svg", ".svg", "image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)},
		{"video", ".mp4", "video/mp4", []byte("\x00\x00\x00\x14ftypmp42\x00\x00\x00\x00mp42")},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			f := setup(t)
			other := core.GroupChat(30002)
			if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
				if _, err := tx.EnsureChat(f.ctx, other, core.ChatGroup, "", time.Now()); err != nil {
					return err
				}
				_, _, err := tx.SetChatStatus(f.ctx, other, store.ChatActive, "test", time.Now())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			save := func(chat core.ChatKey, owner, kind string) string {
				f.s.IngestFile(f.ctx, FileIngestSpec{OwnerType: "generated", OwnerID: owner, Chat: chat,
					LocalBytes: tc.data, OrigName: owner, ExpectedKind: kind})
				r := f.fileRef(owner)
				if r.State != "saved" {
					t.Fatal(r)
				}
				return r.MedID
			}
			id := save(f.g, "private.bin", "binary")
			old := f.checkResolve(f.g, id, "")
			if filepath.Ext(old.Path) != ".bin" {
				t.Fatal(old)
			}
			if tc.kind == "video" {
				if err := os.Remove(old.Path); err != nil {
					t.Fatal(err)
				}
			}
			if save(other, "other"+tc.ext, tc.kind) != id {
				t.Fatal("changed media id")
			}
			a, b := f.checkResolve(f.g, id, ""), f.checkResolve(other, id, "")
			if a.OrigName != "private.bin" || b.OrigName != "other"+tc.ext || a.Path != b.Path || a.Kind != tc.kind || a.MIME != tc.mime || filepath.Ext(a.Path) != tc.ext {
				t.Fatal(a, b)
			}
			if _, err := os.Stat(old.Path); !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(a.Path); err != nil || !bytes.Equal(data, tc.data) {
				t.Fatal("content changed", err)
			}
			m, ok, err := store.Get[store.Media](f.ctx, f.db, "med_id=?", id)
			if err != nil || !ok || tc.kind == "image" && (m.Width != 3 || m.Height != 2) {
				t.Fatal(m, err)
			}
		})
	}
}

func TestHintExpiryAndCapacity(t *testing.T) {
	clock := &fakeClock{now: time.Now()}
	s := New(nil, DefaultConfig(t.TempDir()), clock, nil)
	for i := 0; i <= 256; i++ {
		s.RememberHintURL(strconv.Itoa(i), "https://example.org/v")
	}
	if _, ok := s.HintURL("0"); ok || len(s.hints) != 256 {
		t.Fatal("capacity")
	}
	clock.now = clock.now.Add(14 * time.Minute)
	if _, ok := s.HintURL("1"); !ok {
		t.Fatal("early expiry")
	}
	s.RememberHintURL("2", "new")
	clock.now = clock.now.Add(time.Minute)
	if _, ok := s.HintURL("1"); ok {
		t.Fatal("still cached")
	}
	if u, ok := s.HintURL("2"); !ok || u != "new" {
		t.Fatal("refresh lost")
	}
}

func TestBinaryUpgradeRollback(t *testing.T) {
	f := setup(t)
	data := pngBytes(3, 2)
	f.s.IngestFile(f.ctx, FileIngestSpec{OwnerType: "generated", OwnerID: "binary", Chat: f.g,
		ExpectedKind: "binary", LocalBytes: data})
	id := f.fileRef("binary").MedID
	old := f.checkResolve(f.g, id, "")
	seq := f.msg(f.g)
	// 下载完成前移除宿主，令改名后的 setSegment 失败，整个写事务应回滚。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
			_, err := store.Delete[store.Message](f.ctx, tx, "msg_seq=?", seq)
			return err
		}); err != nil {
			t.Error(err)
		}
		w.Write(data)
	}))
	defer srv.Close()
	f.s.SetHTTPClient(srv.Client())
	f.s.save(f.ctx, job{seq: seq, idx: 1, url: srv.URL})
	cur := f.checkResolve(f.g, id, "")
	if cur.Kind != "binary" || cur.Path != old.Path {
		t.Fatal(cur)
	}
	if files, err := os.ReadDir(f.dir); err != nil || len(files) != 1 || files[0].Name() != filepath.Base(old.Path) {
		t.Fatal(files, err)
	}
	if _, found, err := store.Get[store.MediaRef](f.ctx, f.db, "msg_seq=?", seq); err != nil || found {
		t.Fatal(found, err)
	}
}

func TestVideoContainersAndControlledExtensions(t *testing.T) {
	s := New(nil, DefaultConfig(t.TempDir()), nil, nil)
	for _, tc := range []struct{ data, name, ext string }{
		{"\x00\x00\x00\x14ftypqt  ", "a.txt", ".mov"},
		{"\x1a\x45\xdf\xa3matroska", "a.webm", ".mkv"},
		{"\x1a\x45\xdf\xa3webm", "a.exe", ".webm"},
		{"\x00\x01\x02", "a.MP4", ".mp4"},
		{"\x00\x01\x02", "a.exe", ".bin"},
	} {
		d, reason := s.writeTempStream(bytes.NewBufferString(tc.data), 1024)
		if reason != "" {
			t.Fatal(reason)
		}
		_, ext, reason := d.format("video", tc.name)
		os.Remove(d.tmpPath)
		if ext != tc.ext || reason != "" {
			t.Fatal(tc, ext, reason)
		}
	}
}
