#!/usr/bin/env python3
"""
OBS-1: A小姐 (qq_bridge) 零侵入只读运行观测程序（已修复 P0-5 全部统计口径）。
- 严格只读：挂载 /data:ro，复制快照到 /tmp/obs_snap（含 -wal/-shm，不丢未 checkpoint 数据）后以 mode=ro&query_only=1 查询。
- 零模型消耗、零主观评判、严格脱敏（不输出任何聊天正文、昵称、自由错误文本或密钥）。
- 输出：
  - l0_summary.json / l0_summary.md（≤ 2K tokens，供双 AI 低成本首轮会诊）
  - l1_anomalies.json（≤ 5K tokens，按需展开的异常索引）
"""

import argparse
import collections
import datetime
import json
import math
import pathlib
import shutil
import sqlite3
import tempfile
from typing import Any, Dict, List, Optional, Tuple

TZ_SH = datetime.timezone(datetime.timedelta(hours=8))


def ts_sh(ms: Optional[int]) -> str:
    if not ms:
        return "-"
    return datetime.datetime.fromtimestamp(ms / 1000, TZ_SH).strftime("%m-%d %H:%M")


def pct(sorted_vals: List[float], p: float) -> Optional[float]:
    if not sorted_vals:
        return None
    idx = min(len(sorted_vals) - 1, max(0, int(math.ceil(p * len(sorted_vals))) - 1))
    return round(sorted_vals[idx], 2)


def est_tokens(text: str) -> int:
    ascii_chars = sum(1 for c in text if ord(c) < 128)
    non_ascii = len(text) - ascii_chars
    return int(ascii_chars / 3.5 + non_ascii * 0.9)


def open_readonly_wal_safe(data_dir: pathlib.Path, tmp_dir: pathlib.Path) -> sqlite3.Connection:
    """将 agent.db 及 -wal/-shm 拷贝到容器内临时目录后只读打开，确保读到最新已提交 WAL 数据且绝不写原卷。"""
    for name in ("agent.db", "agent.db-wal", "agent.db-shm"):
        src = data_dir / name
        if src.exists():
            shutil.copy2(src, tmp_dir / name)
    db_copy = tmp_dir / "agent.db"
    conn = sqlite3.connect(f"file:{db_copy}?mode=ro", uri=True)
    conn.execute("PRAGMA query_only = ON")
    conn.row_factory = sqlite3.Row
    return conn


def scan_stream_logs(wakes_dir: pathlib.Path, since_ms: int) -> Dict[str, Any]:
    stats: Dict[str, Any] = {
        "files_scanned": 0,
        "logical_requests": 0,
        "logical_succeeded": 0,
        "logical_failed": 0,
        "logical_incomplete": 0,
        "retried_503_requests": 0,
        "retried_503_recovered": 0,
        "retried_503_failed": 0,
        "http_errors_by_status": collections.Counter(),
        "prohibited_blocks": 0,
        "max_tokens_truncs": 0,
        "req_latencies_ms": [],
        "recent_503_samples": [],
    }
    if not wakes_dir.exists():
        return stats

    all_503_samples = []
    for p in wakes_dir.rglob("*.jsonl"):
        try:
            if since_ms > 0 and int(p.stat().st_mtime * 1000) < since_ms:
                continue
        except OSError:
            continue
        stats["files_scanned"] += 1
        calls: Dict[int, Dict[str, Any]] = {}
        try:
            with p.open("r", encoding="utf-8", errors="ignore") as f:
                for line in f:
                    line = line.strip()
                    if not line:
                        continue
                    try:
                        ev = json.loads(line)
                    except json.JSONDecodeError:
                        continue
                    at = int(ev.get("at") or 0)
                    if since_ms > 0 and at > 0 and at < since_ms:
                        continue
                    kind = ev.get("kind") or ev.get("type") or ""
                    call_no = int(ev.get("call", 0))
                    c = calls.setdefault(
                        call_no,
                        {
                            "req_at": 0,
                            "end_at": 0,
                            "retries_503": 0,
                            "err_status": 0,
                            "outcome": "incomplete",
                            "model": "",
                        },
                    )
                    if kind == "request":
                        c["req_at"] = at
                        c["model"] = ev.get("model", "")
                    elif kind == "http_retry" and int(ev.get("status", 0)) == 503:
                        c["retries_503"] += 1
                    elif kind == "http_error":
                        st = int(ev.get("status", 0))
                        c["err_status"] = st
                        c["end_at"] = at
                        c["outcome"] = "failed"
                        stats["http_errors_by_status"][str(st)] += 1
                    elif kind in ("response", "result", "assistant", "done", "usage", "stop"):
                        c["end_at"] = at
                        if ev.get("finish_reason") == "MAX_TOKENS" or ev.get("stop_reason") == "max_tokens":
                            stats["max_tokens_truncs"] += 1
                            c["outcome"] = "failed"
                        elif ev.get("error") or ev.get("class"):
                            c["outcome"] = "failed"
                        elif c["outcome"] != "failed":
                            c["outcome"] = "ok"
                    else:
                        inner = ev.get("ev")
                        if isinstance(inner, dict):
                            # 1) Gemini SSE: ev.candidates[].finishReason / ev.promptFeedback.blockReason
                            pf = inner.get("promptFeedback")
                            if isinstance(pf, dict) and pf.get("blockReason") == "PROHIBITED_CONTENT":
                                c["end_at"] = at
                                c["outcome"] = "failed"
                            cands = inner.get("candidates")
                            if isinstance(cands, list):
                                for cand in cands:
                                    if not isinstance(cand, dict):
                                        continue
                                    fr = cand.get("finishReason") or cand.get("finish_reason") or ""
                                    if not fr:
                                        continue
                                    c["end_at"] = at
                                    if fr == "MAX_TOKENS":
                                        stats["max_tokens_truncs"] += 1
                                        c["outcome"] = "failed"
                                    elif fr in ("PROHIBITED_CONTENT", "SAFETY", "BLOCKLIST", "RECITATION"):
                                        c["outcome"] = "failed"
                                    elif c["outcome"] != "failed":
                                        c["outcome"] = "ok"
                            # 2) OpenAI SSE: ev.choices[].finish_reason
                            choices = inner.get("choices")
                            if isinstance(choices, list):
                                for ch in choices:
                                    if not isinstance(ch, dict):
                                        continue
                                    fr = ch.get("finish_reason") or ""
                                    if not fr:
                                        continue
                                    c["end_at"] = at
                                    if fr == "length":
                                        stats["max_tokens_truncs"] += 1
                                        c["outcome"] = "failed"
                                    elif fr == "content_filter":
                                        c["outcome"] = "failed"
                                    elif c["outcome"] != "failed":
                                        c["outcome"] = "ok"
                            # 3) Antigravity / CLI 嵌套事件: ev.event == "result"
                            if inner.get("event") == "result" or inner.get("type") == "result":
                                c["end_at"] = at
                                if inner.get("error") or inner.get("is_error") or inner.get("status") == "error":
                                    c["outcome"] = "failed"
                                elif c["outcome"] != "failed":
                                    c["outcome"] = "ok"
                    if "PROHIBITED_CONTENT" in line or ev.get("block_reason") == "PROHIBITED_CONTENT":
                        stats["prohibited_blocks"] += 1
                        c["outcome"] = "failed"
        except OSError:
            continue

        for _, c in calls.items():
            if c["req_at"] > 0 or c["retries_503"] > 0 or c["err_status"] > 0:
                stats["logical_requests"] += 1
                if c["outcome"] == "ok":
                    stats["logical_succeeded"] += 1
                    if c["req_at"] > 0 and c["end_at"] >= c["req_at"]:
                        stats["req_latencies_ms"].append(c["end_at"] - c["req_at"])
                elif c["outcome"] == "failed":
                    stats["logical_failed"] += 1
                else:
                    stats["logical_incomplete"] += 1

                if c["retries_503"] > 0:
                    stats["retried_503_requests"] += 1
                    if c["outcome"] == "ok":
                        stats["retried_503_recovered"] += 1
                    else:
                        stats["retried_503_failed"] += 1
                    all_503_samples.append(
                        {
                            "at_ms": c["req_at"] or c["end_at"],
                            "at": ts_sh(c["req_at"] or c["end_at"]),
                            "model": c["model"],
                            "retries": c["retries_503"],
                            "outcome": c["outcome"],
                            "final_status": c["err_status"],
                        }
                    )

    all_503_samples.sort(key=lambda x: x["at_ms"], reverse=True)
    stats["recent_503_samples"] = [{k: v for k, v in x.items() if k != "at_ms"} for x in all_503_samples[:15]]
    lats = sorted(stats["req_latencies_ms"])
    stats["latency_ms_p50"] = pct(lats, 0.50)
    stats["latency_ms_p95"] = pct(lats, 0.95)
    stats["latency_ms_max"] = round(lats[-1], 1) if lats else None
    del stats["req_latencies_ms"]
    stats["http_errors_by_status"] = dict(stats["http_errors_by_status"])
    return stats


def collect(data_dir: pathlib.Path, days: int) -> Tuple[Dict[str, Any], Dict[str, Any]]:
    now = datetime.datetime.now(TZ_SH)
    now_ms = int(now.timestamp() * 1000)
    since_ms = 0 if days <= 0 else now_ms - days * 86400 * 1000

    with tempfile.TemporaryDirectory(prefix="obs_snap_") as td:
        conn = open_readonly_wal_safe(data_dir, pathlib.Path(td))
        cur = conn.cursor()

        schema_ver = cur.execute("SELECT MAX(version) FROM schema_version").fetchone()[0]

        # 1. Meta & nested status.json
        status_snap: Dict[str, Any] = {}
        sp = data_dir / "status.json"
        if sp.exists():
            try:
                raw = json.loads(sp.read_text(encoding="utf-8"))
                status_snap["updated_at"] = raw.get("updated_at")
                status_snap["paused"] = raw.get("paused", False)
                ch = raw.get("channel") or {}
                if isinstance(ch, dict):
                    status_snap["channel_state"] = ch.get("state")
                br = raw.get("brain") or {}
                if isinstance(br, dict):
                    status_snap["brain_provider"] = br.get("provider")
                    status_snap["brain_state"] = br.get("state")
                    status_snap["brain_model"] = br.get("model_chat") or br.get("model")
            except Exception:
                pass

        chats_by_status = {
            f"{r['type']}:{r['status']}": r["c"]
            for r in cur.execute("SELECT type, status, COUNT(*) c FROM chats GROUP BY type, status")
        }

        # 2. Cost: 分拆真实用量记录 vs unknown 补差记录（不再混入 COUNT(*)）
        usage_by_scope = []
        for r in cur.execute(
            """
            SELECT scope,
                   SUM(CASE WHEN model != 'unknown' THEN 1 ELSE 0 END) AS real_reqs,
                   SUM(CASE WHEN model = 'unknown' THEN 1 ELSE 0 END) AS unknown_rows,
                   COALESCE(SUM(CASE WHEN model != 'unknown' THEN input ELSE 0 END), 0) AS input_tok,
                   COALESCE(SUM(CASE WHEN model != 'unknown' THEN cache_write ELSE 0 END), 0) AS cw_tok,
                   COALESCE(SUM(CASE WHEN model != 'unknown' THEN cache_read ELSE 0 END), 0) AS cr_tok,
                   COALESCE(SUM(CASE WHEN model != 'unknown' THEN output ELSE 0 END), 0) AS out_tok,
                   COALESCE(SUM(CASE WHEN model != 'unknown' THEN weighted ELSE 0 END), 0) AS known_weighted,
                   COALESCE(SUM(CASE WHEN model = 'unknown' THEN weighted ELSE 0 END), 0) AS unknown_padding
            FROM usage_requests
            WHERE (? = 0 OR at >= ?)
            GROUP BY scope
            ORDER BY (known_weighted + unknown_padding) DESC
            """,
            (since_ms, since_ms),
        ):
            usage_by_scope.append(dict(r))

        usage_by_model = []
        for r in cur.execute(
            """
            SELECT model,
                   COUNT(*) AS rows,
                   COALESCE(SUM(input + cache_write + cache_read), 0) AS in_side,
                   COALESCE(SUM(output), 0) AS out_tok,
                   COALESCE(SUM(weighted), 0) AS weighted_tok
            FROM usage_requests
            WHERE (? = 0 OR at >= ?)
            GROUP BY model
            ORDER BY weighted_tok DESC
            """,
            (since_ms, since_ms),
        ):
            usage_by_model.append(dict(r))

        # 预留倍数：仅用已结算、无 provisional、无 unknown 补差的完整样本计算！
        res_rows = list(
            cur.execute(
                """
                SELECT r.rsv_id, r.att_id, r.scope, r.total AS reserved, r.state, r.created_at,
                       COALESCE((SELECT SUM(u.weighted) FROM usage_requests u WHERE u.att_id = r.att_id AND u.model != 'unknown' AND u.provisional = 0), 0) AS known_actual,
                       COALESCE((SELECT COUNT(*) FROM usage_requests u WHERE u.att_id = r.att_id AND (u.model = 'unknown' OR u.provisional = 1)), 0) AS bad_rows,
                       COALESCE((SELECT COUNT(*) FROM reservation_runs rr WHERE rr.att_id = r.att_id AND rr.delivered = 1 AND rr.usage_known = 0), 0) AS delivered_unknown_runs,
                       COALESCE((SELECT COUNT(*) FROM reservation_runs rr WHERE rr.att_id = r.att_id AND rr.delivered = 1 AND rr.usage_known = 1), 0) AS delivered_known_runs
                FROM reservations r
                WHERE (? = 0 OR r.created_at >= ?)
                """,
                (since_ms, since_ms),
            )
        )
        ratios: List[float] = []
        res_by_state = collections.Counter()
        delivered_known_runs_by_scope = collections.Counter()
        delivered_unknown_runs_by_scope = collections.Counter()
        top_over_reserved = []
        for r in res_rows:
            res_by_state[r["state"]] += 1
            delivered_known_runs_by_scope[r["scope"]] += r["delivered_known_runs"]
            delivered_unknown_runs_by_scope[r["scope"]] += r["delivered_unknown_runs"]
            if (
                r["state"] == "settled"
                and r["bad_rows"] == 0
                and r["delivered_unknown_runs"] == 0
                and r["known_actual"] > 0
                and r["reserved"] > 0
            ):
                ratio = r["reserved"] / r["known_actual"]
                ratios.append(ratio)
                top_over_reserved.append(
                    {
                        "at": ts_sh(r["created_at"]),
                        "scope": r["scope"],
                        "reserved": r["reserved"],
                        "known_actual": r["known_actual"],
                        "ratio": round(ratio, 2),
                    }
                )
        ratios.sort()
        top_over_reserved.sort(key=lambda x: x["ratio"], reverse=True)

        # 3. Wakes & attempts
        wakes_by_kind_state = {
            f"{r['kind']}:{r['state']}": r["c"]
            for r in cur.execute(
                "SELECT kind, state, COUNT(*) c FROM wakes WHERE (?=0 OR created_at>=?) GROUP BY kind, state",
                (since_ms, since_ms),
            )
        }
        wakes_end_reasons = {
            (r["end_reason"] or "none"): r["c"]
            for r in cur.execute(
                "SELECT end_reason, COUNT(*) c FROM wakes WHERE (?=0 OR created_at>=?) AND state IN ('abandoned','cancelled','deferred') GROUP BY end_reason ORDER BY c DESC LIMIT 12",
                (since_ms, since_ms),
            )
        }
        attempt_errors = {
            r["error_class"]: r["c"]
            for r in cur.execute(
                "SELECT error_class, COUNT(*) c FROM attempts WHERE (?=0 OR started_at>=?) AND error_class != '' GROUP BY error_class ORDER BY c DESC",
                (since_ms, since_ms),
            )
        }
        att_durs = sorted(
            [
                float(r["ended_at"] - r["started_at"])
                for r in cur.execute(
                    "SELECT started_at, ended_at FROM attempts WHERE (?=0 OR started_at>=?) AND state='succeeded' AND ended_at>=started_at",
                    (since_ms, since_ms),
                )
            ]
        )

        # 4. Messages, routing (module='02' 独立统计), silence
        msg_stats = dict(
            cur.execute(
                """
                SELECT
                  COUNT(*) AS total_chat_msgs,
                  SUM(CASE WHEN from_self=0 THEN 1 ELSE 0 END) AS incoming,
                  SUM(CASE WHEN from_self=1 THEN 1 ELSE 0 END) AS outgoing,
                  SUM(CASE WHEN from_self=0 AND chat LIKE 'qq:g:%' THEN 1 ELSE 0 END) AS group_in,
                  SUM(CASE WHEN from_self=0 AND chat LIKE 'qq:g:%' AND (at_me=1 OR reply_to_me=1 OR name_mention=1) THEN 1 ELSE 0 END) AS group_explicit
                FROM messages
                WHERE kind='chat' AND (?=0 OR received_at>=?)
                """,
                (since_ms, since_ms),
            ).fetchone()
        )
        route_decisions = {
            f"{r['outcome']}:{r['reason_code']}": r["c"]
            for r in cur.execute(
                "SELECT outcome, reason_code, COUNT(*) c FROM decisions WHERE module='02' AND (?=0 OR at>=?) GROUP BY outcome, reason_code ORDER BY c DESC LIMIT 12",
                (since_ms, since_ms),
            )
        }
        outbox_by_state = {
            f"{r['source']}:{r['state']}": r["c"]
            for r in cur.execute(
                "SELECT source, state, COUNT(*) c FROM outbox WHERE (?=0 OR published_at>=?) GROUP BY source, state",
                (since_ms, since_ms),
            )
        }
        silence_row = cur.execute(
            """
            SELECT
              COUNT(*) AS chat_wakes_ok,
              SUM(CASE WHEN NOT EXISTS (SELECT 1 FROM outbox o WHERE o.wak_id = w.wak_id) THEN 1 ELSE 0 END) AS explicit_silence
            FROM wakes w
            WHERE w.kind IN ('chat_private','chat_mention','chat_follow_up')
              AND w.state = 'succeeded'
              AND (?=0 OR w.created_at>=?)
            """,
            (since_ms, since_ms),
        ).fetchone()

        # 5. Tools & memory funnel
        tools_breakdown = {
            f"{r['tool']}:{r['status']}": r["c"]
            for r in cur.execute(
                "SELECT tool, status, COUNT(*) c FROM tool_calls WHERE (?=0 OR started_at>=?) GROUP BY tool, status ORDER BY c DESC",
                (since_ms, since_ms),
            )
        }
        mem_counts = {
            "memories_active": cur.execute("SELECT COUNT(*) FROM memories WHERE deleted=0").fetchone()[0],
            "memory_versions": cur.execute("SELECT COUNT(*) FROM memory_versions").fetchone()[0],
            "self_notes_total": cur.execute("SELECT COUNT(*) FROM self_notes").fetchone()[0],
            "episodes_total": cur.execute("SELECT COUNT(*) FROM episodes WHERE deleted=0").fetchone()[0],
            "mind_docs_total": cur.execute("SELECT COUNT(*) FROM mind_docs").fetchone()[0],
        }
        mem_access_outcomes = {
            f"{r['outcome']}:{r['reason_code']}": r["c"]
            for r in cur.execute(
                "SELECT outcome, reason_code, COUNT(*) c FROM memory_access WHERE (?=0 OR at>=?) GROUP BY outcome, reason_code ORDER BY c DESC LIMIT 12",
                (since_ms, since_ms),
            )
        }
        media_inj_row = cur.execute(
            """
            SELECT
              SUM(CASE WHEN item_ref LIKE 'inline:%' THEN 1 ELSE 0 END) AS preloaded_inline,
              SUM(CASE WHEN item_ref NOT LIKE 'inline:%' THEN 1 ELSE 0 END) AS tool_view_image
            FROM session_injections
            WHERE kind='tool_media' AND (?=0 OR at>=?)
            """,
            (since_ms, since_ms),
        ).fetchone()
        media_views = {
            "preloaded_inline": (media_inj_row["preloaded_inline"] or 0) if media_inj_row else 0,
            "tool_view_image": (media_inj_row["tool_view_image"] or 0) if media_inj_row else 0,
        }

        # 6. P2-b: 修正为真实 Job 名 (summarize, reflection, reflection_daily, mind_export) 并限制观测窗口
        p2b_jobs = {
            f"{r['kind']}:{r['state']}": r["c"]
            for r in cur.execute(
                "SELECT kind, state, COUNT(*) c FROM jobs WHERE kind IN ('summarize','reflection','reflection_daily','mind_export') AND (?=0 OR created_at>=?) GROUP BY kind, state",
                (since_ms, since_ms),
            )
        }
        top_job_errors = [
            {"kind": r["kind"], "err_code": (r["last_error"] or "").split("\n")[0][:48], "count": r["c"]}
            for r in cur.execute(
                "SELECT kind, last_error, COUNT(*) c FROM jobs WHERE state='failed' AND (?=0 OR created_at>=?) GROUP BY kind, last_error ORDER BY c DESC LIMIT 10",
                (since_ms, since_ms),
            )
        ]
        ref_runs = [
            {
                "day": r["business_day"],
                "trigger": r["trigger_kind"],
                "state": r["state"],
                "scale": r["scale"],
                "retries": r["retries"],
                "docs_pub": r["docs_pub"] or 0,
                "mems_pub": r["mems_pub"] or 0,
                "outcome": r["outcome_tag"] or "",
                "err": (r["error_text"] or "")[:48],
            }
            for r in cur.execute(
                """
                SELECT
                  rr.business_day, rr.trigger_kind, rr.state, rr.scale, rr.retries, rr.error_text,
                  (SELECT COUNT(*) FROM entity_publishes ep WHERE ep.bat_id = rr.bat_id AND ep.entity_type = 'mind_doc') AS docs_pub,
                  (SELECT COUNT(*) FROM entity_publishes ep WHERE ep.bat_id = rr.bat_id AND ep.entity_type = 'memory') AS mems_pub,
                  (SELECT d.outcome FROM decisions d WHERE d.module='08' AND d.subject_id = rr.run_id AND d.reason_code = 'REFLECT_OUTCOME' ORDER BY d.at DESC LIMIT 1) AS outcome_tag
                FROM reflection_runs rr
                WHERE (?=0 OR rr.cutoff_at>=?)
                ORDER BY rr.cutoff_at DESC LIMIT 7
                """,
                (since_ms, since_ms),
            )
        ]
        ref_egress = cur.execute(
            """
            SELECT COUNT(*) FROM outbox o
            JOIN reflection_runs r ON (
                (r.wak_id != '' AND o.wak_id = r.wak_id) OR
                (r.bat_id != '' AND o.bat_id = r.bat_id)
            )
            WHERE (?=0 OR r.cutoff_at>=?)
            """,
            (since_ms, since_ms),
        ).fetchone()[0]

        # 7. Alerts (窗口内) & decisions
        alerts_summary = [
            {"type": r["type"], "state": r["state"], "count": r["count"], "last": ts_sh(r["last_at"])}
            for r in cur.execute(
                "SELECT type, state, count, last_at FROM alerts WHERE (?=0 OR last_at>=?) ORDER BY last_at DESC LIMIT 12",
                (since_ms, since_ms),
            )
        ]
        decision_top_reasons = {
            f"{r['module']}:{r['reason_code']}": r["c"]
            for r in cur.execute(
                "SELECT module, reason_code, COUNT(*) c FROM decisions WHERE module != '02' AND (?=0 OR at>=?) GROUP BY module, reason_code ORDER BY c DESC LIMIT 15",
                (since_ms, since_ms),
            )
        }

        # 8. P3 baseline: 仅统计 active 群在清醒期(07:30-23:30)的非明确、非自身合格消息桶
        grp_hours: Dict[str, set] = collections.defaultdict(set)
        grp_awake_60m: Dict[str, set] = collections.defaultdict(set)
        grp_msgs: Dict[str, int] = collections.Counter()
        for r in cur.execute(
            """
            SELECT m.chat, m.received_at FROM messages m
            JOIN chats c ON c.chat = m.chat AND c.status = 'active'
            WHERE m.kind='chat' AND m.from_self=0 AND m.recalled_at=0
              AND m.chat LIKE 'qq:g:%'
              AND m.at_me=0 AND m.reply_to_me=0 AND m.name_mention=0
              AND (?=0 OR m.received_at>=?)
            """,
            (since_ms, since_ms),
        ):
            grp_msgs[r["chat"]] += 1
            dt = datetime.datetime.fromtimestamp(r["received_at"] / 1000, TZ_SH)
            h_key = dt.strftime("%Y-%m-%d %H")
            grp_hours[r["chat"]].add(h_key)
            mins = dt.hour * 60 + dt.minute
            if 7 * 60 + 30 <= mins < 23 * 60 + 30:
                grp_awake_60m[r["chat"]].add(h_key)

        p3_group_baseline = [
            {
                "chat_tail": ch[-4:],
                "non_explicit_msgs": grp_msgs[ch],
                "active_hours_all": len(grp_hours[ch]),
                "awake_hours_60m": len(grp_awake_60m[ch]),
            }
            for ch in sorted(grp_msgs, key=lambda k: grp_msgs[k], reverse=True)[:10]
        ]

        # 9. Stream logs
        stream_stats = scan_stream_logs(data_dir / "wakes", since_ms)

        failed_wakes = [
            {
                "at": ts_sh(r["created_at"]),
                "wak_id": r["wak_id"],
                "kind": r["kind"],
                "chat_tail": r["chat"][-4:] if r["chat"] else "",
                "state": r["state"],
                "end_reason": r["end_reason"],
                "attempts": r["attempts_counted"],
            }
            for r in cur.execute(
                "SELECT created_at, wak_id, kind, chat, state, end_reason, attempts_counted FROM wakes WHERE state IN ('abandoned','deferred') AND (?=0 OR created_at>=?) ORDER BY created_at DESC LIMIT 15",
                (since_ms, since_ms),
            )
        ]

        conn.close()

    l0 = {
        "meta": {
            "generated_at": now.strftime("%Y-%m-%d %H:%M:%S+08:00"),
            "window_days": days if days > 0 else "all",
            "schema_version": schema_ver,
            "chats_by_status": chats_by_status,
            "status_snapshot": status_snap,
        },
        "cost": {
            "by_scope": usage_by_scope,
            "by_model": usage_by_model,
            "reservation_states": dict(res_by_state),
            "reservation_ratio_clean": {
                "samples": len(ratios),
                "p50": pct(ratios, 0.50),
                "p95": pct(ratios, 0.95),
                "max": round(ratios[-1], 2) if ratios else None,
            },
            "delivered_known_runs": dict(delivered_known_runs_by_scope),
            "delivered_unknown_runs": dict(delivered_unknown_runs_by_scope),
        },
        "latency_and_503": {
            "attempt_ok_ms_p50": pct(att_durs, 0.50),
            "attempt_ok_ms_p95": pct(att_durs, 0.95),
            "attempt_errors": attempt_errors,
            "stream_files": stream_stats["files_scanned"],
            "logical_reqs": {
                "total": stream_stats["logical_requests"],
                "ok": stream_stats["logical_succeeded"],
                "failed": stream_stats["logical_failed"],
                "incomplete": stream_stats["logical_incomplete"],
            },
            "retried_503": {
                "total": stream_stats["retried_503_requests"],
                "recovered": stream_stats["retried_503_recovered"],
                "failed": stream_stats["retried_503_failed"],
            },
            "http_errors": stream_stats["http_errors_by_status"],
            "prohibited_blocks": stream_stats["prohibited_blocks"],
            "max_tokens_truncs": stream_stats["max_tokens_truncs"],
        },
        "chat_and_silence": {
            "messages": msg_stats,
            "route_02": route_decisions,
            "wakes": wakes_by_kind_state,
            "wake_end_reasons": wakes_end_reasons,
            "outbox": outbox_by_state,
            "chat_wakes_ok": silence_row["chat_wakes_ok"] or 0,
            "explicit_silence": silence_row["explicit_silence"] or 0,
        },
        "tools_and_memory": {
            "tool_calls": tools_breakdown,
            "media_views": media_views,
            "counts": mem_counts,
            "memory_access": mem_access_outcomes,
        },
        "p2b_reflect": {
            "jobs": p2b_jobs,
            "recent_runs": ref_runs,
            "zero_egress_violations": ref_egress,
        },
        "stability": {
            "alerts": alerts_summary[:8],
            "top_decision_reasons": decision_top_reasons,
        },
        "p3_baseline": {
            "active_groups_non_explicit": p3_group_baseline,
        },
    }

    l1 = {
        "meta": l0["meta"],
        "top_over_reserved": top_over_reserved[:15],
        "top_job_errors": top_job_errors,
        "recent_failed_wakes": failed_wakes,
        "recent_503_samples": stream_stats["recent_503_samples"],
        "all_alerts": alerts_summary,
    }
    return l0, l1


def render_l0_md(l0: Dict[str, Any]) -> str:
    m = l0["meta"]
    c = l0["cost"]
    l5 = l0["latency_and_503"]
    cs = l0["chat_and_silence"]
    tm = l0["tools_and_memory"]
    p2 = l0["p2b_reflect"]
    st = l0["stability"]
    p3 = l0["p3_baseline"]

    lines = [
        f"# A小姐 运行观测 L0 总览（窗口: {m['window_days']}d | Schema {m['schema_version']} | {m['generated_at']}）",
        "",
        f"- 通道/大脑：`{json.dumps(m['status_snapshot'], ensure_ascii=False)}`",
        f"- 会话分布：`{json.dumps(m['chats_by_status'], ensure_ascii=False)}`",
        "",
        "## 1. 成本与预留（已知实耗 vs 未知补差严格分列）",
        "| Scope | 真实请求 | Unknown补差行 | Input | CR | Output | KnownWeighted | UnknownPadding | Delivered Known/Unk Runs |",
        "| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |",
    ]
    for r in c["by_scope"]:
        sc = r["scope"]
        kr = c["delivered_known_runs"].get(sc, 0)
        ur = c["delivered_unknown_runs"].get(sc, 0)
        lines.append(
            f"| {sc} | {r['real_reqs']} | {r['unknown_rows']} | {r['input_tok']} | {r['cr_tok']} | {r['out_tok']} | {r['known_weighted']} | {r['unknown_padding']} | {kr}/{ur} |"
        )
    rr = c["reservation_ratio_clean"]
    lines += [
        f"- 干净预留倍数 (`reserved/known_actual`, n={rr['samples']}): p50={rr['p50']}x, p95={rr['p95']}x, max={rr['max']}x; 预留状态={c['reservation_states']}",
        f"- 按模型：`{json.dumps(c['by_model'], ensure_ascii=False)}`",
        "",
        "## 2. 延迟、503 与截断",
        f"- 成功尝试耗时(ms): p50={l5['attempt_ok_ms_p50']}, p95={l5['attempt_ok_ms_p95']}; 尝试错误={l5['attempt_errors']}",
        f"- 流日志(files={l5['stream_files']}): 逻辑请求={l5['logical_reqs']}; 503重试={l5['retried_503']}; HTTP错误={l5['http_errors']}; PROHIBITED={l5['prohibited_blocks']}; MAX_TOKENS={l5['max_tokens_truncs']}",
        "",
        "## 3. 对话、路由、沉默与工具/记忆",
        f"- 消息：{cs['messages']}；Outbox：{cs['outbox']}",
        f"- 路由(02)：{cs['route_02']}",
        f"- 唤醒：{cs['wakes']}；非成功原因：{cs['wake_end_reasons']}；聊天成功/明确沉默：{cs['chat_wakes_ok']}/{cs['explicit_silence']}",
        f"- 工具调用：{tm['tool_calls']}；看图拆解(预加载/工具)：{tm['media_views']}；实体存量：{tm['counts']}；记忆访问：{tm['memory_access']}",
        "",
        "## 4. P2-b 复盘与摘要",
        f"- Jobs：{p2['jobs']}；零外发违例：{p2['zero_egress_violations']}",
        f"- 近期复盘：`{json.dumps(p2['recent_runs'], ensure_ascii=False)}`",
        "",
        "## 5. 稳定性与 P3 群基线（清醒期 07:30-23:30）",
        f"- 近期告警：`{json.dumps(st['alerts'], ensure_ascii=False)}`",
        f"- 高频决策码(非02)：{st['top_decision_reasons']}",
        f"- 活跃群非明确消息小时桶：`{json.dumps(p3['active_groups_non_explicit'], ensure_ascii=False)}`",
        "",
    ]
    return "\n".join(lines)


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--data-dir", default="/data")
    ap.add_argument("--out-dir", default="/out")
    ap.add_argument("--days", type=int, default=7, help="观测窗口天数，0 表示全历史")
    args = ap.parse_args()

    out_dir = pathlib.Path(args.out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)

    l0, l1 = collect(pathlib.Path(args.data_dir), args.days)
    l0_md = render_l0_md(l0)
    l0_json = json.dumps(l0, ensure_ascii=False, indent=2)
    l1_json = json.dumps(l1, ensure_ascii=False, indent=2)

    (out_dir / "l0_summary.md").write_text(l0_md, encoding="utf-8")
    (out_dir / "l0_summary.json").write_text(l0_json, encoding="utf-8")
    (out_dir / "l1_anomalies.json").write_text(l1_json, encoding="utf-8")

    print(f"OK out={out_dir}")
    print(f"  l0_summary.md    : {len(l0_md)} chars (~{est_tokens(l0_md)} tokens)")
    print(f"  l0_summary.json  : {len(l0_json)} chars (~{est_tokens(l0_json)} tokens)")
    print(f"  l1_anomalies.json: {len(l1_json)} chars (~{est_tokens(l1_json)} tokens)")


if __name__ == "__main__":
    main()
