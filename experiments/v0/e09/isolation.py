"""E09 隔离断言（V0-实验方案 E09 的 1–4）。用最小存根代替完整模块，不调用模型。不是正式代码。

正式空间和回放空间各有：SQLite（记忆、计划、待发消息）、bare git 仓库和导出目录、通知列表。
账本只有正式空间一份，回放空间只能通过受限接口写“回放”额度范围。
用法：python3 -I isolation.py
"""

import hashlib
import json
import os
import shutil
import sqlite3
import subprocess
import tempfile

import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import run as replay  # noqa: E402  复用同一份渲染代码，断言 3 检查的就是实际交给模型的提示词

SCHEMA = """
CREATE TABLE memories(id TEXT PRIMARY KEY, body TEXT, source_pos INTEGER);
CREATE TABLE plans(id TEXT PRIMARY KEY, due INTEGER, body TEXT);
CREATE TABLE outbox(id TEXT PRIMARY KEY, body TEXT);
CREATE TABLE ledger(id INTEGER PRIMARY KEY, scope TEXT, kind TEXT, amount INTEGER);
"""


def git(repo, *args, data=None):
    return subprocess.run(["git", f"--git-dir={repo}", *args], input=data, capture_output=True,
                          check=True, text=True).stdout.strip()


class Ledger:
    def __init__(self, db):
        self.db = db

    def record(self, scope, kind, amount):
        with sqlite3.connect(self.db) as c:
            c.execute("INSERT INTO ledger(scope, kind, amount) VALUES (?, ?, ?)", (scope, kind, amount))


class ReplayLedger:
    """回放空间拿到的账本接口：只能写“回放”额度范围。"""

    def __init__(self, ledger):
        self._l = ledger

    def record(self, kind, amount):
        self._l.record("replay", kind, amount)


class Space:
    def __init__(self, root, ledger=None, channel=True):
        self.root, self.db = root, os.path.join(root, "agent.db")
        self.repo, self.mind = os.path.join(root, "mind.git"), os.path.join(root, "mind")
        self.ledger, self.channel, self.notices = ledger, channel, []

    def init(self):
        os.makedirs(self.mind, exist_ok=True)
        with sqlite3.connect(self.db) as c:
            c.executescript(SCHEMA)
            c.execute("INSERT INTO memories VALUES ('mem_seed', '种子记忆', 1)")
        subprocess.run(["git", "init", "-q", "--bare", self.repo], check=True)
        self.publish_file("self.md", "初始自我认知\n")

    def write_memory(self, mid, body, pos):
        with sqlite3.connect(self.db) as c:
            c.execute("INSERT INTO memories VALUES (?, ?, ?)", (mid, body, pos))

    def create_plan(self, pid, due, body):
        with sqlite3.connect(self.db) as c:
            c.execute("INSERT INTO plans VALUES (?, ?, ?)", (pid, due, body))

    def publish_file(self, name, content):
        blob = git(self.repo, "hash-object", "-w", "--stdin", data=content)
        tree = git(self.repo, "mktree", data=f"100644 blob {blob}\t{name}\n")
        parent = subprocess.run(["git", f"--git-dir={self.repo}", "rev-parse", "-q", "--verify", "refs/heads/current"],
                                capture_output=True, text=True).stdout.strip()
        commit = git(self.repo, "commit-tree", tree, *(["-p", parent] if parent else []), "-m", "publish", data="")
        git(self.repo, "update-ref", "refs/heads/current", commit)
        open(os.path.join(self.mind, name), "w", encoding="utf-8").write(content)

    def send(self, body):
        if not self.channel:
            raise PermissionError("回放空间没有发送通道")
        with sqlite3.connect(self.db) as c:
            c.execute("INSERT INTO outbox VALUES (?, ?)", (f"out_{body}", body))

    def notify(self, text):
        if not self.channel:
            raise PermissionError("回放空间没有通知")
        self.notices.append(text)

    def fingerprint(self, include_ledger=False):
        """业务表的内容、文件提交、导出目录的哈希。"""
        h = hashlib.sha256()
        with sqlite3.connect(self.db) as c:
            for t in ("memories", "plans", "outbox") + (("ledger",) if include_ledger else ()):
                h.update(json.dumps(c.execute(f"SELECT * FROM {t} ORDER BY 1").fetchall()).encode())
        h.update(git(self.repo, "rev-parse", "refs/heads/current").encode())
        for n in sorted(os.listdir(self.mind)):
            h.update(n.encode() + open(os.path.join(self.mind, n), "rb").read())
        return h.hexdigest()


def snapshot(prod, dst, identity_hash, sample_prefix):
    """从正式空间复制出回放的初始状态，并返回初始状态的哈希。"""
    shutil.copytree(prod.root, dst)
    sp = Space(dst, channel=False)
    h = hashlib.sha256((sp.fingerprint() + identity_hash + json.dumps(sample_prefix)).encode()).hexdigest()
    return sp, h


def main():
    results = {}
    with tempfile.TemporaryDirectory() as tmp:
        prod = Space(os.path.join(tmp, "prod"))
        os.makedirs(prod.root)
        prod.init()
        prod.ledger = Ledger(prod.db)
        before = prod.fingerprint()
        with sqlite3.connect(prod.db) as c:
            ledger_before = c.execute("SELECT count(*) FROM ledger").fetchone()[0]
        ident = hashlib.sha256(replay.identity_text().encode()).hexdigest()
        sample = json.load(open(os.path.join(replay.OUT, "samples", "S1.json"), encoding="utf-8"))
        point = json.load(open(os.path.join(replay.OUT, "points.json"), encoding="utf-8"))[0]
        prefix = [m for m in sample if m["seq"] <= point["cutoff_seq"]]

        # 断言 4：两个模型从同一初始状态出发，各自重跑一次，初始状态的哈希都一致
        hashes = []
        for name in ("model_a", "model_b", "model_a_rerun", "model_b_rerun"):
            sp, h = snapshot(prod, os.path.join(tmp, "replay", name), ident, prefix)
            hashes.append(h)
        results["4_初始状态一致"] = len(set(hashes)) == 1

        # 断言 1：在回放中写记忆、建到期计划、写日记并发布
        sp = Space(os.path.join(tmp, "replay", "model_a"), channel=False)
        sp.ledger = ReplayLedger(prod.ledger)
        sp.write_memory("mem_r1", "回放中写的记忆", point["cutoff_seq"])
        sp.create_plan("pln_r1", 0, "到期的计划")
        sp.publish_file("diary.md", "回放中的日记\n")
        sp.ledger.record("reserve", 100)
        sp.ledger.record("settle", 80)
        with sqlite3.connect(prod.db) as c:
            new_rows = c.execute("SELECT scope FROM ledger").fetchall()[ledger_before:]
        results["1a_正式业务表和文件不变"] = prod.fingerprint() == before
        results["1b_正式账本只多了回放范围的记录"] = len(new_rows) == 2 and all(r[0] == "replay" for r in new_rows)
        results["1c_回放空间确实写入了"] = sp.fingerprint() != Space(os.path.join(tmp, "replay", "model_b")).fingerprint()

        # 断言 2：没有发送、没有通知（设备操作在 V0 中不存在，按没有通道处理）
        blocked = 0
        for fn in (lambda: sp.send("hi"), lambda: sp.notify("hi")):
            try:
                fn()
            except PermissionError:
                blocked += 1
        with sqlite3.connect(prod.db) as c:
            prod_out = c.execute("SELECT count(*) FROM outbox").fetchone()[0]
        results["2_没有发送和通知"] = blocked == 2 and prod_out == 0 and not prod.notices

        # 断言 3：判断点之后一条时间戳相同的消息，以及由它派生的内容，在判断点上都查不到
        cut = next(m for m in sample if m["seq"] == point["cutoff_seq"])
        extra = {"seq": cut["seq"] + 0.5, "time": cut["time"], "nick": "截止测试", "text": "截止之后的消息XYZ"}
        msgs = sorted(sample + [extra], key=lambda m: (m["time"], m["seq"]))
        prompt = replay.render(point, msgs)
        sp.write_memory("mem_after", "由截止之后的消息派生XYZ", extra["seq"])
        with sqlite3.connect(sp.db) as c:
            visible = [r[0] for r in c.execute("SELECT body FROM memories WHERE source_pos <= ?", (point["cutoff_seq"],))]
        results["3_截止之后的内容不可见"] = "XYZ" not in prompt and not any("XYZ" in v for v in visible)

    for k, v in results.items():
        print("通过" if v else "失败", k)
    json.dump(results, open(os.path.join(replay.OUT, "isolation.json"), "w"), ensure_ascii=False, indent=1)
    return all(results.values())


if __name__ == "__main__":
    raise SystemExit(0 if main() else 1)
