// Package svg accepts a bounded, static subset of SVG for local preview.
package svg

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const (
	MaxBytes        = 2 << 20
	MaxElements     = 20000
	MaxDepth        = 64
	MaxRenderEdge   = 1024
	MaxRenderPixels = 2_000_000
)

var (
	ErrTooLarge          = errors.New("svg limit exceeded")
	ErrUnsafeSVG         = errors.New("unsafe svg")
	ErrInvalidSVG        = errors.New("invalid svg")
	ErrRenderUnavailable = errors.New("resvg unavailable")
	ErrRenderFailed      = errors.New("svg render failed")
)

type Metadata struct {
	Width, Height float64
	HasSize       bool
}

func ValidateFile(path string) (Metadata, error) {
	f, err := os.Open(path)
	if err != nil {
		return Metadata{}, err
	}
	defer f.Close()
	return Validate(f)
}

func Validate(r io.Reader) (Metadata, error) {
	return parse(r, nil)
}

func parse(r io.Reader, text *strings.Builder) (Metadata, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxBytes+1))
	if err != nil {
		return Metadata{}, err
	}
	if len(data) > MaxBytes {
		return Metadata{}, ErrTooLarge
	}
	if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		return Metadata{}, ErrUnsafeSVG
	}
	d := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	var meta Metadata
	var style strings.Builder
	var stack [MaxDepth + 1]visibility
	depth, count, inStyle := 0, 0, false
	for {
		token, err := d.Token()
		if err == io.EOF && count > 0 && depth == 0 {
			return meta, nil
		}
		if err != nil {
			return Metadata{}, ErrInvalidSVG
		}
		switch el := token.(type) {
		case xml.Directive:
			return Metadata{}, ErrUnsafeSVG
		case xml.ProcInst:
			if el.Target != "xml" || count != 0 {
				return Metadata{}, ErrUnsafeSVG
			}
		case xml.StartElement:
			count++
			depth++
			if count > MaxElements || depth > MaxDepth {
				return Metadata{}, ErrTooLarge
			}
			name := strings.ToLower(el.Name.Local)
			if depth == 1 {
				if count != 1 || name != "svg" {
					return Metadata{}, ErrInvalidSVG
				}
				meta, err = dimensions(el.Attr)
				if err != nil {
					return Metadata{}, err
				}
			}
			if inStyle || !safeElement(name, el.Attr) {
				return Metadata{}, ErrUnsafeSVG
			}
			inStyle = name == "style"
			if text != nil {
				stack[depth] = stack[depth-1].child(name, el.Attr)
				if stack[depth].collect && !stack[depth-1].collect {
					text.WriteByte(' ')
				}
			}
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(el)) != 0 {
				return Metadata{}, ErrInvalidSVG
			}
			if inStyle {
				style.Write(el)
			} else if text != nil && stack[depth].collect {
				text.Write(el)
			}
		case xml.EndElement:
			if inStyle {
				if !safeCSS(style.String(), true) {
					return Metadata{}, ErrUnsafeSVG
				}
				style.Reset()
				inStyle = false
			}
			depth--
		}
	}
}

func dimensions(attrs []xml.Attr) (Metadata, error) {
	var m Metadata
	for _, a := range attrs {
		key := strings.ToLower(a.Name.Local)
		v := strings.TrimSpace(a.Value)
		switch key {
		case "viewbox":
			parts := strings.Fields(strings.ReplaceAll(v, ",", " "))
			if len(parts) != 4 {
				return Metadata{}, ErrInvalidSVG
			}
			var box [4]float64
			for i, part := range parts {
				n, err := strconv.ParseFloat(part, 64)
				if err != nil || math.IsNaN(n) || math.Abs(n) > 1e9 || i >= 2 && n < 1e-9 {
					return Metadata{}, ErrInvalidSVG
				}
				box[i] = n
			}
			m.Width, m.Height, m.HasSize = box[2], box[3], true
		case "width", "height":
			v = strings.ToLower(v)
			if v == "" || v == "auto" {
				continue
			}
			value := strings.TrimRight(v, "abcdefghijklmnopqrstuvwxyz%")
			n, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil || !(n >= 1e-9 && n <= 1e9) {
				return Metadata{}, ErrInvalidSVG
			}
			if unit := v[len(value):]; m.HasSize || unit != "" && unit != "px" {
				continue
			}
			if key == "width" {
				m.Width = n
			} else {
				m.Height = n
			}
		}
	}
	m.HasSize = m.Width > 0 && m.Height > 0
	return m, nil
}

func safeElement(name string, attrs []xml.Attr) bool {
	switch name {
	case "script", "foreignobject", "iframe", "object", "embed", "applet", "audio", "video",
		"image", "feimage", "handler", "listener", "animate", "animatemotion", "animatetransform", "set", "mpath":
		return false
	}
	for _, attr := range attrs {
		key := strings.ToLower(attr.Name.Local)
		if strings.HasPrefix(key, "on") {
			return false
		}
		if key == "href" || key == "src" {
			if attr.Value != "" && !fragment(attr.Value) {
				return false
			}
		} else if !safeCSS(attr.Value, key == "style") {
			return false
		}
	}
	return true
}

func fragment(v string) bool {
	return len(v) > 1 && v[0] == '#' && strings.IndexFunc(v, unicode.IsControl) < 0 &&
		strings.IndexFunc(v, unicode.IsSpace) < 0 && !strings.ContainsAny(v, "'\"()")
}

var (
	cssComment = regexp.MustCompile("(?s)/\\*.*?\\*/")
	badCSS     = regexp.MustCompile("(?i)@\\s*import|expression\\s*\\(|-moz-binding|behavior\\s*:")
	urlStart   = regexp.MustCompile("(?i)url\\s*\\(")
)

func safeCSS(v string, style bool) bool {
	// Reject escapes instead of attempting a second, partial CSS decoder.
	if strings.Contains(v, "\\") {
		return false
	}
	if strings.Contains(v, "/*") {
		v = cssComment.ReplaceAllString(v, "")
	}
	if style && badCSS.MatchString(v) {
		return false
	}
	for {
		loc := urlStart.FindStringIndex(v)
		if loc == nil {
			return true
		}
		arg, rest, ok := strings.Cut(v[loc[1]:], ")")
		if !ok {
			return false
		}
		arg = strings.TrimSpace(arg)
		if len(arg) >= 2 && (arg[0] == '"' || arg[0] == '\'') && arg[len(arg)-1] == arg[0] {
			arg = strings.TrimSpace(arg[1 : len(arg)-1])
		}
		if !fragment(arg) {
			return false
		}
		v = rest
	}
}
