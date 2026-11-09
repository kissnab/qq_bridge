package output

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

// 文转图的版式（06 §4.2）[初始值]。
const (
	imgWidth     = 720
	imgMargin    = 40
	bodySize     = 28
	titleSize    = 34
	maxImgHeight = 10000
	maxImages    = 2
)

var (
	imgBG    = color.RGBA{0xFA, 0xF8, 0xF5, 0xFF}
	imgText  = color.RGBA{0x22, 0x22, 0x22, 0xFF}
	imgTitle = color.RGBA{0x11, 0x11, 0x11, 0xFF}
)

// ErrTooTall 表示两张图放不下，改用合并转发（06 §4.4）。
var ErrTooTall = errors.New("长内容超过两张图")

// TextImage 把长内容画成图片（06 §4.2）：Noto Sans CJK SC，Go 直接绘制，不依赖浏览器。
type TextImage struct {
	mu          sync.Mutex // font.Face 不能并发使用（opentype 的文档），不同会话的发送是并行的，整次渲染串行（评审 C-05）
	body, title font.Face
}

// loadSC 从字体集合（.ttc）中取出简体中文的字体。也接受单个字体文件。
func loadSC(path string) (*opentype.Font, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := opentype.ParseCollection(b)
	if err != nil {
		return nil, err
	}
	var buf sfnt.Buffer
	for i := 0; i < c.NumFonts(); i++ {
		f, err := c.Font(i)
		if err != nil {
			continue
		}
		if n, err := f.Name(&buf, sfnt.NameIDFamily); err == nil && strings.HasSuffix(strings.TrimSpace(n), " SC") {
			return f, nil
		}
	}
	if c.NumFonts() == 1 {
		return c.Font(0)
	}
	return nil, fmt.Errorf("%s 中没有简体中文（SC）字体", path)
}

// NewTextImage 读取正文和标题的字体。字体缺失时返回错误，调用方改用合并转发（AC-06-09）。
func NewTextImage(regular, bold string) (*TextImage, error) {
	r, err := loadSC(regular)
	if err != nil {
		return nil, err
	}
	b, err := loadSC(bold)
	if err != nil {
		return nil, err
	}
	body, err := opentype.NewFace(r, &opentype.FaceOptions{Size: bodySize, DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		return nil, err
	}
	title, err := opentype.NewFace(b, &opentype.FaceOptions{Size: titleSize, DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		return nil, err
	}
	return &TextImage{body: body, title: title}, nil
}

type line struct {
	text  string
	title bool
	gap   bool // 段落间的空行
}

// wrap 按字符宽度折行：中文逐字可断，连续的字母和数字尽量不断开。
func wrap(face font.Face, s string, width fixed.Int26_6) []string {
	var out []string
	var cur []rune
	curW := fixed.Int26_6(0)
	runes := []rune(s)
	for i := 0; i < len(runes); {
		// 一个“词”：连续的字母数字，或单个其他字符
		j := i + 1
		if isWordRune(runes[i]) {
			for j < len(runes) && isWordRune(runes[j]) {
				j++
			}
		}
		w := font.MeasureString(face, string(runes[i:j]))
		if closing(runes[i]) && len(cur) > 0 { // 行首不放收尾的标点：挂在上一行末尾
			cur = append(cur, runes[i])
			curW += w
			i = j
			continue
		}
		if curW+w > width && len(cur) > 0 {
			out = append(out, string(cur))
			cur, curW = nil, 0
			if unicode.IsSpace(runes[i]) { // 行首不留空格
				i = j
				continue
			}
		}
		if w > width { // 一个词比整行还宽：逐字断开
			for _, r := range runes[i:j] {
				rw := font.MeasureString(face, string(r))
				if curW+rw > width && len(cur) > 0 {
					out = append(out, string(cur))
					cur, curW = nil, 0
				}
				cur = append(cur, r)
				curW += rw
			}
		} else {
			cur = append(cur, runes[i:j]...)
			curW += w
		}
		i = j
	}
	if len(cur) > 0 || len(out) == 0 {
		out = append(out, string(cur))
	}
	return out
}

// closing 是不放在行首的标点。
func closing(r rune) bool {
	return strings.ContainsRune("，。、！？；：）」』》】〉…,.!?;:)", r)
}

func isWordRune(r rune) bool { return r < 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r)) }

// Render 返回 1–2 张 PNG。两张仍放不下时返回 ErrTooTall。
func (t *TextImage) Render(title, body string) ([][]byte, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	width := fixed.I(imgWidth - 2*imgMargin)
	var lines []line
	if title = strings.TrimSpace(title); title != "" {
		for _, l := range wrap(t.title, title, width) {
			lines = append(lines, line{text: l, title: true})
		}
		lines = append(lines, line{gap: true})
	}
	for i, para := range strings.Split(strings.ReplaceAll(strings.TrimSpace(body), "\r\n", "\n"), "\n") {
		if strings.TrimSpace(para) == "" {
			if i > 0 && !lines[len(lines)-1].gap {
				lines = append(lines, line{gap: true}) // 保留她写的空行作为段落间隔
			}
			continue
		}
		for _, l := range wrap(t.body, para, width) {
			lines = append(lines, line{text: l})
		}
	}
	bodyLH, titleLH := bodySize*16/10, titleSize*16/10 // 行高 1.6 倍
	h := func(l line) int {
		switch {
		case l.title:
			return titleLH
		case l.gap:
			return bodyLH / 2
		}
		return bodyLH
	}
	// 分页：在行边界上切开
	var pages [][]line
	cur, curH := []line{}, 2*imgMargin
	for _, l := range lines {
		if curH+h(l) > maxImgHeight && len(cur) > 0 {
			pages = append(pages, cur)
			cur, curH = []line{}, 2*imgMargin
		}
		cur = append(cur, l)
		curH += h(l)
	}
	pages = append(pages, cur)
	if len(pages) > maxImages {
		return nil, ErrTooTall
	}
	var out [][]byte
	for _, pg := range pages {
		height := 2 * imgMargin
		for _, l := range pg {
			height += h(l)
		}
		img := image.NewRGBA(image.Rect(0, 0, imgWidth, height))
		draw.Draw(img, img.Bounds(), &image.Uniform{imgBG}, image.Point{}, draw.Src)
		y := imgMargin
		for _, l := range pg {
			lh := h(l)
			if !l.gap {
				face, col, size := t.body, imgText, bodySize
				if l.title {
					face, col, size = t.title, imgTitle, titleSize
				}
				d := font.Drawer{Dst: img, Src: &image.Uniform{col}, Face: face,
					Dot: fixed.P(imgMargin, y+(lh+size)/2-size/8)} // 基线大致在行的垂直居中处
				d.DrawString(l.text)
			}
			y += lh
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return nil, err
		}
		out = append(out, buf.Bytes())
	}
	return out, nil
}
