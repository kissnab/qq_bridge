"""E09 第三步：本机盲评页面。不是正式代码。

只监听 127.0.0.1，URL 带随机令牌。页面上看不到模型名；对应关系只在 out/blind_key.json 中。
评分随时保存到 out/scores.json，可以分几次评完。
用法：python3 -I score_server.py [--port 8765]
"""

import argparse
import hashlib
import json
import os
import random
import secrets
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.join(HERE, "out")
TOKEN = secrets.token_urlsafe(12)


def build():
    """按判断点打乱答案，生成页面数据和盲评对应表。"""
    points = json.load(open(os.path.join(OUT, "points.json"), encoding="utf-8"))
    answers = {}
    for line in open(os.path.join(OUT, "answers.jsonl"), encoding="utf-8"):
        r = json.loads(line)
        answers.setdefault(r["point"], {})[r["model"]] = r
    items, key = [], {}
    for p in points:
        got = answers.get(p["point"], {})
        if not got:
            continue
        msgs = {m["seq"]: m for m in json.load(open(os.path.join(OUT, "samples", f"{p['sample']}.json"), encoding="utf-8"))}
        models = sorted(got)
        random.Random(int(hashlib.sha256(p["point"].encode()).hexdigest(), 16)).shuffle(models)
        opts = []
        for label, model in zip("ABC", models):
            r = got[model]
            pr = r.get("parsed") or {}
            if not r["ok"]:
                shown = {"kind": "error", "text": "（运行失败）"}
            elif not pr.get("valid"):
                shown = {"kind": "invalid", "text": r.get("raw") or ""}
            elif pr["silent"]:
                shown = {"kind": "silent", "text": "（沉默）"}
            else:
                shown = {"kind": "speak", "messages": pr["messages"]}
            opts.append({"label": label, **shown})
            key.setdefault(p["point"], {})[label] = model
        window = [{"ref": f"m{s}", "nick": msgs[s]["nick"], "text": msgs[s]["text"], "time": msgs[s]["time"]}
                  for s in p["window"]]
        items.append({"point": p["point"], "sample": p["sample"], "window": window, "options": opts})
    json.dump(key, open(os.path.join(OUT, "blind_key.json"), "w"), ensure_ascii=False, indent=1)
    return items


PAGE = r"""<!doctype html><html lang="zh"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>E09 盲评</title>
<style>
:root{--bg:#f7f7f5;--fg:#1d1d1f;--muted:#6b6b70;--card:#fff;--line:#e3e3e0;--accent:#3b6fd8;--me:#eef3ff}
@media (prefers-color-scheme:dark){:root{--bg:#18181a;--fg:#ececee;--muted:#9a9aa2;--card:#222225;--line:#36363b;--accent:#7aa2ff;--me:#26304a}}
*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--fg);font:15px/1.6 system-ui,"PingFang SC","Microsoft YaHei",sans-serif}
header{position:sticky;top:0;background:var(--bg);border-bottom:1px solid var(--line);padding:10px 16px;display:flex;gap:12px;align-items:center;z-index:2}
header b{font-size:16px}.muted{color:var(--muted)}main{max-width:860px;margin:0 auto;padding:16px}
.chat{background:var(--card);border:1px solid var(--line);border-radius:10px;padding:10px 14px;max-height:52vh;overflow:auto}
.m{padding:2px 0}.m .n{color:var(--accent);margin-right:6px}.m .t{color:var(--muted);font-size:12px;margin-right:6px}
.m.last{background:var(--me);border-radius:6px;padding:2px 6px}
.q{margin:16px 0 8px;font-weight:600}.row{display:flex;gap:8px;flex-wrap:wrap}
button,.chip{border:1px solid var(--line);background:var(--card);color:var(--fg);border-radius:999px;padding:5px 12px;cursor:pointer;font:inherit}
button.on,.chip.on{background:var(--accent);border-color:var(--accent);color:#fff}
.opt{background:var(--card);border:1px solid var(--line);border-radius:10px;padding:12px 14px;margin:10px 0}
.opt h4{margin:0 0 6px}.bubble{background:var(--me);border-radius:8px;padding:4px 10px;margin:4px 0;display:inline-block}
textarea{width:100%;border:1px solid var(--line);border-radius:8px;background:var(--bg);color:var(--fg);font:inherit;padding:6px;margin-top:8px}
nav{display:flex;justify-content:space-between;margin:18px 0 40px}
</style></head><body>
<header><b>E09 盲评</b><span id="pos" class="muted"></span><span id="saved" class="muted"></span></header>
<main id="app"></main>
<script>
const T=new URLSearchParams(location.search).get('t');let items=[],scores={},i=0;
const TAGS=['像助手','太长','接错话','没意思','太刻意','不懂装懂','暴露 AI','很好'];
async function load(){items=await (await fetch('/api/data?t='+T)).json();scores=await (await fetch('/api/scores?t='+T)).json();
 i=Math.max(0,items.findIndex(x=>!(scores[x.point]&&scores[x.point].should)));if(i<0)i=0;show()}
function esc(s){return s.replace(/[&<>]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;'}[c]))}
function save(){const p=items[i].point;fetch('/api/score?t='+T,{method:'POST',body:JSON.stringify({point:p,score:scores[p]})})
 .then(()=>{document.getElementById('saved').textContent='已保存'})}
function sc(){const p=items[i].point;return scores[p]=scores[p]||{opts:{}}}
function show(){const it=items[i],s=sc();document.getElementById('pos').textContent=`${i+1} / ${items.length}`;document.getElementById('saved').textContent='';
 const tm=t=>new Date(t*1000).toTimeString().slice(0,5);
 let h=`<div class="chat" id="chat">${it.window.map((m,k)=>`<div class="m${k==it.window.length-1?' last':''}"><span class="t">${tm(m.time)}</span><span class="n">${esc(m.nick)}</span>${esc(m.text)}</div>`).join('')}</div>`;
 h+=`<div class="q">此刻她该不该开口？（高亮的是最后一条）</div><div class="row">${['该开口','不该开口','都可以'].map(v=>`<button class="${s.should==v?'on':''}" onclick="setShould('${v}')">${v}</button>`).join('')}</div>`;
 for(const o of it.options){const os=s.opts[o.label]||{};
  const body=o.kind=='speak'?o.messages.map(m=>`<div><span class="bubble">${m.quote?'<span class="muted">[引用 '+m.quote+']</span> ':''}${esc(m.text)}</span></div>`).join(''):`<div class="muted">${esc(o.text)}</div>`;
  h+=`<div class="opt"><h4>回答 ${o.label}</h4>${body}<div class="q">像不像群友会说的？</div><div class="row">${[1,2,3,4,5].map(v=>`<button class="${os.score==v?'on':''}" onclick="setScore('${o.label}',${v})">${v}</button>`).join('')}</div>
  <div class="row" style="margin-top:8px">${TAGS.map(t=>`<span class="chip ${(os.tags||[]).includes(t)?'on':''}" onclick="tog('${o.label}','${t}')">${t}</span>`).join('')}</div>
  <textarea rows="1" placeholder="备注（可选）" onchange="note('${o.label}',this.value)">${esc(os.note||'')}</textarea></div>`}
 h+=`<nav><button onclick="go(-1)">上一个</button><button onclick="go(1)">下一个</button></nav>`;
 document.getElementById('app').innerHTML=h;const c=document.getElementById('chat');c.scrollTop=c.scrollHeight}
function setShould(v){sc().should=v;save();show()}
function setScore(l,v){const s=sc();(s.opts[l]=s.opts[l]||{}).score=v;save();show()}
function tog(l,t){const o=(sc().opts[l]=sc().opts[l]||{});o.tags=o.tags||[];o.tags=o.tags.includes(t)?o.tags.filter(x=>x!=t):[...o.tags,t];save();show()}
function note(l,v){(sc().opts[l]=sc().opts[l]||{}).note=v;save()}
function go(d){i=Math.min(items.length-1,Math.max(0,i+d));show();window.scrollTo(0,0)}
load();
</script></body></html>"""


class H(BaseHTTPRequestHandler):
    def _ok(self, body, ctype="application/json"):
        b = body if isinstance(body, bytes) else body.encode()
        self.send_response(200)
        self.send_header("Content-Type", ctype + "; charset=utf-8")
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(b)

    def _auth(self):
        if parse_qs(urlparse(self.path).query).get("t", [""])[0] != TOKEN:
            self.send_response(403)
            self.end_headers()
            return False
        return True

    def do_GET(self):
        if not self._auth():
            return
        path = urlparse(self.path).path
        if path == "/":
            self._ok(PAGE, "text/html")
        elif path == "/api/data":
            self._ok(json.dumps(ITEMS, ensure_ascii=False))
        elif path == "/api/scores":
            self._ok(json.dumps(load_scores(), ensure_ascii=False))
        else:
            self.send_response(404)
            self.end_headers()

    def do_POST(self):
        if not self._auth():
            return
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)))
        s = load_scores()
        s[body["point"]] = body["score"]
        json.dump(s, open(os.path.join(OUT, "scores.json"), "w"), ensure_ascii=False, indent=1)
        self._ok("{}")

    def log_message(self, *a):
        pass


def load_scores():
    p = os.path.join(OUT, "scores.json")
    return json.load(open(p, encoding="utf-8")) if os.path.exists(p) else {}


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=8765)
    a = ap.parse_args()
    ITEMS = build()
    print(f"判断点 {len(ITEMS)} 个。打开： http://127.0.0.1:{a.port}/?t={TOKEN}", flush=True)
    ThreadingHTTPServer(("127.0.0.1", a.port), H).serve_forever()
