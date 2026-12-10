package webui

import (
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/ops"
)

func (s *Server) isRestartNeeded() bool {
	sockFi, err := os.Stat(s.sockPath())
	if err != nil {
		return false
	}
	sockTime := sockFi.ModTime()
	for _, p := range []string{s.configPath(), s.envPath()} {
		if fi, err := os.Stat(p); err == nil {
			if fi.ModTime().After(sockTime.Add(time.Second)) {
				return true
			}
		}
	}
	return false
}

func (s *Server) sockMtimeRFC3339() string {
	if fi, err := os.Stat(s.sockPath()); err == nil {
		return fi.ModTime().Format(time.RFC3339Nano)
	}
	return ""
}

func (s *Server) configuredProviders() []string {
	providers := []string{"claude", "antigravity"}
	if cfg, err := config.Load(s.configPath()); err == nil {
		for _, name := range cfg.APINames() {
			providers = append(providers, "api:"+name)
		}
	}
	return providers
}

func (s *Server) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	detail := r.URL.Query().Get("detail") == "1"

	var (
		bridgeOnline bool
		bridgeErr    string
		st           ops.Status
		hasStatus    bool
		brainText    string
		chatsText    string
		alertsText   string
	)

	resp, err := ops.CallCtl(s.sockPath(), []string{"__status"}, 3*time.Second)
	if err == nil && resp.Status != nil {
		bridgeOnline = true
		st = *resp.Status
		hasStatus = true
		if detail {
			if b, berr := ops.CallCtl(s.sockPath(), []string{"brain", "status"}, 5*time.Second); berr == nil {
				brainText = b.Text
			}
			if c, cerr := ops.CallCtl(s.sockPath(), []string{"chats"}, 5*time.Second); cerr == nil {
				chatsText = c.Text
			}
			if a, aerr := ops.CallCtl(s.sockPath(), []string{"alerts"}, 5*time.Second); aerr == nil {
				alertsText = a.Text
			}
		}
	} else {
		if err != nil {
			bridgeErr = err.Error()
		} else {
			bridgeErr = "控制接口未返回状态"
		}
		if fileSt, ferr := ops.ReadStatusFile(s.statusPath()); ferr == nil {
			st = fileSt
			hasStatus = true
		}
	}

	configValid := true
	configErr := ""
	if _, err := config.Load(s.configPath()); err != nil {
		configValid = false
		configErr = err.Error()
	}

	out := map[string]any{
		"ok":             true,
		"bridge_online":  bridgeOnline,
		"bridge_error":   bridgeErr,
		"has_status":     hasStatus,
		"sock_mtime":     s.sockMtimeRFC3339(),
		"restart_needed": s.isRestartNeeded(),
		"config_valid":   configValid,
		"config_error":   configErr,
		"providers":      s.configuredProviders(),
	}
	if hasStatus {
		out["status"] = st
	}
	if detail {
		out["brain_text"] = brainText
		out["chats_text"] = chatsText
		out["alerts_text"] = alertsText
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCtl(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Args    []string `json:"args"`
		Command string   `json:"command"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	args := req.Args
	if len(args) == 0 && strings.TrimSpace(req.Command) != "" {
		args = strings.Fields(strings.TrimSpace(req.Command))
	}
	if len(args) == 0 {
		writeError(w, http.StatusBadRequest, "缺少命令参数")
		return
	}
	args[0] = strings.TrimPrefix(args[0], "/")
	if args[0] == "" {
		writeError(w, http.StatusBadRequest, "命令名不能为空")
		return
	}

	resp, err := ops.CallCtl(s.sockPath(), args, 2*time.Minute)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "无法连接运行中的 bridge："+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"text": resp.Text,
	})
}

func (s *Server) handleRestartBridge(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Force bool `json:"force"`
	}
	// 允许空 body
	if r.Body != nil && r.ContentLength > 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	if !req.Force {
		if _, err := config.Load(s.configPath()); err != nil {
			writeError(w, http.StatusBadRequest, "config.toml 校验未通过，已中止重启："+err.Error())
			return
		}
		sec, err := config.LoadEnv(s.envPath())
		if err != nil {
			writeError(w, http.StatusBadRequest, ".env 校验未通过，已中止重启："+err.Error())
			return
		}
		if !sec.OneBotToken.Present() {
			writeError(w, http.StatusBadRequest, ".env 中缺少 ONEBOT_TOKEN，已中止重启")
			return
		}
	}

	prevMtime := s.sockMtimeRFC3339()
	resp, err := ops.CallCtl(s.sockPath(), []string{"restart"}, 5*time.Second)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "发送重启指令失败（bridge 可能未运行）："+err.Error())
		return
	}
	s.log.Info("已触发 bridge 优雅重启")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"text":                resp.Text,
		"previous_sock_mtime": prevMtime,
	})
}
