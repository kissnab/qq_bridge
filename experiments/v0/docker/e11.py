"""E11 容器内的订阅令牌。在 bridge 容器内运行。不是正式代码。

变体：
  base    干净的配置目录，只设 CLAUDE_CODE_OAUTH_TOKEN
  quiet   另加 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 和 CLAUDE_CODE_DISABLE_AUTO_MEMORY=1
用法：python3 -I /exp/docker/e11.py
"""

import json
import os
import secrets
import subprocess
import sys
import time

OUT = "/data/out/e11"
WS = "/data/ws"
LIB = "/exp/lib"


def init_and_result(base):
    ev = [json.loads(l)["line"] for l in open(base + ".stream.jsonl", encoding="utf-8")]
    init = next((x for x in ev if x.get("type") == "system" and x.get("subtype") == "init"), {})
    res = next((x for x in reversed(ev) if x.get("type") == "result"), {})
    rl = [x["rate_limit_info"]["unifiedWindows"] for x in ev if x.get("type") == "rate_limit_event"]
    return {
        "apiKeySource": init.get("apiKeySource"), "tools": init.get("tools"),
        "mcp": init.get("mcp_servers"), "skills": len(init.get("skills") or []),
        "slash_commands": len(init.get("slash_commands") or []),
        "plugins": [p.get("name") for p in init.get("plugins") or []],
        "agents": init.get("agents"), "memory_paths": init.get("memory_paths"),
        "analytics_disabled": init.get("analytics_disabled"),
        "reply": res.get("result"), "is_error": res.get("is_error"),
        "modelUsage": {k: [v.get(f) for f in ("inputTokens", "outputTokens", "cacheReadInputTokens",
                                               "cacheCreationInputTokens")]
                       for k, v in (res.get("modelUsage") or {}).items()},
        "rate_limit": rl[-1] if rl else None,
    }


def main():
    os.makedirs(OUT, exist_ok=True)
    os.makedirs(WS, exist_ok=True)
    print("ANTHROPIC_API_KEY set:", "ANTHROPIC_API_KEY" in os.environ)
    print("OAUTH token set:", bool(os.environ.get("CLAUDE_CODE_OAUTH_TOKEN")))
    token = secrets.token_hex(16)
    mcp = {"mcpServers": {"bridge": {"type": "http", "url": "http://127.0.0.1:18765/mcp",
                                     "headers": {"Authorization": f"Bearer {token}"}, "timeout": 120000}}}
    json.dump(mcp, open(f"{OUT}/mcp.json", "w"))
    open(f"{OUT}/identity.md", "w", encoding="utf-8").write("你是一个测试助手。按要求调用工具，回复尽量短。")
    srv = subprocess.Popen([sys.executable, "-I", f"{LIB}/mcp_server.py", "--port", "18765", "--token", token,
                            "--log", f"{OUT}/server.jsonl"], stderr=open(f"{OUT}/server.err", "w"))
    time.sleep(1)
    common = ["--model", "haiku", "--system-prompt-file", f"{OUT}/identity.md", "--tools", "",
              "--strict-mcp-config", "--mcp-config", f"{OUT}/mcp.json", "--setting-sources", "project",
              "--permission-mode", "dontAsk", "--allowedTools", "mcp__bridge__*", "--max-turns", "4"]
    variants = {"base": {}, "quiet": {"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
                                      "CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1"}}
    try:
        for name, extra in variants.items():
            pf = f"{OUT}/{name}.prompt.txt"
            open(pf, "w", encoding="utf-8").write("请调用 note 工具记下“容器测试”。完成后只回复一个字：好")
            env = dict(os.environ, **extra)
            subprocess.run([sys.executable, "-I", f"{LIB}/run_claude.py", "--cwd", WS, "--out", f"{OUT}/{name}",
                            "--prompt-file", pf, "--"] + common, env=env, check=False)
            print(name, json.dumps(init_and_result(f"{OUT}/{name}"), ensure_ascii=False))
    finally:
        srv.terminate()
    # 配置目录里留下了什么（只列文件名）
    for root, dirs, files in os.walk("/data/claude"):
        for f in files:
            print("config:", os.path.relpath(os.path.join(root, f), "/data/claude"))


if __name__ == "__main__":
    main()
