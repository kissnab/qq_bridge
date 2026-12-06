package brain

// Tokens 是一次请求或一段运行的用量（00 §6.5）。输入侧三项：输入、缓存写入、缓存读取。
type Tokens struct {
	Input      int64 `json:"input"`
	CacheWrite int64 `json:"cache_write"`
	CacheRead  int64 `json:"cache_read"`
	Output     int64 `json:"output"`
}

// Add 返回两者之和。
func (t Tokens) Add(o Tokens) Tokens {
	return Tokens{t.Input + o.Input, t.CacheWrite + o.CacheWrite, t.CacheRead + o.CacheRead, t.Output + o.Output}
}

// Sub 返回差值。
func (t Tokens) Sub(o Tokens) Tokens {
	return Tokens{t.Input - o.Input, t.CacheWrite - o.CacheWrite, t.CacheRead - o.CacheRead, t.Output - o.Output}
}

// InputSide 是输入侧合计。
func (t Tokens) InputSide() int64 { return t.Input + t.CacheWrite + t.CacheRead }

// ModelUsage 是会话累计、按模型分开的用量（result.modelUsage）。
type ModelUsage map[string]Tokens

// DiffUsage 计算两次 ModelUsage 之间的差值。
func DiffUsage(end, base ModelUsage) ModelUsage {
	out := ModelUsage{}
	for m, t := range end {
		out[m] = t.Sub(base[m])
	}
	return out
}
