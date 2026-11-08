package output

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 需要真的字体：设置 TEXTIMAGE_FONTS 为放有 NotoSansCJK-Regular.ttc、NotoSansCJK-Bold.ttc 的目录。可选 TEXTIMAGE_OUT 保存样张。
func fonts(t *testing.T) *TextImage {
	dir := os.Getenv("TEXTIMAGE_FONTS")
	if dir == "" {
		t.Skip("没有设置 TEXTIMAGE_FONTS")
	}
	ti, err := NewTextImage(filepath.Join(dir, "NotoSansCJK-Regular.ttc"), filepath.Join(dir, "NotoSansCJK-Bold.ttc"))
	if err != nil {
		t.Fatal(err)
	}
	return ti
}

func TestTextImageRender(t *testing.T) {
	ti := fonts(t)
	body := "周末去了一趟杭州，记一下。\n\n第一天早上到的西湖，人比想象中少。沿着苏堤走了一圈，风很大，但是很舒服。中午在附近吃了片儿川，汤头很鲜。\n\nEnglish words like JavaScript and https://example.com/a-very-long-path-that-should-wrap-somewhere should not break badly.\n\n" +
		strings.Repeat("第二天下雨，就在民宿里看书。", 20)
	pages, err := ti.Render("杭州两日", body)
	if err != nil || len(pages) != 1 {
		t.Fatalf("%d %v", len(pages), err)
	}
	img, err := png.Decode(bytes.NewReader(pages[0]))
	if err != nil || img.Bounds().Dx() != imgWidth {
		t.Fatal(err)
	}
	if out := os.Getenv("TEXTIMAGE_OUT"); out != "" {
		os.WriteFile(out, pages[0], 0o644)
	}
	// 5,000 字（长文段的上限）：两张以内
	pages, err = ti.Render("", strings.Repeat("这是一段很长的文字，用来测试分页。", 300))
	if err != nil || len(pages) != 2 {
		t.Fatalf("%d %v", len(pages), err)
	}
	if _, err := ti.Render("", strings.Repeat("很长\n", 3000)); err != ErrTooTall {
		t.Fatalf("want too tall, got %v", err)
	}
}

func TestTextImageMissingFont(t *testing.T) {
	if _, err := NewTextImage("/nonexistent/a.ttc", "/nonexistent/b.ttc"); err == nil {
		t.Fatal("no error")
	}
}
