package ingest

import (
	"context"
	"fmt"
	"testing"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
)

type svgSink struct {
	*media.Service
	calls []media.AttachmentIngestSpec
}

func (s *svgSink) IngestAttachment(_ context.Context, a media.AttachmentIngestSpec) {
	s.calls = append(s.calls, a)
}

func TestSVGAttachments(t *testing.T) {
	e := newEnv(t, nil)
	g := core.GroupChat(groupA)
	e.allow(g)
	sink := &svgSink{Service: media.New(e.db, media.DefaultConfig(t.TempDir()), nil, nil)}
	e.p.d.Media = sink
	event, err := onebot.DecodeEvent([]byte(`{"post_type":"message","message_type":"group","group_id":30001,"user_id":20001,
		"message_id":112,"message":[{"type":"file","data":{"file":"/tmp/图.SvG","file_size":2097152,
		"file_id":"a","busid":42,"url":"https://cdn.example.org/signed"}},
		{"type":"file","data":{"name":"big.svg","file_size":"2097153"}},
		{"type":"file","data":{"name":"other.pdf"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.p.handleMessage(e.ctx, event, "realtime", 0, ""); err != nil {
		t.Fatal(err)
	}
	m := e.waitMsgs(g, 1)[0]
	id := fmt.Sprintf("m%d#0", m.Seq)
	refs, err := store.List[store.FileRef](e.ctx, e.db, "owner_id", 0, "msg_seq = ?", m.Seq)
	if err != nil || len(refs) != 2 || refs[0].OwnerType != "message_seg" || refs[0].OwnerID != id ||
		refs[0].Kind != "svg" || refs[0].Chat != g || refs[0].State != "remote" || refs[0].OrigName != "图.SvG" ||
		refs[1].State != "failed" || refs[1].Reason != "too_large" || refs[1].OrigName != "big.svg" {
		t.Fatal(refs, err)
	}
	if len(sink.calls) != 1 || sink.calls[0].OwnerID != id || sink.calls[0].FileID != "a" ||
		sink.calls[0].BusID != "42" || sink.calls[0].ExpectedKind != "svg" || sink.calls[0].File != "图.SvG" {
		t.Fatal(sink.calls)
	}
	if raw, ok := sink.HintURL(id); !ok || raw != "https://cdn.example.org/signed" || m.Segments[0].Data["url"] != nil {
		t.Fatal("signed URL must stay in memory")
	}
}
