package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/gateway"
)

// TestLive 访问真的 open-webSearch（05 §7.5：升级镜像前先跑）。只在设置了 WEBSEARCH_URL 时运行，例如在 compose 网络中：
//
//	go test -c -o ws.test ./internal/tools/web
//	docker run --rm --network claude-bridge_default -v $PWD/ws.test:/ws.test -e WEBSEARCH_URL=http://websearch:3210 \
//	  --entrypoint /ws.test <WEBSEARCH_IMAGE> -test.run TestLive -test.v
func TestLive(t *testing.T) {
	u := os.Getenv("WEBSEARCH_URL")
	if u == "" {
		t.Skip("没有设置 WEBSEARCH_URL")
	}
	be := OpenWebSearch{URL: u, Client: &http.Client{Transport: &http.Transport{Proxy: nil}}}
	for _, e := range DefaultConfig().Engines {
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), DefaultConfig().EngineTimeout)
		hits, err := be.Search(ctx, e, "golang release notes", 10)
		cancel()
		n := len(clean(hits))
		t.Logf("%-10s %5dms 结果 %d 条（整理后 %d），错误 %v", e, time.Since(start).Milliseconds(), len(hits), n, err)
	}
	p := Provider{S: NewSearcher(Config{}, Deps{Backend: be}), Kinds: []string{"x"}}
	res, err := p.run(context.Background(), gateway.Call{Args: json.RawMessage(`{"query":"golang release notes"}`)})
	if err != nil || res.Reason != "" || len(res.Items) < 3 {
		t.Fatalf("%+v %v", res, err)
	}
	var sb strings.Builder
	for _, it := range res.Items {
		if it.Control != "" {
			sb.WriteString(gateway.Text(it.Control))
		} else {
			sb.WriteString(it.Text)
		}
		sb.WriteString("\n")
	}
	if tokens(sb.String()) > maxResultTokens {
		t.Fatalf("太长：%d", tokens(sb.String()))
	}
	t.Logf("meta %v，约 %d token\n%s", res.Meta, tokens(sb.String()), sb.String())
}
