package core

import "testing"

func TestFaceName(t *testing.T) {
	cases := map[string]string{
		"178":    "斜眼笑",
		" 277 ":  "汪汪",
		"264":    "捂脸",
		"286":    "魔鬼笑",
		"317":    "菜汪",
		"76":     "赞",
		"128522": "嘿嘿",
		"999999": "",
		"":       "",
	}
	for id, want := range cases {
		if got := FaceName(id); got != want {
			t.Errorf("FaceName(%q) = %q, want %q", id, got, want)
		}
	}
}
