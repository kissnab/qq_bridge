package svg

import (
	"encoding/xml"
	"io"
	"os"
	"strconv"
	"strings"
)

type visibility struct {
	hidden, collect bool
}

func (parent visibility) child(name string, attrs []xml.Attr) visibility {
	if parent.hidden || name == "defs" || name == "style" || name == "metadata" {
		return visibility{hidden: true}
	}
	for _, attr := range attrs {
		key := strings.ToLower(attr.Name.Local)
		if key == "hidden" || hiddenProperty(key, attr.Value) {
			return visibility{hidden: true}
		}
		if key == "style" {
			for decl := range strings.SplitSeq(cssComment.ReplaceAllString(attr.Value, ""), ";") {
				k, v, _ := strings.Cut(decl, ":")
				if hiddenProperty(strings.ToLower(strings.TrimSpace(k)), v) {
					return visibility{hidden: true}
				}
			}
		}
	}
	switch name {
	case "title", "desc", "text", "tspan":
		parent.collect = true
	}
	return parent
}

func hiddenProperty(key, value string) bool {
	value, _, _ = strings.Cut(value, "!")
	value = strings.TrimSpace(value)
	switch key {
	case "display":
		return strings.EqualFold(value, "none")
	case "visibility":
		return strings.EqualFold(value, "hidden") || strings.EqualFold(value, "collapse")
	case "opacity":
		n, err := strconv.ParseFloat(strings.TrimSuffix(value, "%"), 64)
		return err == nil && n <= 0
	}
	return false
}

func ExtractTextFile(path string, maxRunes int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return ExtractText(f, maxRunes)
}

func ExtractText(r io.Reader, maxRunes int) (string, error) {
	var text strings.Builder
	if _, err := parse(r, &text); err != nil {
		return "", err
	}
	if maxRunes <= 0 {
		maxRunes = 600
	}
	s := strings.Join(strings.Fields(text.String()), " ")
	var out strings.Builder
	for _, c := range s {
		if maxRunes == 0 {
			out.WriteRune('…')
			break
		}
		switch c {
		case '<':
			c = '＜'
		case '>':
			c = '＞'
		}
		out.WriteRune(c)
		maxRunes--
	}
	return out.String(), nil
}
