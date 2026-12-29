package svg

import (
	"strings"
	"testing"
)

func TestStaticSVG(t *testing.T) {
	const chart = `<?xml version="1.0"?><svg xmlns:xlink="http://www.w3.org/1999/xlink" width="50%" height="2px" viewBox="-10 0 300 150">
	<defs><linearGradient id="grad1"/></defs><style>.box { fill: URL( '#grad1' ) }</style>
	<g fill="url(#grad1)"><use xlink:href="#grad1"/><text>流程图</text></g></svg>`
	if m, err := Validate(strings.NewReader(chart)); err != nil || m != (Metadata{300, 150, true}) {
		t.Fatal(m, err)
	}
	if m, err := Validate(strings.NewReader(`<svg width="1.5px" height="3"/>`)); err != nil || m != (Metadata{1.5, 3, true}) {
		t.Fatal(m, err)
	}
	if m, err := Validate(strings.NewReader(`<svg width="100%" height="auto" viewBox="0 0 800 400"/>`)); err != nil || m != (Metadata{800, 400, true}) {
		t.Fatal(m, err)
	}
	check := func(input string, want error) {
		t.Helper()
		if _, err := Validate(strings.NewReader(input)); err != want {
			t.Errorf("%.80q got %v want %v", input, err, want)
		}
	}
	for _, bad := range []string{"", "<html/>", "<svg>", "<svg/><svg/>", "x<svg/>", `<svg width="-1"/>`,
		`<svg viewBox="0 0 NaN 1"/>`, `<svg height="1e30"/>`} {
		check(bad, ErrInvalidSVG)
	}
	for _, bad := range []string{"\x1f\x8b", "<!DOCTYPE svg><svg/>", `<!ENTITY a "foo"><svg/>`,
		"<?xml-stylesheet x?><svg/>", "<?other x?><svg/>"} {
		check(bad, ErrUnsafeSVG)
	}
	for _, name := range strings.Fields("script FOREIGNObject iframe object embed applet audio video image feImage handler listener animate animateMotion animateTransform set mpath") {
		check("<svg><"+name+"/></svg>", ErrUnsafeSVG)
	}
	for _, attr := range []string{`onLoad="x"`, `onclick="x"`, `href="https://x"`, `xlink:href="file:///a"`,
		`src="data:x"`, `href="javascript:x"`, `href="//host"`, `href="a.svg"`, `href="#a&#10;"`,
		`style="background:URL( 'data:x' )"`, `fill="url(#a) url(http://x)"`, `filter="url( a.svg )"`,
		`style="expression(1)"`, `style="behavior :x"`, `style="-moz-binding:x"`} {
		check("<svg "+attr+"/>", ErrUnsafeSVG)
	}
	for _, css := range []string{"@import 'http://x'", "u<!--x-->rl(file:///x)", "url(#id) Url('https://x')", `u\72l(x)`} {
		check("<svg><style>"+css+"</style></svg>", ErrUnsafeSVG)
	}
	check(strings.Repeat(" ", MaxBytes+1), ErrTooLarge)
	check("<svg>"+strings.Repeat("<g/>", MaxElements)+"</svg>", ErrTooLarge)
	check("<svg>"+strings.Repeat("<g>", MaxDepth)+strings.Repeat("</g>", MaxDepth)+"</svg>", ErrTooLarge)
}

func TestVisibleText(t *testing.T) {
	const input = `<svg><title>流程  图</title><desc>&lt;说明&gt;</desc>
	<defs><text>忽略</text></defs><metadata><title>忽略</title></metadata><style>忽略</style>
	<g display="none"><text>隐藏</text></g><g style="visibility: hidden !important"><text>隐藏</text></g>
	<text hidden="hidden">隐藏</text><text opacity="0">隐藏</text>
	<text>甲<tspan>乙</tspan><tspan style="opacity:0.00">隐藏</tspan></text></svg>`
	for limit, want := range map[int]string{0: "流程 图 ＜说明＞ 甲乙", 2: "流程…"} {
		if got, err := ExtractText(strings.NewReader(input), limit); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
}
