"""E12 端到端等待：NapCat 收消息 → 唤醒判断 → 排队 → claude → 校验 → 分条发送，记录每一步的时间。

在 bridge 容器内运行。不是正式代码，只实现测量需要的最小链路。
保护：只在实验群中回复；每小时最多 MAX_WAKES_PER_HOUR 次唤醒；维护者在群里发“停止测试”即退出。
用法：python3 -I /tmp/e12.py
"""

import html
import json
import os
import queue
import re
import subprocess
import sys
import threading
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from onebot_ws import WS  # noqa: E402

GROUP = 274826423
MAINTAINER = 1760861481
OUT = "/data/out/e12"
TOKEN = open("/data/secrets/onebot_token").read().strip()
DEBOUNCE = 3.0             # 触发后等待合并的秒数 [初始值]
FOLLOW_UP = 180            # 她说话后多少秒内，有人接话算“接话跟进” [初始值]
WINDOW = 20                # 带入的最近消息条数
MAX_WAKES_PER_HOUR = 30
TYPING_PER_CHAR = 0.15     # 打字延迟：每字秒数，第一条扣除思考已用的时间 [初始值]
TYPING_CAP = 3.0
MODEL = os.environ.get("E12_MODEL", "opus")

FORMAT_V1 = """输出格式：
- 每条要发的消息单独一行。
- 想引用某条消息时，在那一行开头写 [引用 m3]。
- 不想说话时，只输出一行：[沉默]
- 不要输出其他内容。"""
LEAK = re.compile(r"<invoke|</invoke>|<function_calls>|<parameter|<tool_use|I shouldn't output|Let me respond properly")

log_lock = threading.Lock()


def log(kind, **kw):
    rec = {"t": time.time(), "kind": kind, **kw}
    with log_lock, open(os.path.join(OUT, "timeline.jsonl"), "a", encoding="utf-8") as f:
        f.write(json.dumps(rec, ensure_ascii=False) + "\n")
    print(kind, {k: v for k, v in kw.items() if k not in ("prompt", "raw")}, flush=True)


def seg_text(segs, self_id):
    out = []
    for s in segs or []:
        t, d = s.get("type"), s.get("data") or {}
        if t == "text":
            out.append(d.get("text", ""))
        elif t == "at":
            out.append("@你 " if str(d.get("qq")) == str(self_id) else f"@{d.get('qq')} ")
        elif t == "reply":
            out.append(f"[引用 {d.get('id')}] ")
        elif t == "image":
            summ = (d.get("summary") or "").strip("[]")
            out.append(f"[表情包：{summ}]" if summ else "[图片]")
        elif t == "face":
            out.append("[表情]")
        else:
            out.append({"record": "[语音]", "video": "[视频]", "forward": "[聊天记录]"}.get(t, f"[{t}]"))
    return "".join(out).strip()


def english_leak(text):
    return len(re.findall(r"[A-Za-z]{2,}", text)) >= 4 and len(re.findall(r"[A-Za-z]", text)) > len(re.findall(r"[一-鿿]", text))


def parse(text, refs):
    if not text or LEAK.search(text):
        return None
    lines = [l.strip() for l in text.strip().split("\n") if l.strip()]
    if lines == ["[沉默]"]:
        return []
    msgs = []
    for l in lines:
        if l == "[沉默]":
            return None
        q = re.match(r"^\[引用 (m\d+)\]\s*(.*)$", l)
        text_, ref = (q.group(2), refs.get(q.group(1))) if q else (l, None)
        if not text_.strip() or english_leak(text_):
            return None
        msgs.append((ref, text_))
    return msgs or None


class Bot:
    def __init__(self):
        self.ws = WS("napcat", 3001, TOKEN, timeout=None)
        self.lock = threading.Lock()          # 发送和动作调用共用一个连接
        self.echo = 0
        self.self_id = self.call("get_login_info")["data"]["user_id"]
        self.history = []                      # (ref, message_id, user_id, nick, text, time)
        self.last_spoke = 0
        self.session = None
        self.wakes = []
        self.q = queue.Queue()
        self.pending_echo = {}
        self.seq = 0

    def call(self, action, params=None):
        with self.lock:
            self.echo += 1
            self.ws.send({"action": action, "params": params or {}, "echo": f"a{self.echo}"})
            want = f"a{self.echo}"
        while True:  # 响应由读线程放入 responses
            r = self.responses.get(want) if hasattr(self, "responses") else None
            if r is not None:
                return self.responses.pop(want)
            if not hasattr(self, "responses"):
                msg = self.ws.recv()
                if msg.get("echo") == want:
                    return msg
                continue
            time.sleep(0.01)

    def reader(self):
        self.responses = {}
        while True:
            msg = self.ws.recv()
            if "echo" in msg and msg.get("echo"):
                self.responses[msg["echo"]] = msg
                continue
            self.on_event(msg)

    def on_event(self, ev):
        recv = time.time()
        if ev.get("group_id") != GROUP or ev.get("post_type") not in ("message", "message_sent"):
            return
        self.seq += 1
        ref = f"m{self.seq}"
        text = seg_text(ev.get("message"), self.self_id)
        nick = (ev.get("sender") or {}).get("card") or (ev.get("sender") or {}).get("nickname") or ""
        self.history.append((ref, ev.get("message_id"), ev.get("user_id"), nick, text, ev.get("time")))
        self.history = self.history[-50:]
        if ev["post_type"] == "message_sent" or ev.get("user_id") == self.self_id:
            log("echo", message_id=ev.get("message_id"), qq_time=ev.get("time"))
            return
        log("recv", ref=ref, message_id=ev.get("message_id"), qq_time=ev.get("time"), user=ev.get("user_id"))
        if ev.get("user_id") == MAINTAINER and text.strip() == "停止测试":
            log("stop")
            os._exit(0)
        mentioned = any(s.get("type") == "at" and str((s.get("data") or {}).get("qq")) == str(self.self_id)
                        for s in ev.get("message") or [])
        follow = recv - self.last_spoke < FOLLOW_UP
        if mentioned or follow:
            self.q.put({"trigger": "mention" if mentioned else "follow_up", "ref": ref, "t": recv})
            log("enqueue", ref=ref, trigger="mention" if mentioned else "follow_up", qsize=self.q.qsize())

    def worker(self):
        while True:
            job = self.q.get()
            time.sleep(max(0.0, job["t"] + DEBOUNCE - time.time()))
            merged = [job["ref"]]
            while not self.q.empty():  # 合并防抖期间到达的触发
                merged.append(self.q.get()["ref"])
            now = time.time()
            self.wakes = [w for w in self.wakes if now - w < 3600]
            if len(self.wakes) >= MAX_WAKES_PER_HOUR:
                log("skip_cap", refs=merged)
                continue
            self.wakes.append(now)
            self.wake(job, merged)

    def render(self):
        rows = []
        for ref, _, uid, nick, text, t in self.history[-WINDOW:]:
            role = ' role="maintainer"' if uid == MAINTAINER else (' role="self"' if uid == self.self_id else "")
            rows.append(f'<msg ref="{ref}" from="{html.escape(nick, quote=True)}"{role} '
                        f'time="{time.strftime("%H:%M", time.localtime(t))}">{html.escape(text, quote=False)}</msg>')
        return ("<context>这是维护者建的实验群。role=\"maintainer\" 是维护者，role=\"self\" 是你自己之前发的消息。"
                f"现在是 {time.strftime('%H:%M')}。</context>\n<new_messages>\n" + "\n".join(rows) + "\n</new_messages>")

    def wake(self, job, merged):
        wid = f"w{int(time.time() * 1000)}"
        prompt = self.render()
        refs = {ref: mid for ref, mid, *_ in self.history}
        pf = os.path.join(OUT, f"{wid}.prompt.txt")
        open(pf, "w", encoding="utf-8").write(prompt)
        cmd = ["claude", "-p", "--output-format", "stream-json", "--verbose", "--model", MODEL,
               "--system-prompt-file", os.path.join(OUT, "system.md"), "--tools", "", "--strict-mcp-config",
               "--setting-sources", "project", "--max-turns", "1"]
        if self.session:
            cmd += ["--resume", self.session]
        env = dict(os.environ, CLAUDE_CODE_DISABLE_AUTO_MEMORY="1", CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1",
                   CLAUDE_CODE_MAX_OUTPUT_TOKENS="4000")
        env.pop("ANTHROPIC_API_KEY", None)
        start = time.time()
        log("claude_start", wake=wid, trigger=job["trigger"], refs=merged, resume=bool(self.session),
            waited_queue=round(start - job["t"], 2))
        p = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                             text=True, cwd="/data/ws", env=env)
        p.stdin.write(open(pf, encoding="utf-8").read())
        p.stdin.close()
        res, first_text = None, None
        with open(os.path.join(OUT, f"{wid}.stream.jsonl"), "w", encoding="utf-8") as f:
            for line in p.stdout:
                f.write(line)
                try:
                    ev = json.loads(line)
                except ValueError:
                    continue
                if ev.get("type") == "assistant" and first_text is None and any(
                        b.get("type") == "text" for b in (ev.get("message") or {}).get("content") or []):
                    first_text = time.time()
                if ev.get("type") == "result":
                    res = ev
        p.wait(timeout=180)
        end = time.time()
        ok = bool(res) and res.get("is_error") is False and res.get("terminal_reason") == "completed"
        if ok:
            self.session = res.get("session_id")
        msgs = parse(res.get("result"), refs) if ok else None
        u = (res or {}).get("usage") or {}
        log("claude_end", wake=wid, ok=ok, secs=round(end - start, 2),
            first_text=round(first_text - start, 2) if first_text else None,
            n_msgs=None if msgs is None else len(msgs), raw=(res or {}).get("result"),
            input_side=u.get("input_tokens", 0) + u.get("cache_read_input_tokens", 0) + u.get("cache_creation_input_tokens", 0),
            output=u.get("output_tokens"))
        if not msgs:
            if msgs is None:
                log("invalid", wake=wid)
            return
        for i, (reply_to, text) in enumerate(msgs):
            delay = min(TYPING_CAP, len(text) * TYPING_PER_CHAR)
            if i == 0:
                delay = max(0.0, delay - (end - job["t"]))  # 第一条扣除已经等待的时间
            time.sleep(delay)
            segs = ([{"type": "reply", "data": {"id": str(reply_to)}}] if reply_to else []) + \
                   [{"type": "text", "data": {"text": text}}]
            t0 = time.time()
            r = self.call("send_group_msg", {"group_id": GROUP, "message": segs})
            log("sent", wake=wid, idx=i, delay=round(delay, 2), api_secs=round(time.time() - t0, 2),
                status=r.get("status"), message_id=(r.get("data") or {}).get("message_id"))
        self.last_spoke = time.time()


def main():
    os.makedirs(OUT, exist_ok=True)
    os.makedirs("/data/ws", exist_ok=True)
    bot = Bot()
    sysf = os.path.join(OUT, "system.md")
    if not os.path.exists(sysf):
        sys.exit("先把 system.md（基础身份正文 + 输出格式）放到 /data/out/e12/")
    log("start", self_id=bot.self_id, model=MODEL)
    threading.Thread(target=bot.worker, daemon=True).start()
    bot.reader()


if __name__ == "__main__":
    main()
