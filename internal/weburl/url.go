// Package weburl 提供分享卡片和网页工具共用的展示地址规范化。
package weburl

import (
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// 跟踪参数（05 §7.5 第 4 步）。
var tracking = map[string]bool{"spm": true, "from": true, "ref": true, "ref_src": true, "fbclid": true, "gclid": true, "msclkid": true, "yclid": true,
	"igshid": true, "si": true, "share_source": true, "share_medium": true, "vd_source": true, "mc_cid": true, "mc_eid": true, "_hsenc": true, "_hsmi": true,
	"wfr": true, "utm_source": true}

// Normalize 去掉跟踪参数、片段和末尾斜杠；不是 http(s) 的返回空。
func Normalize(raw string) (string, string) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", ""
	}
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.HasSuffix(u.Host, ":") {
		return "", ""
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return "", ""
		}
	}
	u.Host, u.Fragment, u.RawFragment = strings.ToLower(u.Host), "", ""
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", ""
	}
	for k := range q {
		if tracking[strings.ToLower(k)] || strings.HasPrefix(strings.ToLower(k), "utm_") {
			q.Del(k)
		}
	}
	u.RawQuery = q.Encode()
	u.RawPath = strings.TrimRight(u.EscapedPath(), "/")
	u.Path, _ = url.PathUnescape(u.RawPath)
	return u.String(), strings.TrimPrefix(u.Hostname(), "www.")
}
