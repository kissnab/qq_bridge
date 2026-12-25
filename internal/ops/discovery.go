package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/wake"
)

// No environment variable, binary, header or command line is accepted.
type DiscoveryRequest struct {
	Provider string `json:"provider"`
	Connection string `json:"connection,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
	Dialect string `json:"dialect,omitempty"`
	Proxy string `json:"proxy,omitempty"`
	Key string `json:"api_key,omitempty"`
	AllowLAN bool `json:"allow_lan,omitempty"`
}

type Model struct {
	ID string `json:"id"`
	GenerateContent bool `json:"generate_content,omitempty"`
}

type DiscoveryResult struct {
	OK bool `json:"ok"`
	Models []Model `json:"models,omitempty"`
	Error string `json:"error,omitempty"`
}

var modelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@+-]{0,191}$`)
var agyDiscovery sync.Mutex

func NewDiscovery(rt *wake.RuntimeStore, home string) func(context.Context, string) DiscoveryResult {
	return func(ctx context.Context, raw string) DiscoveryResult {
		var req DiscoveryRequest
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
			return DiscoveryResult{Error: "不支持的模型发现参数"}
		}
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		s := rt.Snapshot()
		var models []Model
		switch req.Provider {
		case "antigravity":
			if req != (DiscoveryRequest{Provider: "antigravity"}) || !agyDiscovery.TryLock() {
				return DiscoveryResult{Error: "agy 参数无效或已有探测在进行"}
			}
			defer agyDiscovery.Unlock()
			key := ""
			if s.Config().Brain.Antigravity.AuthMode == "api_key" {
				key = s.Credentials().GeminiAPIKey.Value()
			}
			models = discoverAgy(ctx, home, key)
		case "api":
			models = discoverAPI(ctx, s.Config(), s.Credentials(), req)
		}
		if len(models) == 0 {
			return DiscoveryResult{Error: "发现失败，请检查已保存连接、候选地址和凭证。手工清单已保留"}
		}
		return DiscoveryResult{OK: true, Models: models}
	}
}

const discoveryLimit = 2 << 20

type limitedOutput struct{ buf bytes.Buffer }

func (b *limitedOutput) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > discoveryLimit {
		return 0, errors.New("输出过大")
	}
	return b.buf.Write(p)
}

func discoverAgy(ctx context.Context, home, key string) []Model {
	cmd := exec.CommandContext(ctx, "agy", "models")
	cmd.WaitDelay = time.Second
	cmd.Env = []string{"PATH="+os.Getenv("PATH"), "HOME="+home, "TZ=Asia/Shanghai",
		"HTTPS_PROXY="+os.Getenv("HTTPS_PROXY"), "HTTP_PROXY="+os.Getenv("HTTP_PROXY"), "NO_PROXY="+os.Getenv("NO_PROXY")}
	if key != "" {
		cmd.Env = append(cmd.Env, "GEMINI_API_KEY="+key)
	}
	var out limitedOutput
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return nil
	}
	var result []Model
	seen := map[string]bool{}
	for _, line := range strings.Split(out.buf.String(), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || !strings.Contains(f[0], "-") || !validID(f[0], key) || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		result = append(result, Model{ID: f[0]})
	}
	return result
}

func validID(id, key string) bool {
	return modelID.MatchString(id) && (key == "" || !strings.Contains(id, key))
}

func candidateURL(u *url.URL, lan bool) bool {
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		return lan && (ip.IsLoopback() || ip.IsPrivate())
	}
	if u.Scheme != "https" {
		return false
	}
	switch u.Host {
	case "api.openai.com", "api.deepseek.com", "generativelanguage.googleapis.com", "dashscope.aliyuncs.com", "openrouter.ai":
		return true
	}
	return false
}

func discoverAPI(ctx context.Context, cfg config.Config, sec config.Secrets, r DiscoveryRequest) []Model {
	saved, exists := cfg.Brain.API[strings.TrimPrefix(r.Connection, "api:")]
	if r.BaseURL == "" {
		r.BaseURL = saved.BaseURL
	}
	u, err := url.Parse(r.BaseURL)
	if err != nil || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Scheme != "https" && u.Scheme != "http") {
		return nil
	}
	same := exists && r.BaseURL == saved.BaseURL
	if !same && !candidateURL(u, r.AllowLAN) {
		return nil
	}
	if r.Dialect == "" {
		r.Dialect = saved.Dialect
	}
	switch r.Dialect {
	case "", "openai", "gemini-native", "gemini", "openrouter", "deepseek", "qwen", "custom":
	default:
		return nil
	}
	if same && r.Proxy == "" {
		r.Proxy = saved.Proxy
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	defer tr.CloseIdleConnections()
	switch r.Proxy {
	case "direct":
		tr.Proxy = nil
	case "", "inherit":
		tr.Proxy = http.ProxyFromEnvironment
	default:
		if !same || r.Proxy != saved.Proxy || config.ValidateProxyURL(r.Proxy) != nil {
			return nil
		}
		proxy, err := url.Parse(r.Proxy)
		if err != nil {
			return nil
		}
		tr.Proxy = http.ProxyURL(proxy)
	}
	client := http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(r.BaseURL, "/")+"/models", nil)
	if err != nil {
		return nil
	}
	// Compare the complete endpoint (including path) and transport before
	// resolving any saved credential. Drafts only receive their inline key.
	if same && r.Proxy == saved.Proxy && r.Dialect == saved.Dialect {
		if r.Key == "" {
			r.Key = sec.APIKey(saved.APIKeyEnv).Value()
		}
		for name, value := range saved.ExtraHeaders {
			switch http.CanonicalHeaderKey(name) {
			case "Http-Referer", "X-Title", "Openai-Organization", "Openai-Project":
				req.Header.Set(name, value)
			}
		}
	}
	if r.Key != "" {
		if r.Dialect == "gemini-native" {
			req.Header.Set("x-goog-api-key", r.Key)
		} else {
			req.Header.Set("Authorization", "Bearer "+r.Key)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, discoveryLimit+1))
	if err != nil || len(b) > discoveryLimit {
		return nil
	}
	var parsed struct {
		Data []struct{ ID string }
		Models []struct {
			Name string
			SupportedGenerationMethods []string
		}
	}
	if json.Unmarshal(b, &parsed) != nil {
		return nil
	}
	seen := map[string]bool{}
	var models []Model
	add := func(id string, generate bool) {
		if validID(id, r.Key) && !seen[id] {
			seen[id] = true
			models = append(models, Model{ID: id, GenerateContent: generate})
		}
	}
	if r.Dialect == "gemini-native" {
		for _, m := range parsed.Models {
			gen := false
			for _, method := range m.SupportedGenerationMethods {
				gen = gen || method == "generateContent" || method == "streamGenerateContent"
			}
			if gen || len(m.SupportedGenerationMethods) == 0 {
				add(strings.TrimPrefix(m.Name, "models/"), gen)
			}
		}
	} else {
		for _, m := range parsed.Data {
			add(m.ID, false)
		}
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models
}
