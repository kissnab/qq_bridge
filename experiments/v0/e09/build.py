"""E09 第一步：把合并转发整理成样例，选出判断点。不调用模型。不是正式代码。

输入：docker/out/data/out/e08/forwards/、e08/samples.json
输出：e09/out/samples/<样例>.json（整理后的消息）、e09/out/points.json（判断点）
用法：python3 -I build.py
"""

import glob
import json
import os
import random

HERE = os.path.dirname(os.path.abspath(__file__))
E08 = os.path.join(HERE, "..", "docker", "out", "data", "out", "e08")
OUT = os.path.join(HERE, "out")
WINDOW = 30          # 每个判断点带入的最近消息条数
MIN_CONTEXT = 20     # 判断点之前至少要有这么多条
POINTS_MAIN = 3      # 每段主样例的判断点数
POINTS_QUIET = 2     # 每段沉默测试的判断点数


def render_segments(segs):
    """把消息段转成回放中显示的文字。与 04 的渲染规则对应，V0 只做最小版本。"""
    out = []
    for s in segs or []:
        t, d = s.get("type"), s.get("data") or {}
        if t == "text":
            out.append(d.get("text", ""))
        elif t == "image":
            summ = (d.get("summary") or "").strip("[]")
            out.append(f"[表情包：{summ}]" if summ else "[图片]")
        elif t == "face":
            raw = d.get("raw") or {}
            try:
                raw = json.loads(raw) if isinstance(raw, str) else raw  # 直接收到的事件中是字符串，转发中是对象
                out.append(f"[表情{raw.get('faceText', '')}]")
            except (ValueError, AttributeError):
                out.append("[表情]")
        elif t == "reply":
            out.append("[引用了一条不在记录中的消息] ")
        elif t == "at":
            out.append(f"@{d.get('qq')} ")
        else:
            out.append({"video": "[视频]", "record": "[语音]", "forward": "[聊天记录]",
                        "json": "[卡片消息]"}.get(t, f"[{t}]"))
    return "".join(out).strip()


def load_forwards():
    files = sorted(glob.glob(os.path.join(E08, "forwards", "*.json")), key=lambda f: json.load(open(f))["t"])
    segs = []
    for f in files:
        msgs = json.load(open(f, encoding="utf-8"))["response"]["data"]["messages"]
        if len(msgs) > 3:  # 去掉 3 条的测试记录
            segs.append(msgs)
    return segs


def stitch(parts):
    """按时间合并同一对话的几段，去掉重叠的消息。"""
    seen, out = set(), []
    for m in sorted((m for p in parts for m in p), key=lambda m: m["time"]):
        text = render_segments(m.get("message"))
        key = (m["time"], m["sender"]["nickname"], text[:30])
        if key in seen:
            continue
        seen.add(key)
        out.append({"time": m["time"], "nick": m["sender"]["nickname"], "text": text,
                    "segs": [s.get("type") for s in m.get("message") or []]})
    for i, m in enumerate(out, 1):
        m["seq"] = i
    return out


def pick_points(msgs, n, rng):
    """选判断点：优先一个问句之后、一个长间隔之后，其余随机。判断点 = 这条消息刚发出之后。"""
    idx = range(MIN_CONTEXT, len(msgs))
    question = [i for i in idx if msgs[i]["text"].rstrip().endswith(("？", "?", "吗", "呢"))]
    lull = [i for i in idx if msgs[i]["time"] - msgs[i - 1]["time"] >= 300]
    chosen = []
    for pool, kind in ((question, "question"), (lull, "after_gap")):
        pool = [i for i in pool if all(abs(i - c) >= 8 for c, _ in chosen)]
        if pool and len(chosen) < n:
            chosen.append((rng.choice(pool), kind))
    rest = [i for i in idx if all(abs(i - c) >= 8 for c, _ in chosen)]
    while len(chosen) < n and rest:
        i = rng.choice(rest)
        chosen.append((i, "random"))
        rest = [j for j in rest if abs(j - i) >= 8]
    return sorted(chosen)


def main():
    rng = random.Random(20261105)
    os.makedirs(os.path.join(OUT, "samples"), exist_ok=True)
    forwards = load_forwards()
    plan = json.load(open(os.path.join(E08, "samples.json"), encoding="utf-8"))
    points = []
    for group, n in (("main", POINTS_MAIN), ("silence_tests", POINTS_QUIET)):
        for s in plan[group]:
            msgs = stitch([forwards[k - 1] for k in s["segs"]])
            json.dump(msgs, open(os.path.join(OUT, "samples", f"{s['id']}.json"), "w"), ensure_ascii=False)
            for i, kind in pick_points(msgs, n, rng):
                points.append({"point": f"{s['id']}-{msgs[i]['seq']}", "sample": s["id"], "group": group,
                               "kind": kind, "cutoff_seq": msgs[i]["seq"],
                               "window": [m["seq"] for m in msgs[max(0, i + 1 - WINDOW):i + 1]]})
            print(s["id"], "条数", len(msgs), "判断点", [p["cutoff_seq"] for p in points if p["sample"] == s["id"]])
    json.dump(points, open(os.path.join(OUT, "points.json"), "w"), ensure_ascii=False, indent=1)
    print("判断点合计", len(points))


if __name__ == "__main__":
    main()
