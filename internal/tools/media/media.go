// Package media 是 view_image 工具（10 §5）：只做参数和结果的翻译，逻辑在 internal/media 或回放空间的 Viewer 中。
package media

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/kissnab/claude_bridge/internal/gateway"
	img "github.com/kissnab/claude_bridge/internal/media"
)

// Provider 提供 view_image。
type Provider struct {
	V     img.Viewer
	Kinds []string // 允许的唤醒类型
}

const schema = `{
  "type": "object",
  "properties": {
    "ref": {
      "type": "string",
      "description": "图片或 SVG 文件编号 med_xxx，或消息段编号 m1234#0（顶层段下标从 0 开始），消息只有一个可查看段时可简写为 m1234"
    }
  },
  "required": ["ref"],
  "additionalProperties": false
}`

const desc = `查看当前会话中的图片或 SVG 文件的静态预览。查不到别的群或私聊。
每次调用看一张图。别人直接发图给你时优先查看与问题最相关的图；没调用这个工具看过的图不要假装看到。`

type args struct {
	Ref string `json:"ref"`
}

// Tools 实现 gateway.Provider（10 §5.1）。
func (p Provider) Tools() []gateway.ToolDef {
	return []gateway.ToolDef{{
		Name:            "view_image",
		Description:     desc,
		InputSchema:     json.RawMessage(schema),
		Kinds:           p.Kinds,
		Timeout:         10 * time.Second,
		MaxPerAttempt:   6,
		MaxResultTokens: 2400,
		Handler:         p.run,
	}}
}

func (p Provider) run(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	var a args
	if len(c.Args) > 0 {
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return gateway.Result{}, gateway.ArgError{Msg: "参数不是有效的 JSON"}
		}
	}
	if a.Ref == "" {
		return gateway.Result{}, gateway.ArgError{Msg: "缺少 ref 参数，例如 med_xxx 或 m1234#0"}
	}
	res, err := p.V.View(ctx, img.ViewSpec{Chat: c.Chat, Ref: a.Ref})
	if err != nil {
		return gateway.Result{}, err
	}
	if res.ArgErr != "" {
		return gateway.Result{}, gateway.ArgError{Msg: res.ArgErr}
	}
	meta := map[string]any{
		"msg_seq": res.MsgSeq,
		"seg_idx": res.SegIdx,
	}
	if res.MedID != "" {
		meta["med_id"] = res.MedID
	}
	if res.Image == nil {
		if res.Note != "" && (res.SegIdx < 0 || res.Note == img.UnsafeSVGNote) {
			meta["note"] = res.Note
		}
		ctl := gateway.CtlNotFound
		switch res.Reason {
		case "MEDIA_PENDING":
			ctl = gateway.CtlMediaPending
		case "MEDIA_EXPIRED":
			ctl = gateway.CtlMediaExpired
		case "MEDIA_UNAVAILABLE", "MEDIA_FILE_MISSING":
			ctl = gateway.CtlMediaUnavailable
			if res.Note == img.UnsafeSVGNote {
				ctl = gateway.CtlMediaUnsafeSVG
			}
		case "MEDIA_DECODE_LIMIT", "MEDIA_ENCODE_TOO_LARGE":
			ctl = gateway.CtlMediaTooLarge
		}
		return gateway.Result{
			Items:  []gateway.Item{{Control: ctl}},
			Reason: res.Reason,
			Meta:   meta,
		}, nil
	}

	im := res.Image
	meta["orig_w"] = im.OrigW
	meta["orig_h"] = im.OrigH
	meta["cand_w"] = im.Width
	meta["cand_h"] = im.Height
	meta["cand_bytes"] = len(im.Data)
	meta["cand_mime"] = im.MIME
	meta["est_img_tokens"] = im.EstTokens
	meta["is_gif"] = im.IsGIF

	ref := res.MedID
	if res.SegIdx >= 0 || ref == "" {
		ref = fmt.Sprintf("m%d#%d", res.MsgSeq, res.SegIdx)
	}
	note := fmt.Sprintf("图片 %s（%dx%d）", ref, im.Width, im.Height)
	if res.IsSVG {
		meta["is_svg"] = true
		note = fmt.Sprintf("SVG 文件 %s（%dx%d）", ref, im.Width, im.Height)
		if res.ExtraText != "" {
			note += "\nSVG 可见文字：" + res.ExtraText
		}
	} else if im.IsGIF {
		note += "（这是动图，当前展示第一帧）"
	}
	var sources []string
	if res.MsgSeq > 0 {
		sources = append(sources, "msg:"+strconv.FormatInt(res.MsgSeq, 10))
	}
	if res.MedID != "" {
		sources = append(sources, "med:"+res.MedID)
	}
	return gateway.Result{
		Items: []gateway.Item{{
			Text: note,
			Image: &gateway.ImagePart{
				Data:      im.Data,
				MIME:      im.MIME,
				Width:     im.Width,
				Height:    im.Height,
				EstTokens: im.EstTokens,
			},
			Sources: sources,
		}},
		Meta: meta,
	}, nil
}
