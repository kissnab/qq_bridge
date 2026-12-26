package web

import (
	"compress/gzip"
	"html"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

var charsetHint = regexp.MustCompile(`(?i)\bcharset\s*=\s*["']?([a-z0-9_-]+)`)

func extract(resp *http.Response, limit int64) (title, body, problem string) {
	typ, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return "", "", "无法识别网页类型。"
	}
	isHTML := typ == "text/html" || typ == "application/xhtml+xml"
	switch typ {
	case "text/html", "application/xhtml+xml", "text/plain", "text/markdown", "application/json",
		"application/xml", "text/xml", "application/rss+xml", "application/atom+xml":
	default:
		return "", "", "只支持网页和文本，无法读取这种文件。"
	}
	var r io.Reader = resp.Body
	switch strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))) {
	case "", "identity":
	case "gzip":
		gz, err := gzip.NewReader(r)
		if err != nil {
			return "", "", "网页解压失败。"
		}
		defer gz.Close()
		r = gz
	default:
		return "", "", "不支持这种压缩格式。"
	}
	data, err := io.ReadAll(io.LimitReader(r, limit))
	if err != nil {
		return "", "", "网页数据不完整。"
	}
	charset := params["charset"]
	if charset == "" && isHTML {
		if m := charsetHint.FindSubmatch(data[:min(len(data), 4096)]); m != nil {
			charset = string(m[1])
		}
	}
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "gbk", "gb2312", "gb18030":
		data, err = simplifiedchinese.GB18030.NewDecoder().Bytes(data)
		if err != nil {
			return "", "", "网页编码无法识别。"
		}
	}
	body = strings.ToValidUTF8(string(data), "�")
	if isHTML {
		title, body = htmlText(body)
	}
	title, body = cleanText(title), cleanText(body)
	if body == "" {
		return "", "", "页面需要登录或没有可读正文。"
	}
	return title, body, ""
}

func cleanText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.Map(func(r rune) rune {
		switch r {
		case '<':
			return '＜'
		case '>':
			return '＞'
		case '\n', '\t':
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	var b strings.Builder
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(line)
		}
	}
	return b.String()
}

var (
	tagStart = regexp.MustCompile(`^<(/?)([a-zA-Z][a-zA-Z0-9:-]*|![a-zA-Z]+)\b`)
	metaAttr = regexp.MustCompile(`(?i)\s(name|property|content)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
	titleEnd = regexp.MustCompile(`(?i)</title\s*>`)
	rawEnd   = regexp.MustCompile(`(?i)</(script|style)\s*>`)
)

func metaValue(tag string) (key, value string) {
	for _, m := range metaAttr.FindAllStringSubmatch(tag, -1) {
		v := m[2] + m[3] + m[4]
		if strings.EqualFold(m[1], "content") {
			value = html.UnescapeString(v)
		} else {
			key = strings.ToLower(v)
		}
	}
	return key, value
}

// 引号内的 > 不是标签结束符。未闭合的标签丢弃到输入末尾。
func tagSize(s string) int {
	var quote byte
	for i := 1; i < len(s); i++ {
		if quote != 0 {
			if s[i] == quote {
				quote = 0
			}
		} else if s[i] == '"' || s[i] == '\'' {
			quote = s[i]
		} else if s[i] == '>' {
			return i + 1
		}
	}
	return len(s)
}

func paragraphs(s string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(s, "\n") {
		if text := strings.Join(strings.Fields(line), " "); text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(text)
		}
	}
	return b.String()
}

// 单次扫描，正文与主体区域分开累积。忽略块按同名嵌套深度跳过，
// script/style 按原始文本跳过，避免脚本内的比较符干扰后续正文。
func htmlText(s string) (string, string) {
	var title, body, main, article strings.Builder
	var ogTitle, description, skip string
	var depth, mainDepth, articleDepth int
	var inHead, ended bool
	write := func(text string) {
		if depth > 0 || ended {
			return
		}
		if inHead {
			return
		}
		body.WriteString(text)
		if mainDepth > 0 {
			main.WriteString(text)
		}
		if articleDepth > 0 {
			article.WriteString(text)
		}
	}
	for len(s) > 0 {
		if strings.HasPrefix(s, "<!--") {
			_, s, _ = strings.Cut(s[4:], "-->")
			continue
		}
		m := tagStart.FindStringSubmatch(s)
		if m == nil {
			n := strings.IndexByte(s[1:], '<') + 1
			if n == 0 {
				n = len(s)
			}
			write(html.UnescapeString(s[:n]))
			s = s[n:]
			continue
		}
		n := tagSize(s)
		tag := s[:n]
		s = s[n:]
		name, closeTag := strings.ToLower(m[2]), m[1] == "/"
		self := strings.HasSuffix(tag, "/>")
		if (name == "script" || name == "style") && !closeTag && !self {
			for {
				end := rawEnd.FindStringSubmatchIndex(s)
				if end == nil {
					s = ""
					break
				}
				match := strings.EqualFold(s[end[2]:end[3]], name)
				s = s[end[1]:]
				if match {
					break
				}
			}
			continue
		}
		if depth > 0 {
			if name == skip && !self {
				if closeTag {
					depth--
				} else {
					depth++
				}
			}
			continue
		}
		switch name {
		case "nav", "footer", "noscript", "template", "iframe", "svg", "canvas":
			if !closeTag && !self {
				skip, depth = name, 1
			}
		case "title":
			if !closeTag && !self {
				if end := titleEnd.FindStringIndex(s); end != nil {
					title.WriteString(html.UnescapeString(s[:end[0]]))
					s = s[end[1]:]
				} else {
					s = ""
				}
			}
		case "meta":
			key, value := metaValue(tag)
			switch key {
			case "og:title":
				ogTitle = value
			case "description", "og:description":
				description = value
			}
		case "head":
			inHead = !closeTag
		case "body":
			inHead, ended = false, closeTag
			if !closeTag {
				body.Reset()
			}
		case "main", "article":
			write("\n")
			level := &mainDepth
			if name == "article" {
				level = &articleDepth
			}
			if closeTag {
				*level = max(0, *level-1)
			} else if !self {
				*level += 1
			}
		case "p", "div", "br", "li", "h1", "h2", "h3", "h4", "h5", "h6", "tr", "blockquote", "pre", "section", "hr":
			write("\n")
		}
	}
	t := strings.TrimSpace(title.String())
	if t == "" {
		t = ogTitle
	}
	for _, area := range []string{article.String(), main.String()} {
		if text := paragraphs(area); utf8.RuneCountInString(text) >= 80 {
			return t, text
		}
	}
	text := paragraphs(body.String())
	if desc := paragraphs(description); desc != "" {
		if text == "" {
			text = desc
		} else if utf8.RuneCountInString(text) < 80 && !strings.Contains(text, desc) {
			text = desc + "\n" + text
		}
	}
	return t, text
}
