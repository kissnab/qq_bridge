package onebot

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/core"
)

type attachmentAction func(string, map[string]any) string

func (f attachmentAction) Do(_ context.Context, action string, params any) (Response, error) {
	return Response{Data: json.RawMessage(f(action, params.(map[string]any)))}, nil
}

func TestAttachmentResolution(t *testing.T) {
	const link = "https://cdn.example.org/a?sign=123"
	ctx := context.Background()
	q := AttachmentQuery{Chat: core.GroupChat(42), SegType: "file", FileID: "id", File: "a", BusID: "7", HintURL: link}
	var calls []string
	r := AttachmentResolver{Doer: attachmentAction(func(action string, p map[string]any) string {
		calls = append(calls, action)
		if action == "get_group_file_url" {
			if p["group_id"] != int64(42) || p["file_id"] != "id" || p["busid"] != "7" {
				t.Fatal(p)
			}
			if len(calls) == 1 {
				return `{"url":"` + link + `"}`
			}
			return "{}"
		}
		if action != "get_file" || len(p) != 1 || q.FileID != "" && p["file_id"] != q.FileID || q.FileID == "" && p["file"] != "a" {
			t.Fatal(action, p)
		}
		return `{"file":"` + link + `"}`
	})}
	for _, source := range []string{"hint", "get_group_file_url", "get_file", "get_file"} {
		got, err := r.Resolve(ctx, q)
		if err != nil || got.URL != link || got.Source != source {
			t.Fatal(got, err)
		}
		q.HintURL = ""
		if source == "get_file" {
			q.FileID, q.SegType = "", "video"
		}
	}
	if strings.Join(calls, ",") != "get_group_file_url,get_group_file_url,get_file,get_file" {
		t.Fatal(calls)
	}
}

func TestAttachmentRejectsUnsafeSources(t *testing.T) {
	for raw, want := range map[string]error{
		"file:///a": ErrLocalPathForbidden, "/var/lib/llbot/a.mp4": ErrLocalPathForbidden,
		`C:\a.mp4`: ErrLocalPathForbidden, "C:/a.mp4": ErrLocalPathForbidden, `\\host\a`: ErrLocalPathForbidden,
		"base64://abc": ErrInlineBase64Forbidden, "http://127.0.0.1/x": ErrAttachmentUnavailable,
		"http://10.0.0.1/x": ErrAttachmentUnavailable, "https://u:p@cdn.example.org/x": ErrAttachmentUnavailable,
	} {
		for _, key := range []string{"hint", "url", "file"} {
			q := AttachmentQuery{FileID: "x", SegType: "record"}
			if key == "hint" {
				q.HintURL = raw
			}
			r := AttachmentResolver{Doer: attachmentAction(func(string, map[string]any) string {
				if key == "hint" {
					t.Fatal("invalid hint fell through")
				}
				b, _ := json.Marshal(map[string]string{key: raw})
				return string(b)
			})}
			if got, err := r.Resolve(context.Background(), q); !errors.Is(err, want) || got.URL != "" {
				t.Error(raw, key, got, err)
			}
		}
	}
	r := AttachmentResolver{Doer: attachmentAction(func(string, map[string]any) string { return `{"base64":"AAAA"}` })}
	if _, err := r.Resolve(context.Background(), AttachmentQuery{File: "x"}); !errors.Is(err, ErrInlineBase64Forbidden) {
		t.Fatal(err)
	}
	// get_group_file_url 仅返回合法公网 data.file 时应直接命中，不再冗余调用 get_file。
	groupCalls := 0
	rGroup := AttachmentResolver{Doer: attachmentAction(func(action string, _ map[string]any) string {
		groupCalls++
		if action != "get_group_file_url" {
			t.Fatalf("unexpected fallback action: %s", action)
		}
		return `{"file":"https://cdn.example.org/group.svg"}`
	})}
	got, err := rGroup.Resolve(context.Background(), AttachmentQuery{Chat: core.GroupChat(42), SegType: "file", FileID: "fid"})
	if err != nil || got.Source != "get_group_file_url" || got.URL != "https://cdn.example.org/group.svg" || groupCalls != 1 {
		t.Fatalf("got=%+v err=%v calls=%d", got, err, groupCalls)
	}
}
