"""把 run_claude.py 的输出整理成时间线和用量表。

用法：python3 -I summarize.py out/a1 [--server out/server.jsonl]
"""

import argparse
import json


def main():
    p = argparse.ArgumentParser()
    p.add_argument("base")
    p.add_argument("--server")
    a = p.parse_args()
    meta = json.load(open(a.base + ".meta.json", encoding="utf-8"))
    t0 = meta["t0"]
    rows = []
    for raw in open(a.base + ".stream.jsonl", encoding="utf-8"):
        r = json.loads(raw)
        ev = r["line"]
        kind = ev.get("type")
        sub = ev.get("subtype")
        info = ""
        if kind == "system" and sub == "init":
            info = json.dumps({"tools": ev.get("tools"), "mcp_servers": ev.get("mcp_servers"),
                               "mcp_server_errors": ev.get("mcp_server_errors"),
                               "model": ev.get("model"), "apiKeySource": ev.get("apiKeySource"),
                               "permissionMode": ev.get("permissionMode")}, ensure_ascii=False)
        elif kind == "assistant":
            msg = ev.get("message", {})
            parts = []
            for c in msg.get("content", []):
                if c.get("type") == "text":
                    parts.append("text:" + c["text"][:60].replace("\n", " "))
                elif c.get("type") == "tool_use":
                    parts.append(f"tool_use:{c.get('name')}")
            info = " | ".join(parts) + "  usage=" + json.dumps(msg.get("usage", {}))
        elif kind == "user":
            parts = []
            for c in ev.get("message", {}).get("content", []):
                if isinstance(c, dict) and c.get("type") == "tool_result":
                    parts.append("tool_result")
            info = " | ".join(parts)
        elif kind == "result":
            info = json.dumps({k: ev.get(k) for k in (
                "subtype", "is_error", "num_turns", "duration_ms", "duration_api_ms",
                "total_cost_usd", "usage", "modelUsage", "permission_denials", "result")},
                ensure_ascii=False)[:1500]
        else:
            info = json.dumps(ev, ensure_ascii=False)[:300]
        rows.append((r["t"] - t0, f"claude:{kind}/{sub or ''}", info))
    if a.server:
        for raw in open(a.server, encoding="utf-8"):
            e = json.loads(raw)
            if e["t"] < t0 - 1 or e["t"] > meta["t1"] + 1:
                continue
            rows.append((e["t"] - t0, f"server:{e['event']}",
                         f"{e.get('method') or ''} {json.dumps(e.get('params') or {}, ensure_ascii=False)}"))
    rows.sort()
    print(f"# {a.base}  rc={meta['rc']} wall={meta['wall']:.2f}s session={meta['session_id']}")
    for t, k, info in rows:
        print(f"{t:8.2f}  {k:32} {info}")


if __name__ == "__main__":
    main()
