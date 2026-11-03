"""运行一次 claude -p，并给 stream-json 输出的每一行加上接收时间。

不是正式代码。提示词从 --prompt-file 读取，经 stdin 传入。
输出：<out>.stream.jsonl（每行 {"t": 接收时间, "line": 原始事件}）和 <out>.meta.json。

用法：python3 -I run_claude.py --out out/a1 --prompt-file p.txt -- <claude 参数...>
"""

import argparse
import json
import os
import subprocess
import sys
import time

CLAUDE = os.environ.get("CLAUDE_BIN") or os.path.expanduser("~/.local/bin/claude")


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--out", required=True)
    p.add_argument("--prompt-file", required=True)
    p.add_argument("--cwd", default=None)
    p.add_argument("--timeout", type=float, default=300)
    p.add_argument("rest", nargs=argparse.REMAINDER)
    a = p.parse_args()
    extra = a.rest[1:] if a.rest[:1] == ["--"] else a.rest
    cmd = [CLAUDE, "-p", "--output-format", "stream-json", "--verbose"] + extra
    os.makedirs(os.path.dirname(a.out) or ".", exist_ok=True)
    prompt = open(a.prompt_file, encoding="utf-8").read()

    env = dict(os.environ)
    env.pop("ANTHROPIC_API_KEY", None)
    env["DISABLE_AUTOUPDATER"] = "1"

    t0 = time.time()
    proc = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, cwd=a.cwd, env=env, text=True)
    proc.stdin.write(prompt)
    proc.stdin.close()
    result = None
    with open(a.out + ".stream.jsonl", "w", encoding="utf-8") as f:
        for line in proc.stdout:
            line = line.rstrip("\n")
            if not line:
                continue
            try:
                ev = json.loads(line)
            except json.JSONDecodeError:
                ev = {"_raw": line}
            f.write(json.dumps({"t": time.time(), "line": ev}, ensure_ascii=False) + "\n")
            if ev.get("type") == "result":
                result = ev
    try:
        rc = proc.wait(timeout=a.timeout)
    except subprocess.TimeoutExpired:
        proc.kill()
        rc = "killed"
    stderr = proc.stderr.read()
    meta = {"cmd": cmd, "cwd": a.cwd, "t0": t0, "t1": time.time(),
            "wall": time.time() - t0, "rc": rc, "stderr_tail": stderr[-2000:],
            "session_id": result.get("session_id") if result else None}
    with open(a.out + ".meta.json", "w", encoding="utf-8") as f:
        json.dump(meta, f, ensure_ascii=False, indent=1)
    print(json.dumps({"out": a.out, "rc": rc, "wall": round(meta["wall"], 2),
                      "session_id": meta["session_id"]}, ensure_ascii=False))


if __name__ == "__main__":
    sys.exit(main())
