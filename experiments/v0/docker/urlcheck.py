"""E08 媒体链接有效期：按事件时间在 1、6、24 小时后各请求一次。不是正式代码。"""

import json
import time
import urllib.error
import urllib.request

EV = "/data/out/e08/events.jsonl"
OUT = "/data/out/e08/urlcheck.jsonl"
CHECKS = [3600, 6 * 3600, 24 * 3600]
done = set()


def probe(url):
    req = urllib.request.Request(url, headers={"Range": "bytes=0-0"})
    try:
        with urllib.request.urlopen(req, timeout=10) as r:
            return r.status
    except urllib.error.HTTPError as e:
        return e.code
    except Exception as e:  # noqa: BLE001
        return type(e).__name__


while True:
    for line in open(EV, encoding="utf-8"):
        rec = json.loads(line)
        ev = rec["event"]
        for i, seg in enumerate(ev.get("message") or []):
            url = (seg.get("data") or {}).get("url")
            if not url:
                continue
            for c in CHECKS:
                key = (ev.get("message_id"), i, c)
                if key in done or time.time() < rec["t"] + c:
                    continue
                done.add(key)
                with open(OUT, "a", encoding="utf-8") as f:
                    f.write(json.dumps({"msg": ev.get("message_id"), "seg": seg["type"], "after_s": c,
                                        "status": probe(url), "at": time.time()}) + "\n")
    time.sleep(300)
