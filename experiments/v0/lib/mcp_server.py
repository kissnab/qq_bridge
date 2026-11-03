"""V0 实验用的最小 MCP 服务（Streamable HTTP，只用标准库）。

不是正式代码。只实现实验需要的部分：initialize、tools/list、tools/call、ping，
用 Bearer 令牌鉴权，并把每个请求连同时间戳写入日志。

用法：python3 -I mcp_server.py --port 18765 --token T --log out/server.jsonl [--image path]
"""

import argparse
import base64
import json
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

TOOLS = [
    {
        "name": "note",
        "description": "记下一句话。测试用。",
        "inputSchema": {
            "type": "object",
            "properties": {"text": {"type": "string"}},
            "required": ["text"],
        },
    },
    {
        "name": "get_time",
        "description": "返回服务器当前时间。测试用。",
        "inputSchema": {"type": "object", "properties": {}},
    },
    {
        "name": "slow",
        "description": "等待指定秒数后返回。测试用。",
        "inputSchema": {
            "type": "object",
            "properties": {"seconds": {"type": "number"}},
            "required": ["seconds"],
        },
    },
    {
        "name": "view_image",
        "description": "返回一张测试图片。",
        "inputSchema": {"type": "object", "properties": {}},
    },
]

_log_lock = threading.Lock()


def log(path, entry):
    entry["t"] = time.time()
    with _log_lock, open(path, "a", encoding="utf-8") as f:
        f.write(json.dumps(entry, ensure_ascii=False) + "\n")


def make_handler(args):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *a):  # 静默默认的访问日志
            pass

        def _send(self, code, body=None, headers=None):
            self.send_response(code)
            for k, v in (headers or {}).items():
                self.send_header(k, v)
            if body is None:
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            data = json.dumps(body, ensure_ascii=False).encode("utf-8")
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def _authorized(self):
            ok = self.headers.get("Authorization") == f"Bearer {args.token}"
            if not ok:
                log(args.log, {"event": "unauthorized", "path": self.path})
                self._send(401, {"error": "unauthorized"})
            return ok

        def do_GET(self):
            if not self._authorized():
                return
            log(args.log, {"event": "get"})
            self._send(405)

        def do_DELETE(self):
            if not self._authorized():
                return
            log(args.log, {"event": "delete"})
            self._send(200)

        def do_POST(self):
            if not self._authorized():
                return
            length = int(self.headers.get("Content-Length", "0"))
            msg = json.loads(self.rfile.read(length) or b"null")
            msgs = msg if isinstance(msg, list) else [msg]
            replies = [r for r in (self.handle_rpc(m) for m in msgs) if r is not None]
            if not replies:
                self._send(202)
                return
            self._send(200, replies if isinstance(msg, list) else replies[0],
                       {"Mcp-Session-Id": "v0-session"})

        def handle_rpc(self, m):
            method, mid, params = m.get("method"), m.get("id"), m.get("params") or {}
            log(args.log, {"event": "rpc", "method": method, "id": mid,
                           "params": params if method == "tools/call" else None})
            if mid is None:  # 通知
                return None
            if method == "initialize":
                result = {
                    "protocolVersion": params.get("protocolVersion", "2025-06-18"),
                    "capabilities": {"tools": {}},
                    "serverInfo": {"name": "v0-bridge", "version": "0.0.1"},
                }
            elif method == "tools/list":
                result = {"tools": TOOLS}
            elif method == "ping":
                result = {}
            elif method == "tools/call":
                result = self.call(params.get("name"), params.get("arguments") or {})
            else:
                return {"jsonrpc": "2.0", "id": mid,
                        "error": {"code": -32601, "message": f"unknown method {method}"}}
            return {"jsonrpc": "2.0", "id": mid, "result": result}

        def call(self, name, a):
            if name == "note":
                text = f"已暂存：{a.get('text', '')}"
            elif name == "get_time":
                text = time.strftime("%Y-%m-%d %H:%M:%S")
            elif name == "slow":
                secs = float(a.get("seconds", 1))
                log(args.log, {"event": "slow_begin", "seconds": secs})
                time.sleep(secs)
                log(args.log, {"event": "slow_end"})
                text = f"等了 {secs} 秒"
            elif name == "view_image":
                if not args.image:
                    return {"content": [{"type": "text", "text": "没有配置图片"}], "isError": True}
                with open(args.image, "rb") as f:
                    data = base64.b64encode(f.read()).decode()
                mime = "image/png" if args.image.endswith(".png") else "image/jpeg"
                return {"content": [{"type": "image", "data": data, "mimeType": mime}]}
            else:
                return {"content": [{"type": "text", "text": f"未知工具 {name}"}], "isError": True}
            return {"content": [{"type": "text", "text": text}]}

    return Handler


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--port", type=int, default=18765)
    p.add_argument("--token", required=True)
    p.add_argument("--log", required=True)
    p.add_argument("--image")
    args = p.parse_args()
    srv = ThreadingHTTPServer(("127.0.0.1", args.port), make_handler(args))
    print(f"listening 127.0.0.1:{args.port}", file=sys.stderr, flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
