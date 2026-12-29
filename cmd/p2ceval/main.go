// Command p2ceval 默认离线审计。仅 llm 模式读取 API 配置和凭证。
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/brain/driver/openai"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/p2ceval"
)

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	path := flag.String("suite", "", "实验 JSON，默认内置脱敏场景")
	mode := flag.String("mode", "audit", "audit 或 llm")
	cfg := flag.String("config", "config.toml", "模型配置")
	env := flag.String("env", ".env", "API 凭证")
	provider := flag.String("provider", "", "api:<端点名>")
	model := flag.String("model", "", "默认使用端点的 model_chat")
	out := flag.String("out", "", "Markdown 路径，默认标准输出")
	result := flag.String("json", "", "JSON 路径")
	cachePath := flag.String("cache", "", "LLM 回复断点缓存 JSON 路径")
	flag.Parse()
	suite, err := p2ceval.LoadSuite(*path)
	if err != nil {
		return err
	}
	var report p2ceval.Report
	switch *mode {
	case "audit":
		report, err = p2ceval.RunAudit(ctx, suite)
	case "llm":
		report, err = replay(ctx, suite, *cfg, *env, *provider, *model, *cachePath)
	default:
		return errors.New("mode 必须为 audit 或 llm")
	}
	if err != nil {
		return err
	}
	if *result != "" {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(*result, append(data, '\n'), 0o644); err != nil {
			return err
		}
	}
	md := p2ceval.RenderMarkdown(report)
	if *out == "" {
		_, err = fmt.Print(md)
	} else {
		err = os.WriteFile(*out, []byte(md), 0o644)
	}
	if err != nil {
		return err
	}
	if report.Failed() {
		return errors.New("实验存在违规或未通过的断言")
	}
	return nil
}

func replay(ctx context.Context, suite p2ceval.Suite, path, env, provider, model, cachePath string) (p2ceval.Report, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return p2ceval.Report{}, err
	}
	sec, err := config.LoadEnv(env)
	if err != nil {
		return p2ceval.Report{}, err
	}
	name := strings.TrimPrefix(provider, "api:")
	ac, ok := cfg.Brain.API[name]
	if !ok {
		return p2ceval.Report{}, errors.New("请用 -provider 指定已配置的 API 端点")
	}
	if model == "" {
		model = ac.ModelChat
	}
	if model == "" {
		return p2ceval.Report{}, errors.New("缺少 -model")
	}
	driver := openai.New(openai.Config{
		Name: "api:" + name, Dialect: ac.Dialect, BaseURL: ac.BaseURL, ProbeURL: ac.ProbeURL,
		APIKey: sec.APIKey(ac.APIKeyEnv).Value(), Proxy: ac.Proxy, ExtraHeaders: ac.ExtraHeaders,
		EnvHTTPSProxy: os.Getenv("HTTPS_PROXY"), EnvNoProxy: os.Getenv("NO_PROXY"),
		MaxOutputTokens: ac.MaxOutputTokens, Gemini: ac.Gemini,
		Compat: openai.CompatOverrides{
			MaxTokensField: ac.Compat.MaxTokensField, SystemRole: ac.Compat.SystemRole,
			StreamIncludeUsage: ac.Compat.StreamIncludeUsage, ReasoningEffort: ac.Compat.ReasoningEffort,
			StripReasoningContent: ac.Compat.StripReasoningContent, ExtraBody: ac.Compat.ExtraBody,
		},
	})
	defer driver.Close()
	if err := driver.ReadyCheck(); err != nil {
		return p2ceval.Report{}, err
	}
	cache := map[string]string{}
	if cachePath != "" {
		if raw, err := os.ReadFile(cachePath); err == nil {
			_ = json.Unmarshal(raw, &cache)
		}
	}
	saveCache := func() {
		if cachePath == "" {
			return
		}
		if raw, err := json.MarshalIndent(cache, "", "  "); err == nil {
			_ = os.WriteFile(cachePath, append(raw, '\n'), 0o644)
		}
	}
	step := 0
	return p2ceval.RunLLM(ctx, suite, func(ctx context.Context, system, prompt []byte) (string, error) {
		step++
		h := sha256.New()
		h.Write([]byte(provider + "\x00" + model + "\x00"))
		h.Write(system)
		h.Write([]byte{0})
		h.Write(prompt)
		key := hex.EncodeToString(h.Sum(nil))
		if cached, ok := cache[key]; ok {
			fmt.Fprintf(os.Stderr, "[p2ceval] #%d cached\n", step)
			return cached, nil
		}
		var lastErr error
		for attempt := 1; attempt <= 4; attempt++ {
			start := time.Now()
			dir, err := os.MkdirTemp("", "p2ceval-api-")
			if err != nil {
				return "", err
			}
			deadline := time.Now().Add(2 * time.Minute)
			callCtx, cancel := context.WithDeadline(ctx, deadline)
			res := driver.Invoke(callCtx, brain.InvokeRequest{AttemptDir: dir, RunNo: attempt, Kind: "main", Model: model,
				SystemPrompt: system, Prompt: prompt, Deadline: deadline, MaxTurns: 1, NoPersist: true}, nil)
			cancel()
			_ = os.RemoveAll(dir)
			if res.ErrorClass == brain.ErrNone && res.HasResult {
				fmt.Fprintf(os.Stderr, "[p2ceval] #%d ok (attempt=%d, %.1fs)\n", step, attempt, time.Since(start).Seconds())
				cache[key] = res.Text
				saveCache()
				return res.Text, nil
			}
			lastErr = fmt.Errorf("模型未成功返回 (%s: %s)", res.ErrorClass, strings.TrimSpace(res.Exit))
			fmt.Fprintf(os.Stderr, "[p2ceval] #%d retry %d/4: %v\n", step, attempt, lastErr)
			if attempt < 4 {
				wait := time.Duration(attempt*3) * time.Second
				if res.ErrorClass == brain.ErrRateLimited {
					wait = time.Duration(attempt*15) * time.Second
					if !res.RetryAt.IsZero() {
						if d := time.Until(res.RetryAt); d > wait && d < 90*time.Second {
							wait = d
						}
					}
				}
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-time.After(wait):
				}
			}
		}
		return "", lastErr
	})
}
