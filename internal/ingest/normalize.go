package ingest

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
)

// normalized 是归一化的结果（01 §5.4、§5.5、§5.7）。
type normalized struct {
	segs        []core.Segment
	text        string
	atMe        bool
	nameMention bool
	replyPID    string
	forwardID   string
	images      []imageRef
	videos      []videoRef
	svgFiles    []svgFileRef
	flags       []string
}

type imageRef struct {
	idx int
	url string
}

type svgFileRef struct {
	idx      int
	origName string
	file     string
	fileID   string
	busID    string
	fileSize string
	url      string
}

type videoRef struct {
	idx      int
	origName string
	file     string
	fileID   string
	fileSize string
	url      string
}

func safeFileName(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(raw), "base64://") {
		return ""
	}
	if strings.Contains(raw, "://") {
		raw, _, _ = strings.Cut(raw, "?")
		raw, _, _ = strings.Cut(raw, "#")
	}
	raw = raw[strings.LastIndexAny(raw, "/\\")+1:]
	raw = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw)
	name := strings.Join(strings.Fields(raw), " ")
	if name == "." || name == ".." || strings.Contains(name, ":") {
		return ""
	}
	return name
}

func extractFileName(d map[string]any) string {
	for _, key := range []string{"file", "name", "file_name"} {
		if name := safeFileName(onebot.Str(d[key])); name != "" {
			return name
		}
	}
	return ""
}

func attachmentData(nameKey, name string, d map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	if name != "" {
		out[nameKey] = name
	}
	for _, key := range keys {
		if v := strings.TrimSpace(onebot.Str(d[key])); v != "" {
			out[key] = v
		}
	}
	return out
}

// 附件的签名链接还可能出现在原始事件的 CQ 文本副本中。
func rawPayload(e onebot.Event) string {
	var segments []onebot.RawSegment
	for i, seg := range e.Message {
		if seg.Type != "video" && seg.Type != "file" {
			continue
		}
		if segments == nil {
			segments = append([]onebot.RawSegment(nil), e.Message...)
		}
		segments[i].Data = attachmentData("file", extractFileName(seg.Data), seg.Data, "file_id", "file_size", "busid")
	}
	if segments == nil {
		return string(e.Raw)
	}
	var event map[string]json.RawMessage
	if json.Unmarshal(e.Raw, &event) != nil || event == nil {
		return "{}"
	}
	delete(event, "raw_message")
	event["message"], _ = json.Marshal(segments)
	b, _ := json.Marshal(event)
	return string(b)
}

type limits struct {
	textMax, keepHead, keepTail, segMax, imgMax int
}

func normName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if !unicode.IsSpace(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

func truncate(s string, l limits) (string, bool) {
	r := []rune(s)
	if len(r) <= l.textMax {
		return s, false
	}
	omitted := len(r) - l.keepHead - l.keepTail
	return string(r[:l.keepHead]) + "（中间省略约 " + strconv.Itoa(omitted) + " 字）" + string(r[len(r)-l.keepTail:]), true
}

func addFlag(flags []string, f string) []string {
	for _, x := range flags {
		if x == f {
			return flags
		}
	}
	return append(flags, f)
}

func faceData(d map[string]any) map[string]any {
	id := onebot.Str(d["id"])
	data := map[string]any{"id": id}
	name := ""
	if raw, ok := d["raw"].(map[string]any); ok {
		name = onebot.Str(raw["faceText"])
	}
	if name == "" {
		name = onebot.Str(d["name"])
	}
	if name == "" {
		name = onebot.Str(d["summary"])
	}
	name = strings.Trim(strings.TrimSpace(name), "[]/")
	if name == "" {
		name = core.FaceName(id)
	}
	if name != "" {
		data["name"] = name
	}
	return data
}

func mfaceData(d map[string]any) map[string]any {
	data := map[string]any{}
	for _, k := range []string{"summary", "emoji_id", "emoji_package_id", "key"} {
		if v := onebot.Str(d[k]); v != "" {
			data[k] = v
		}
	}
	return data
}

// normalize 把 OneBot 消息段转为内部格式。selfQQ 用于识别 @ 她；names 已经过 normName。
func normalize(raw []onebot.RawSegment, selfQQ int64, names []string, l limits) normalized {
	var n normalized
	var text strings.Builder
	images := 0
	for i, s := range raw {
		if i >= l.segMax {
			n.flags = addFlag(n.flags, string(core.MustReason("SEGMENTS_LIMITED")))
			break
		}
		d := s.Data
		seg := core.Segment{Type: s.Type, Data: map[string]any{}}
		switch s.Type {
		case "text":
			t := onebot.Str(d["text"])
			if tt, cut := truncate(t, l); cut {
				t = tt
				n.flags = addFlag(n.flags, "TRUNCATED")
			}
			seg.Data["text"] = t
			text.WriteString(t)
		case "at":
			qq := onebot.Str(d["qq"])
			if qq == "all" {
				seg.Data["all"] = true
			} else {
				id, _ := strconv.ParseInt(qq, 10, 64)
				seg.Data["person"] = string(core.QQPerson(id))
				if id == selfQQ {
					n.atMe = true
				}
			}
		case "reply":
			n.replyPID = onebot.Str(d["id"])
			seg.Data["platform_id"] = n.replyPID
		case "image":
			for _, k := range []string{"file", "file_size", "sub_type", "summary", "emoji_id", "emoji_package_id", "key"} {
				if k == "file" && strings.HasPrefix(onebot.Str(d[k]), "base64://") {
					continue // 她的文转图的回声：图片本身不进数据库，06 另存了一份（06 §4.2）
				}
				if v, ok := d[k]; ok && v != nil && onebot.Str(v) != "" {
					seg.Data[k] = onebot.Str(v)
				}
			}
			images++
			if images <= l.imgMax {
				n.images = append(n.images, imageRef{idx: len(n.segs), url: onebot.Str(d["url"])})
			} else {
				seg.Data["limited"] = true
				n.flags = addFlag(n.flags, "IMAGE_LIMITED")
			}
		case "mface":
			seg.Data = mfaceData(d)
			if url := onebot.Str(d["url"]); url != "" {
				images++
				if images <= l.imgMax {
					seg.Data["has_media"] = true
					n.images = append(n.images, imageRef{idx: len(n.segs), url: url})
				} else {
					seg.Data["limited"] = true
					n.flags = addFlag(n.flags, "IMAGE_LIMITED")
				}
			}
		case "face":
			seg.Data = faceData(d)
		case "record":
			seg.Data["file_size"] = onebot.Str(d["file_size"])
		case "video":
			v := videoRef{idx: len(n.segs), origName: extractFileName(d), file: safeFileName(onebot.Str(d["file"])),
				fileID: strings.TrimSpace(onebot.Str(d["file_id"])), fileSize: strings.TrimSpace(onebot.Str(d["file_size"])),
				url: onebot.Str(d["url"])}
			n.videos = append(n.videos, v)
			if v.file != "" {
				seg.Data["file"] = v.file
			}
			if v.fileID != "" {
				seg.Data["file_id"] = v.fileID
			}
			if v.fileSize != "" {
				seg.Data["file_size"] = v.fileSize
			}
		case "forward":
			n.forwardID = onebot.Str(d["id"])
			seg.Data["forward_id"] = n.forwardID
		case "json":
			for k, v := range parseCard(onebot.Str(d["data"])) {
				seg.Data[k] = v
			}
		case "file":
			name := extractFileName(d)
			seg.Data = attachmentData("name", name, d, "file_size", "file_id", "busid")
			if strings.HasSuffix(strings.ToLower(name), ".svg") {
				n.svgFiles = append(n.svgFiles, svgFileRef{
					idx: len(n.segs), origName: name, file: safeFileName(onebot.Str(d["file"])),
					fileID: onebot.Str(seg.Data["file_id"]), busID: onebot.Str(seg.Data["busid"]),
					fileSize: onebot.Str(seg.Data["file_size"]), url: onebot.Str(d["url"]),
				})
			}
		case "poke":
			seg.Data["type"] = onebot.Str(d["type"])
		}
		if len(seg.Data) == 0 {
			seg.Data = nil
		}
		n.segs = append(n.segs, seg)
	}
	n.text = text.String()
	nt := normName(n.text)
	for _, name := range names {
		if name != "" && strings.Contains(nt, name) {
			n.nameMention = true
			break
		}
	}
	return n
}

// parseCard 从分享卡片（json 段，P-27）中取出来源、标题、简介、跳转链接，不访问链接。
func parseCard(s string) map[string]any {
	out := map[string]any{}
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return out
	}
	root, _ := v.(map[string]any)
	if app := onebot.Str(root["app"]); app != "" {
		out["app"] = app
	}
	want := map[string]string{"title": "title", "desc": "desc", "tag": "source", "jumpUrl": "url", "qqdocurl": "url"}
	var walk func(any, int)
	walk = func(x any, depth int) {
		if depth > 4 {
			return
		}
		switch m := x.(type) {
		case map[string]any:
			for k, val := range m {
				if dst, ok := want[k]; ok {
					if str, ok := val.(string); ok && str != "" {
						if _, set := out[dst]; !set {
							out[dst] = str
						}
					}
				}
				walk(val, depth+1)
			}
		case []any:
			for _, e := range m {
				walk(e, depth+1)
			}
		}
	}
	walk(root["meta"], 0)
	return out
}
