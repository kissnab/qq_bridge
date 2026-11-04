"""E08 NapCat 事件记录。在 bridge 容器内常驻运行。不是正式代码。

白名单（/data/out/e08/allow.json）中的会话保存完整事件；其他会话只记录字段结构，不存正文。
收到合并转发时调用 get_forward_msg，把完整内容存到 forwards/。
用法：python3 -I /exp/docker/e08.py
"""

import json
import os
import sys
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from onebot_ws import WS  # noqa: E402

OUT = "/data/out/e08"
TOKEN = open("/data/secrets/onebot_token").read().strip()


def shape(v):
    """只保留结构：字段名和类型，消息段只保留 type 和字段名。"""
    if isinstance(v, dict):
        return {k: shape(x) for k, x in v.items()}
    if isinstance(v, list):
        if v and isinstance(v[0], dict) and "type" in v[0]:
            return [{"type": s.get("type"), "data": sorted((s.get("data") or {}).keys())} for s in v]
        return [shape(v[0])] if v else []
    return type(v).__name__


def allowed(ev, allow):
    if ev.get("group_id") is not None:
        return ev["group_id"] in allow.get("groups", [])
    uid = ev.get("target_id") if ev.get("post_type") == "message_sent" else ev.get("user_id")
    if ev.get("post_type") == "notice":  # 私聊撤回、私聊戳一戳等没有 message_type
        return uid in allow.get("users", []) or ev.get("sender_id") in allow.get("users", [])
    return ev.get("message_type") == "private" and uid in allow.get("users", [])


def append(name, obj):
    with open(os.path.join(OUT, name), "a", encoding="utf-8") as f:
        f.write(json.dumps(obj, ensure_ascii=False) + "\n")


def main():
    os.makedirs(os.path.join(OUT, "forwards"), exist_ok=True)
    allow_path = os.path.join(OUT, "allow.json")
    if not os.path.exists(allow_path):
        json.dump({"users": [], "groups": []}, open(allow_path, "w"))
    w = WS("napcat", 3001, TOKEN, timeout=None)
    pending = []
    w.on_event = pending.append
    print("connected", w.status, flush=True)
    n = 0
    while True:
        ev = pending.pop(0) if pending else w.recv()
        if ev.get("post_type") == "meta_event":
            continue
        allow = json.load(open(allow_path))
        t = time.time()
        full = allowed(ev, allow)
        kind = "/".join(str(ev.get(k)) for k in ("post_type", "message_type", "notice_type", "request_type",
                                                   "sub_type") if ev.get(k) is not None)
        append("shapes.jsonl", {"t": t, "kind": kind, "full": full,
                                "chat": ev.get("group_id") or ("p" if ev.get("message_type") == "private" else None),
                                "shape": shape(ev)})
        if not full:
            continue
        append("events.jsonl", {"t": t, "event": ev})
        for seg in ev.get("message") or []:
            if seg.get("type") == "forward":
                fid = seg["data"].get("id")
                n += 1
                r = w.call("get_forward_msg", {"message_id": fid}, echo=f"fwd{n}")
                json.dump({"t": t, "id": fid, "from_message_id": ev.get("message_id"), "response": r},
                          open(os.path.join(OUT, "forwards", f"{int(t)}_{n}.json"), "w"), ensure_ascii=False)
                print("forward saved", fid, r.get("status"), len((r.get("data") or {}).get("messages") or []),
                      flush=True)


if __name__ == "__main__":
    while True:  # NapCat 掉线或重启后自动重连
        try:
            main()
        except (ConnectionError, OSError) as e:
            print("disconnected:", type(e).__name__, e, flush=True)
            time.sleep(10)
