"""E09 第二步：在回放空间中让各模型回答每个判断点。不是正式代码。

每个模型一个回放空间（独立的 Claude 配置目录和工作目录），按正式配置运行：
不开放任何工具，关闭自动记忆和统计上报。
用法：python3 -I run.py --models sonnet,haiku,opus [--only S1-77] [--stop-at 0.6]
"""

import argparse
import html
import json
import os
import re
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "out")
LIB = os.path.join(HERE, "..", "lib")
REPO = os.path.abspath(os.path.join(HERE, "..", "..", ".."))

FORMAT_V1 = """输出格式：
- 每条要发的消息单独一行。
- 想引用某条消息时，在那一行开头写 [引用 m3]。
- 不想说话时，只输出一行：[沉默]
- 群聊中想调整下次来看这个群的时间时，最后一行写：[注意力 分钟=20 备注=原因]
- 不要输出其他内容。"""

# v2：E09 中 Opus 有 3 次把英文的内部分析写进了回复，加一句明确的要求
FORMAT_V2 = FORMAT_V1.replace("- 不要输出其他内容。", "- 不要写出你的分析、判断或思考过程，只写要发的消息。\n- 不要输出其他内容。")
FORMATS = {"v1": FORMAT_V1, "v2": FORMAT_V2}

EXTRA = []
LEAK = re.compile(r"<invoke|</invoke>|<function_calls>|<parameter|<tool_use|I shouldn't output|Let me respond properly")


def english_leak(text):
    """中文对话中，一条消息有 4 个以上英文单词并且英文字母多于汉字，按泄漏处理。"""
    return len(re.findall(r"[A-Za-z]{2,}", text)) >= 4 and len(re.findall(r"[A-Za-z]", text)) > len(re.findall(r"[\u4e00-\u9fff]", text))


def identity_text():
    """取基础身份文件中两条分隔线之间的正文。"""
    lines = open(os.path.join(REPO, "docs", "详细设计", "基础身份.md"), encoding="utf-8").read().split("\n")
    marks = [i for i, l in enumerate(lines) if l.strip() == "---"]
    return "\n".join(lines[marks[0] + 1:marks[1]]).strip()


def system_prompt(fmt="v1"):
    return identity_text() + "\n\n" + FORMATS[fmt]


def render(point, msgs):
    by_seq = {m["seq"]: m for m in msgs}
    cut = by_seq[point["cutoff_seq"]]
    now = time.strftime("%m月%d日 %H:%M", time.localtime(cut["time"]))
    rows = []
    for seq in point["window"]:
        m = by_seq[seq]
        rows.append(f'<msg ref="m{seq}" from="{html.escape(m["nick"], quote=True)}" '
                    f'time="{time.strftime("%H:%M", time.localtime(m["time"]))}">{html.escape(m["text"], quote=False)}</msg>')
    return (f"<context>这是一个 QQ 群。你加入不久，群里的人你都还不太熟。下面是群里最近的消息，你还没看过。"
            f"现在是 {now}。</context>\n<new_messages>\n" + "\n".join(rows) + "\n</new_messages>")


def parse(text, refs):
    """按 05 §5.2–§5.3 的规则解析，V0 只做最小版本。"""
    if not text:
        return {"valid": False, "why": "empty"}
    if LEAK.search(text):
        return {"valid": False, "why": "leak"}
    lines = [l.strip() for l in text.strip().split("\n") if l.strip()]
    silent = any(l == "[沉默]" for l in lines)
    msgs, attention = [], None
    for l in lines:
        if l == "[沉默]":
            continue
        m = re.match(r"^\[注意力 (.*)\]$", l)
        if m:
            attention = m.group(1)
            continue
        q = re.match(r"^\[引用 (m\d+)\]\s*(.*)$", l)
        if q:
            msgs.append({"quote": q.group(1) if q.group(1) in refs else None, "text": q.group(2)})
        else:
            msgs.append({"quote": None, "text": l})
    if silent and msgs:
        return {"valid": False, "why": "silent_and_messages"}
    if any(not m["text"].strip() for m in msgs):
        return {"valid": False, "why": "empty_message"}
    if any(english_leak(m["text"]) for m in msgs):
        return {"valid": False, "why": "english_leak"}
    if not silent and not msgs:
        return {"valid": False, "why": "no_content"}
    return {"valid": True, "silent": silent, "messages": msgs, "attention": attention}


def token_env():
    env = {}
    for line in open(os.path.join(REPO, ".env"), encoding="utf-8"):
        if line.startswith("CLAUDE_CODE_OAUTH_TOKEN="):
            env["CLAUDE_CODE_OAUTH_TOKEN"] = line.split("=", 1)[1].strip()
    if not env:
        sys.exit(".env 中没有 CLAUDE_CODE_OAUTH_TOKEN")
    return env


def run_one(point, model, msgs, env_base, done_keys, tag=""):
    key = f"{point['point']}|{model}"
    if key in done_keys:
        return None
    space = os.path.join(OUT, "spaces", model)
    ws, cfg = os.path.join(space, "ws"), os.path.join(space, "claude")
    os.makedirs(ws, exist_ok=True)
    os.makedirs(cfg, exist_ok=True)
    base = os.path.join(OUT, "runs" + tag, point["point"].replace("/", "_") + "_" + model)
    os.makedirs(os.path.dirname(base), exist_ok=True)
    sysf = os.path.join(OUT, f"system{tag}.md")
    pf = base + ".prompt.txt"
    open(pf, "w", encoding="utf-8").write(render(point, msgs))
    env = dict(env_base, CLAUDE_CONFIG_DIR=cfg, CLAUDE_CODE_DISABLE_AUTO_MEMORY="1",
               CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1", CLAUDE_CODE_MAX_OUTPUT_TOKENS="4000")
    subprocess.run([sys.executable, "-I", os.path.join(LIB, "run_claude.py"), "--cwd", ws, "--out", base,
                    "--prompt-file", pf, "--", "--model", model, "--system-prompt-file", sysf, "--tools", "",
                    "--strict-mcp-config", "--setting-sources", "project", "--max-turns", "1",
                    "--no-session-persistence"] + EXTRA, env=env, check=False, stdout=subprocess.DEVNULL)
    ev = [json.loads(l)["line"] for l in open(base + ".stream.jsonl", encoding="utf-8")]
    init = next((x for x in ev if x.get("type") == "system" and x.get("subtype") == "init"), {})
    res = next((x for x in reversed(ev) if x.get("type") == "result"), {})
    rl = [x["rate_limit_info"]["unifiedWindows"] for x in ev if x.get("type") == "rate_limit_event"]
    ok = (res.get("is_error") is False and res.get("terminal_reason") == "completed"
          and not any(x.get("type") == "assistant" and (x.get("message") or {}).get("model") == "<synthetic>" for x in ev))
    rec = {"point": point["point"], "model": model, "model_id": init.get("model"),
           "init_ok": init.get("apiKeySource") == "none" and not init.get("memory_paths") and init.get("analytics_disabled") is True,
           "ok": ok, "raw": res.get("result") if ok else None, "error": None if ok else (res.get("result") or "")[:200],
           "parsed": parse(res.get("result"), {f"m{s}" for s in point["window"]}) if ok else None,
           "usage": res.get("usage"), "modelUsage": res.get("modelUsage"),
           "five_hour": rl[-1]["five_hour"]["utilization"] if rl else None,
           "seven_day": rl[-1]["seven_day"]["utilization"] if rl else None,
           "wall": json.load(open(base + ".meta.json"))["wall"]}
    with open(os.path.join(OUT, f"answers{tag}.jsonl"), "a", encoding="utf-8") as f:
        f.write(json.dumps(rec, ensure_ascii=False) + "\n")
    return rec


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--models", default="sonnet,haiku,opus")
    ap.add_argument("--only", default="")
    ap.add_argument("--stop-at", type=float, default=0.6)
    ap.add_argument("--format", default="v1", choices=["v1", "v2"])
    ap.add_argument("--effort", default="")
    ap.add_argument("--tag", default="")
    a = ap.parse_args()
    tag = ("" if a.format == "v1" else "_" + a.format) + (f"_{a.tag}" if a.tag else "")
    global EXTRA
    EXTRA = ["--effort", a.effort] if a.effort else []
    open(os.path.join(OUT, f"system{tag}.md"), "w", encoding="utf-8").write(system_prompt(a.format))
    points = json.load(open(os.path.join(OUT, "points.json"), encoding="utf-8"))
    if a.only:
        points = [p for p in points if p["point"] in a.only.split(",")]
    ans = os.path.join(OUT, f"answers{tag}.jsonl")
    done = {f"{r['point']}|{r['model']}" for r in map(json.loads, open(ans, encoding="utf-8"))} if os.path.exists(ans) else set()
    env = dict(os.environ, **token_env())
    env.pop("ANTHROPIC_API_KEY", None)
    samples = {}
    for p in points:
        msgs = samples.setdefault(p["sample"], json.load(open(os.path.join(OUT, "samples", f"{p['sample']}.json"), encoding="utf-8")))
        for model in a.models.split(","):
            rec = run_one(p, model, msgs, env, done, tag)
            if rec is None:
                continue
            print(json.dumps({k: rec[k] for k in ("point", "model", "ok", "init_ok", "five_hour", "wall")}, ensure_ascii=False),
                  (rec["parsed"] or {}).get("silent"), flush=True)
            if max(rec["five_hour"] or 0, rec["seven_day"] or 0) >= a.stop_at:
                sys.exit(f"Pro 使用率已达 {max(rec['five_hour'] or 0, rec['seven_day'] or 0)}，停止")


if __name__ == "__main__":
    main()
