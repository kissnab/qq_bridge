"""E06 容器连接。在 bridge 容器内运行。不是正式代码。

用法：python3 -I /exp/docker/e06.py net | sqlite <目录>
"""

import json
import multiprocessing
import os
import socket
import sqlite3
import sys
import time
import urllib.error
import urllib.request


def http(url, headers=None, data=None, proxy="env", timeout=10):
    """返回 (状态码或错误, 耗时)。proxy="env" 按环境变量，None 表示直连。"""
    handlers = [] if proxy == "env" else [urllib.request.ProxyHandler({})]
    opener = urllib.request.build_opener(*handlers)
    req = urllib.request.Request(url, data=data, headers=headers or {}, method="POST" if data else "GET")
    t = time.time()
    try:
        with opener.open(req, timeout=timeout) as r:
            return r.status, round(time.time() - t, 2)
    except urllib.error.HTTPError as e:
        return e.code, round(time.time() - t, 2)
    except Exception as e:  # noqa: BLE001
        return f"{type(e).__name__}: {e}"[:120], round(time.time() - t, 2)


def net():
    secret = os.environ["EMBED_SECRET"]
    r = {}
    r["hosts_entry"] = [l.strip() for l in open("/etc/hosts") if "host.docker.internal" in l]
    r["resolve_host_docker_internal"] = socket.gethostbyname("host.docker.internal")
    r["proxy_env"] = {k: v for k, v in os.environ.items() if "proxy" in k.lower()}
    r["anthropic_via_proxy"] = http("https://api.anthropic.com/v1/messages")
    r["anthropic_direct"] = http("https://api.anthropic.com/v1/messages", proxy=None, timeout=8)
    r["embedding_with_secret"] = http("http://embedding:8000/embed", {"Authorization": f"Bearer {secret}"}, b"{}")
    r["embedding_no_secret"] = http("http://embedding:8000/embed", data=b"{}")
    r["embedding_bad_secret"] = http("http://embedding:8000/embed", {"Authorization": "Bearer x"}, b"{}")
    for k, v in r.items():
        print(k, json.dumps(v, ensure_ascii=False))


def _writer(path, wid, n):
    con = sqlite3.connect(path, timeout=30)
    con.execute("PRAGMA busy_timeout=30000")
    for i in range(n):
        with con:
            con.execute("INSERT INTO t(w, i, body) VALUES (?, ?, ?)", (wid, i, "x" * 200))
    con.close()


def _reader(path, stop_after):
    con = sqlite3.connect(path, timeout=30)
    t, count, errs = time.time(), 0, 0
    while time.time() - t < stop_after:
        try:
            con.execute("SELECT count(*) FROM t").fetchone()
            count += 1
        except sqlite3.Error:
            errs += 1
    print(f"  reader: {count} 次查询，{errs} 次错误")


def sqlite_test(d):
    os.makedirs(d, exist_ok=True)
    path = os.path.join(d, "e06.db")
    for suffix in ("", "-wal", "-shm"):
        if os.path.exists(path + suffix):
            os.remove(path + suffix)
    con = sqlite3.connect(path)
    print("  journal_mode:", con.execute("PRAGMA journal_mode=WAL").fetchone()[0])
    con.execute("CREATE TABLE t(id INTEGER PRIMARY KEY, w INT, i INT, body TEXT)")
    con.commit()
    t = time.time()
    procs = [multiprocessing.Process(target=_writer, args=(path, w, 1000)) for w in range(2)]
    rd = multiprocessing.Process(target=_reader, args=(path, 3))
    for p in procs + [rd]:
        p.start()
    for p in procs + [rd]:
        p.join()
    el = time.time() - t
    print("  rows:", con.execute("SELECT count(*) FROM t").fetchone()[0], "（应为 2000）")
    print("  integrity:", con.execute("PRAGMA integrity_check").fetchone()[0])
    print(f"  2 个写进程各 1000 次事务：{el:.2f} 秒")
    con.close()


if __name__ == "__main__":
    if sys.argv[1] == "net":
        net()
    else:
        sqlite_test(sys.argv[2])
