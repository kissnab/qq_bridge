package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kissnab/claude_bridge/internal/sticker"
	"github.com/kissnab/claude_bridge/internal/store"
)

type StickerCtlRequest struct {
	Action   string             `json:"action"`
	Patch    *sticker.MetaPatch `json:"patch,omitempty"`
	ID       string             `json:"stk_id,omitempty"`
	Query    string             `json:"query,omitempty"`
	TempName string             `json:"temp_name,omitempty"`
	Meaning  string             `json:"meaning,omitempty"`
	Tags     string             `json:"tags,omitempty"`
	OCRText  string             `json:"ocr_text,omitempty"`
}

type StickerCtlResponse struct {
	OK       bool            `json:"ok"`
	Error    string          `json:"error,omitempty"`
	NotFound bool            `json:"not_found,omitempty"`
	Items    []store.Sticker `json:"items"`
	Item     *store.Sticker  `json:"item,omitempty"`
}

func (o *Ops) RegisterStickers(lib *sticker.Service) {
	o.Register(&Command{Name: "stickers", Desc: "查看表情包总数和最近 20 张收藏", QQ: true, Local: true,
		Run: func(ctx context.Context, r Request) (string, error) {
			rows, err := lib.List(ctx, "")
			if err != nil {
				return "", err
			}
			var b strings.Builder
			fmt.Fprintf(&b, "共 %d 张表情包", len(rows))
			for _, row := range rows[:min(len(rows), 20)] {
				fmt.Fprintf(&b, "\n%s | %s | %s | 使用 %d 次", row.ID, row.Meaning, row.Tags, row.UseCount)
			}
			return b.String(), nil
		}})
	o.Register(&Command{Name: "sticker", Usage: "del <stk_id>", Desc: "删除收藏的表情包", QQ: true, Local: true,
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) != 2 || r.Args[0] != "del" {
				return "用法：/sticker del <stk_id>", nil
			}
			if err := lib.Delete(ctx, r.Args[1]); err != nil {
				return "", err
			}
			return "已删除表情包", nil
		}})
	o.stickerCtl = func(ctx context.Context, a StickerCtlRequest) StickerCtlResponse {
		var result StickerCtlResponse
		var row store.Sticker
		var err error
		switch a.Action {
		case "list":
			result.Items, err = lib.List(ctx, a.Query)
			if result.Items == nil {
				result.Items = []store.Sticker{}
			}
		case "get":
			var ok bool
			row, ok, err = lib.Get(ctx, a.ID)
			if !ok && err == nil {
				err = sticker.ErrNotFound
			}
		case "import_file":
			row, err = lib.SaveFromTempFile(ctx, a.TempName, a.Meaning, a.Tags, a.OCRText)
		case "update":
			if a.Patch != nil {
				row, err = lib.PatchMeta(ctx, a.ID, *a.Patch)
			} else {
				row, err = lib.UpdateMeta(ctx, a.ID, a.Meaning, a.Tags, a.OCRText)
			}
		case "delete":
			err = lib.Delete(ctx, a.ID)
		default:
			err = sticker.ErrInvalid
		}
		if err != nil {
			for _, known := range []error{sticker.ErrNotFound, sticker.ErrLibraryFull, sticker.ErrInvalid} {
				if errors.Is(err, known) {
					return StickerCtlResponse{Error: known.Error(), NotFound: known == sticker.ErrNotFound}
				}
			}
			o.log.Warn("表情包操作失败", "action", a.Action, "err", err)
			return StickerCtlResponse{Error: "表情包操作失败"}
		}
		if row.ID != "" {
			result.Item = &row
		}
		result.OK = true
		return result
	}
}
