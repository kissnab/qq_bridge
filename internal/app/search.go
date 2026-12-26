package app

import (
	"context"
	"net/http"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/tools/web"
)

// searcher 按配置创建网页搜索（05 §7.5）。没有配置后台地址时返回 nil，不提供 web_search。
func searcher(cfg config.Config, db *store.DB, alerts web.Alerts) *web.Searcher {
	if cfg.Search.URL == "" {
		return nil
	}
	wc := web.DefaultConfig()
	wc.Engines, wc.DailyLimit = cfg.Search.Engines, cfg.Search.DailyLimit
	if loc, err := time.LoadLocation(cfg.Identity.Timezone); err == nil {
		wc.Loc = loc
	}
	return web.NewSearcher(wc, web.Deps{
		// 后台在 compose 的内部网络中：不走代理
		Backend: web.OpenWebSearch{URL: cfg.Search.URL, Client: &http.Client{Transport: &http.Transport{Proxy: nil}}},
		KnownQQ: knownQQ(cfg, db),
		DailyUsed: func(ctx context.Context, since time.Time) (int, error) {
			c, err := store.Count[store.ToolCall](ctx, db, "tool = ? AND started_at >= ? AND result_meta_json LIKE ?", "web_search", store.Ms(since), `%"backend":true%`)
			return int(c), err
		},
		Alerts: alerts,
	})
}

func knownQQ(cfg config.Config, db *store.DB) func(context.Context, []int64) (bool, error) {
	self, maint := cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ
	return func(ctx context.Context, nums []int64) (bool, error) {
		keys := make([]string, 0, len(nums))
		for _, n := range nums {
			if n == self || n == maint {
				return true, nil
			}
			keys = append(keys, string(core.QQPerson(n)))
		}
		c, err := store.Count[store.Person](ctx, db, "person IN ?", keys)
		return c > 0, err
	}
}

func fetcher(cfg config.Config, db *store.DB, httpsProxy, noProxy string) *web.Fetcher {
	if !cfg.Search.FetchEnabled {
		return nil
	}
	fc := web.DefaultFetchConfig()
	fc.DailyLimit, fc.Timeout = cfg.Search.FetchDailyLimit, cfg.Search.FetchTimeout.Duration
	fc.Proxy, fc.EnvHTTPSProxy, fc.EnvNoProxy = cfg.Search.FetchProxy, httpsProxy, noProxy
	if loc, err := time.LoadLocation(cfg.Identity.Timezone); err == nil {
		fc.Loc = loc
	}
	return web.NewFetcher(fc, web.FetchDeps{
		KnownQQ: knownQQ(cfg, db),
		DailyUsed: func(ctx context.Context, since time.Time) (int, error) {
			n, err := store.Count[store.ToolCall](ctx, db, "tool = ? AND started_at >= ? AND result_meta_json LIKE ?", "web_fetch", store.Ms(since), `%"network":true%`)
			return int(n), err
		},
	})
}
