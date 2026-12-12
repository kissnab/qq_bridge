package visibility

import (
	"encoding/binary"
	"math"
	"strings"
	"unicode"

	"github.com/kissnab/claude_bridge/internal/store"
)

// BigramScore 计算两段文本基于 store.Bigrams 的重叠相关分（0.0 ~ 1.0）。
// 采用 0.85 * Szymkiewicz–Simpson 重叠系数 + 0.15 * Jaccard 系数，兼顾短查询命中与长文本区分度。
func BigramScore(a, b string) float64 {
	ta := uniqueFields(store.Bigrams(a))
	tb := uniqueFields(store.Bigrams(b))
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	small, large := ta, tb
	if len(small) > len(large) {
		small, large = large, small
	}
	inter := 0
	for k := range small {
		if large[k] {
			inter++
		}
	}
	if inter == 0 {
		return 0
	}
	overlap := float64(inter) / float64(len(small))
	union := len(ta) + len(tb) - inter
	jaccard := float64(inter) / float64(union)
	return 0.85*overlap + 0.15*jaccard
}

// ValidContentRuneCount 统计文本中有效的汉字、字母与数字字符数（MR-01 过滤“早”“嗯”等单字寒暄）。
func ValidContentRuneCount(s string) int {
	n := 0
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

func uniqueFields(s string) map[string]bool {
	fs := strings.Fields(s)
	if len(fs) == 0 {
		return nil
	}
	m := make(map[string]bool, len(fs))
	for _, f := range fs {
		m[f] = true
	}
	return m
}

// EncodeVector 将 float32 向量单位归一化后编码为小端字节序列（07 §2.5）。
func EncodeVector(v []float32) []byte {
	if len(v) == 0 {
		return nil
	}
	norm := NormalizeVector(v)
	buf := make([]byte, len(norm)*4)
	for i, x := range norm {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(x))
	}
	return buf
}

// DecodeVector 从小端字节序列解码 float32 向量。
func DecodeVector(b []byte) []float32 {
	if len(b) == 0 || len(b)%4 != 0 {
		return nil
	}
	n := len(b) / 4
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}

// NormalizeVector 返回单位归一化后的向量副本。
func NormalizeVector(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	out := make([]float32, len(v))
	if sum == 0 {
		return out
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

// CosineDot 计算两个单位向量的余弦相似度（点积），长度不匹配返回 0。
func CosineDot(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var sum float64
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	if sum < 0 {
		return 0
	}
	if sum > 1 {
		return 1
	}
	return sum
}
