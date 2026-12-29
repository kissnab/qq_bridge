package webui

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/kissnab/claude_bridge/internal/ops"
	"github.com/kissnab/claude_bridge/internal/sticker"
)

const stickerUploadLimit = 2 << 20

func (s *Server) handleStickers(w http.ResponseWriter, r *http.Request) {
	dir := filepath.Join(s.opts.RootDir, "data", "stickers")
	id := r.PathValue("id")
	var a ops.StickerCtlRequest
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		a.Action, a.Query = "list", r.URL.Query().Get("q")
		if id != "" {
			a.Action = "get"
		}
	case http.MethodDelete:
		a.Action = "delete"
	case http.MethodPatch:
		var fields sticker.MetaPatch
		if err := decodeJSON(w, r, &fields); err != nil {
			writeError(w, 400, "编辑参数无效")
			return
		}
		a.Action, a.Patch = "update", &fields
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, stickerUploadLimit+(64<<10))
		if err := r.ParseMultipartForm(stickerUploadLimit); err != nil {
			writeError(w, 400, "请上传不超过 2 MiB 的图片")
			return
		}
		defer r.MultipartForm.RemoveAll()
		src, header, err := r.FormFile("file")
		if err != nil {
			writeError(w, 400, "缺少图片文件")
			return
		}
		defer src.Close()
		if header.Size < 1 || header.Size > stickerUploadLimit {
			writeError(w, 413, "图片不能为空或超过 2 MiB")
			return
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			writeError(w, 500, "无法创建收藏目录")
			return
		}
		f, err := os.CreateTemp(dir, ".upload-*")
		if err != nil {
			writeError(w, 500, "无法创建临时文件")
			return
		}
		defer os.Remove(f.Name()) // bridge 离线或请求中断时兜底
		n, err := io.Copy(f, io.LimitReader(src, stickerUploadLimit+1))
		if closeErr := f.Close(); err != nil || closeErr != nil || n != header.Size {
			writeError(w, 500, "写入临时文件失败")
			return
		}
		a.Action, a.TempName = "import_file", filepath.Base(f.Name())
		a.Meaning, a.Tags, a.OCRText = r.PostFormValue("meaning"), r.PostFormValue("tags"), r.PostFormValue("ocr_text")
	}
	a.ID = id
	if len(a.Query) > 512 || len(id)+len(a.Meaning)+len(a.Tags)+len(a.OCRText) > 4096 {
		writeError(w, 400, "参数过长")
		return
	}
	raw, err := json.Marshal(a)
	if err != nil || len(raw) > 24<<10 {
		writeError(w, 400, "参数无效")
		return
	}
	resp, err := ops.CallCtl(s.sockPath(), []string{"__stickers", string(raw)}, 15*time.Second)
	if err != nil || resp.Stickers == nil {
		writeError(w, 503, "无法连接 bridge 的表情包服务")
		return
	}
	result := resp.Stickers
	if !result.OK {
		code := http.StatusBadRequest
		if result.NotFound {
			code = http.StatusNotFound
		}
		writeError(w, code, result.Error)
		return
	}
	if a.Action != "get" {
		writeJSON(w, http.StatusOK, result)
		return
	}
	row := result.Item
	if row == nil || row.ID != id || !sticker.ValidFile(*row) {
		writeError(w, 404, "图片不存在")
		return
	}
	path := filepath.Join(dir, row.SHA256+row.Ext)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		writeError(w, 404, "图片不存在")
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeError(w, 404, "图片无法读取")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(st, info) {
		writeError(w, 404, "图片已变更")
		return
	}
	w.Header().Set("Content-Type", row.MIME)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, row.SHA256+row.Ext, info.ModTime(), f)
}
