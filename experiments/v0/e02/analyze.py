"""E02 结果汇总。用法：python3 -I analyze.py"""

import glob
import json
import os
import re

OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "out")


def load(base):
    ev = [json.loads(l)["line"] for l in open(base + ".stream.jsonl", encoding="utf-8")]
    meta = json.load(open(base + ".meta.json", encoding="utf-8"))
    res = [x for x in ev if x.get("type") == "result"]
    return ev, meta, (res[-1] if res else None)


def parse_text(s):
    s = (s or "").strip()
    lines = [l.strip() for l in s.splitlines() if l.strip()]
    if lines == ["[沉默]"]:
        return {"messages": [], "ok": True}
    msgs, att, ok = [], None, True
    for l in lines:
        m = re.match(r"^\[注意力 分钟=(\d+)(?: 备注=(.*))?\]$", l)
        if m:
            att = {"next_look_minutes": int(m.group(1)), "note": m.group(2)}
            continue
        if l == "[沉默]":
            ok = False
            continue
        q = re.match(r"^\[引用 (m\d+)\]\s*(.*)$", l)
        if q:
            msgs.append({"text": q.group(2), "reply_to": q.group(1)})
        else:
            msgs.append({"text": l})
    return {"messages": msgs, "attention": att, "ok": ok}


def main():
    rows = {}
    for f in sorted(glob.glob(os.path.join(OUT, "[ABC]_s*.meta.json"))):
        base = f[: -len(".meta.json")]
        v, name = os.path.basename(base).split("_", 1)
        ev, meta, res = load(base)
        u = res["usage"] if res else {}
        mu = list(res["modelUsage"].values())[0] if res else {}
        inside = u.get("input_tokens", 0) + u.get("cache_creation_input_tokens", 0) + u.get("cache_read_input_tokens", 0)
        thinking = sum(1 for x in ev if x.get("type") == "assistant"
                       for c in x["message"].get("content", []) if c.get("type") == "thinking")
        tools = [c.get("name") for x in ev if x.get("type") == "assistant"
                 for c in x["message"].get("content", []) if c.get("type") == "tool_use"]
        if v in "AC":
            so = res.get("structured_output") if res else None
            parsed = {"messages": so.get("messages", []), "attention": so.get("attention"), "ok": True} if so else {"ok": False}
        else:
            parsed = parse_text(res.get("result") if res else "")
        rows.setdefault(name, {})[v] = {
            "wall": round(meta["wall"], 2), "turns": res.get("num_turns") if res else None,
            "in_side": inside, "out": u.get("output_tokens"), "hidden_in": mu.get("inputTokens", 0) - u.get("input_tokens", 0),
            "thinking_blocks": thinking, "tools": tools, "ok": parsed.get("ok"),
            "msgs": [(m.get("reply_to") or "") + ("→" if m.get("reply_to") else "") + m["text"] for m in parsed.get("messages", [])],
            "attention": parsed.get("attention"), "raw": (res.get("result") or "")[:200] if res else None,
            "error": res.get("is_error") if res else True,
        }
    tot = {v: {"wall": 0, "in_side": 0, "out": 0, "turns": 0, "fail": 0, "n": 0} for v in "ABC"}
    for name, vs in rows.items():
        print(f"\n## {name}")
        for v in "ABC":
            r = vs.get(v)
            if not r:
                continue
            t = tot[v]; t["n"] += 1; t["wall"] += r["wall"]; t["in_side"] += r["in_side"]; t["out"] += r["out"] or 0
            t["turns"] += r["turns"] or 0; t["fail"] += 0 if r["ok"] and not r["error"] else 1
            print(f"  {v} wall={r['wall']} turns={r['turns']} in_side={r['in_side']} out={r['out']} think={r['thinking_blocks']} tools={r['tools']} ok={r['ok']} att={r['attention']}")
            print(f"     msgs={r['msgs']}")
            if v == "B":
                print(f"     raw={r['raw']!r}")
    print("\n## 合计")
    for v, t in tot.items():
        if t["n"]:
            print(f"  {v}: n={t['n']} 平均墙钟={t['wall']/t['n']:.2f}s 平均输入侧={t['in_side']/t['n']:.0f} 平均输出={t['out']/t['n']:.0f} 平均轮数={t['turns']/t['n']:.1f} 失败={t['fail']}")


if __name__ == "__main__":
    main()
