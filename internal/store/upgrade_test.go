package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// 评审 M-01：旧版本的数据库能升级到当前版本，旧数据按新模型读得出来，新列取默认值。
// 新增迁移时，在这里补一行“旧版本写入、新版本读出”的数据，覆盖新列的默认值。
func TestUpgradeFromOldVersion(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	w, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		t.Fatal(err)
	}
	old := &DB{wsql: w}
	if err := old.migrateTo(ctx, 5); err != nil { // 0005：工具网关、关系网、文转图、回放之前
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for _, q := range []string{
		`INSERT INTO outbox(out_id, source, chat, kind, text, state, published_at, expires_at) VALUES('out_old','reply','qq:p:1','long','长文','sent',` + itoa(now) + `,` + itoa(now) + `)`,
		`INSERT INTO attempt_refs(att_id, msg_seq) VALUES('att_old', 7)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	w.Close()
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if v, err := db.SchemaVersion(ctx); err != nil || v != LatestVersion() {
		t.Fatalf("version %d %v", v, err)
	}
	o, err := db.GetOutbox(ctx, "out_old")
	if err != nil || o.LongMode != "" || o.LongTitle != "" || o.MediaIDs != "" || o.CandidateMsgSeq != 0 || o.Kind != "long" {
		t.Fatalf("%+v %v", o, err)
	}
	r, ok, err := Get[AttemptRef](ctx, db, "att_id = ?", "att_old")
	if err != nil || !ok || r.TcID != "" || r.MsgSeq != 7 {
		t.Fatalf("%+v %v", r, err)
	}
	// 新表可以正常写入
	if err := db.Write(ctx, func(tx *Tx) error {
		return Insert(ctx, tx, &RelationSnapshot{ID: core.NewID("ver"), Kind: "person", Key: "qq:1", Path: "p", Hash: "h", Content: "c", Parsed: "{}", FirstSeenAt: time.Now()})
	}); err != nil {
		t.Fatal(err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// TestUpgradeToMultiBrain 验证 0012 -> 0013 迁移：旧脑状态归位与开放预留回填规则。
func TestUpgradeToMultiBrain(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// 场景 A：旧库含私有 limited（无窗口）、明确 spawn_failed、有 result_json 且 provisional=0、旧回放有暂记用量、无持久证据旧回放
	path := filepath.Join(t.TempDir(), "v12.db")
	w, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		t.Fatal(err)
	}
	old := &DB{wsql: w}
	if err := old.migrateTo(ctx, 12); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO brain_state(id, state, ver, since, reason, retry_at, probe_att, check_att, probe_backoff_ms)
		 VALUES(1, 'limited', 3, ` + itoa(now) + `, 'rate_limited', ` + itoa(now+60000) + `, '', '', 1800000)`,
		// 1) Attempt.Delivery=intended 但 run=0 明确 spawn_failed -> 不回填 delivered
		`INSERT INTO reservations(rsv_id, att_id, scope, window_key, total, closing, last_input, state, created_at)
		 VALUES('rsv_spawn', 'att_spawn', 'private', '2026-11-29', 1000, 500, 100, 'open', ` + itoa(now) + `)`,
		`INSERT INTO attempts(att_id, wak_id, seq, range_from_seq, range_to_seq, state, delivery, started_at)
		 VALUES('att_spawn', 'wak_1', 1, 0, 1, 'running', 'intended', ` + itoa(now) + `)`,
		`INSERT INTO attempt_runs(att_id, run_no, kind, started_at, error_class, local_stop)
		 VALUES('att_spawn', 0, 'main', ` + itoa(now) + `, 'spawn_failed', 'spawn: err')`,
		// 2) r0 已交付，r1 明确 spawn_failed -> r0 保留 delivered=1, usage_known=0；r1 不生成 delivered=1
		`INSERT INTO reservations(rsv_id, att_id, scope, window_key, total, closing, last_input, state, created_at)
		 VALUES('rsv_mix', 'att_mix', 'private', '2026-11-29', 1000, 500, 100, 'open', ` + itoa(now) + `)`,
		`INSERT INTO attempt_runs(att_id, run_no, kind, started_at, result_json)
		 VALUES('att_mix', 0, 'main', ` + itoa(now) + `, '{"subtype":"success"}')`,
		`INSERT INTO usage_requests(att_id, run_no, msg_id, model, scope, window_key, input, cache_write, cache_read, output, weighted, provisional, at)
		 VALUES('att_mix', 0, 'm1', 'claude', 'private', '2026-11-29', 10, 0, 0, 0, 10, 0, ` + itoa(now) + `)`,
		`INSERT INTO attempt_runs(att_id, run_no, kind, started_at, error_class, local_stop)
		 VALUES('att_mix', 1, 'format_fix', ` + itoa(now) + `, 'spawn_failed', 'spawn: err')`,
		// 3) 旧回放已有暂记 usage_requests，无 attempts/attempt_runs -> 补入 reservation_runs(delivered=1, usage_known=0)
		`INSERT INTO reservations(rsv_id, att_id, scope, window_key, total, closing, last_input, state, created_at)
		 VALUES('rsv_rpl_u', 'att_rpl_u', 'replay', '2026-11-29', 1000, 500, 100, 'open', ` + itoa(now) + `)`,
		`INSERT INTO usage_requests(att_id, run_no, msg_id, model, scope, window_key, input, cache_write, cache_read, output, weighted, provisional, at)
		 VALUES('att_rpl_u', 0, 'm1', 'claude', 'replay', '2026-11-29', 10, 0, 0, 4000, 20010, 1, ` + itoa(now) + `)`,
		// 4) 完全缺少持久证据的旧回放开放预留 -> 沿用旧版保守规则(delivered=1, usage_known=0)
		`INSERT INTO reservations(rsv_id, att_id, scope, window_key, total, closing, last_input, state, created_at)
		 VALUES('rsv_rpl_empty', 'att_rpl_empty', 'replay', '2026-11-29', 1000, 500, 100, 'open', ` + itoa(now) + `)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	w.Close()

	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// brain_state 归零为 healthy，Claude limited 迁入 brain_provider_states
	bs, ok, _ := Get[BrainState](ctx, db, "id = 1")
	ps, pok, _ := Get[BrainProviderState](ctx, db, "provider = ?", "claude")
	if !ok || bs.State != "healthy" || !pok || ps.State != "limited" || ps.Backoff != 1800000 {
		t.Fatalf("states bs=%+v ps=%+v", bs, ps)
	}
	// spawn_failed 无 reservation_runs
	if n, _ := Count[ReservationRun](ctx, db, "att_id = ?", "att_spawn"); n != 0 {
		t.Fatalf("att_spawn should have 0 reservation_runs, got %d", n)
	}
	// att_mix 只有 r0 且 usage_known=false
	mixRuns, _ := List[ReservationRun](ctx, db, "run_no", 0, "att_id = ?", "att_mix")
	if len(mixRuns) != 1 || mixRuns[0].RunNo != 0 || !mixRuns[0].Delivered || mixRuns[0].UsageKnown {
		t.Fatalf("att_mix runs: %+v", mixRuns)
	}
	// att_rpl_u 和 att_rpl_empty 都有保守 reservation_runs
	for _, id := range []string{"att_rpl_u", "att_rpl_empty"} {
		rr, ok, _ := Get[ReservationRun](ctx, db, "att_id = ? AND run_no = 0", id)
		if !ok || !rr.Delivered || rr.UsageKnown {
			t.Fatalf("%s: %+v ok=%v", id, rr, ok)
		}
	}

	// 场景 B：共享 gateway_down 留在 brain_state
	path2 := filepath.Join(t.TempDir(), "v12_gw.db")
	w2, _ := sql.Open("sqlite", dsn(path2, true))
	old2 := &DB{wsql: w2}
	_ = old2.migrateTo(ctx, 12)
	_, _ = w2.ExecContext(ctx, `INSERT INTO brain_state(id, state, ver, since, reason) VALUES(1, 'gateway_down', 2, `+itoa(now)+`, 'mcp_unavailable')`)
	w2.Close()
	db2, err := Open(ctx, path2)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	bs2, _, _ := Get[BrainState](ctx, db2, "id = 1")
	ps2, _, _ := Get[BrainProviderState](ctx, db2, "provider = ?", "claude")
	if bs2.State != "gateway_down" || ps2.State != "healthy" {
		t.Fatalf("gateway_down bs=%+v ps=%+v", bs2, ps2)
	}
}

func TestUpgrade0014UnverifiedBackfill(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "v14.db")
	w, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		t.Fatal(err)
	}
	old := &DB{wsql: w}
	if err = old.migrateTo(ctx, 14); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO usage_requests(att_id,run_no,msg_id,model,scope,window_key,input,cache_write,cache_read,output,weighted,provisional,at)
		VALUES('legacy',1,'msg','model','private','old',2,3,4,5,0,0,10)`,
		`INSERT INTO messages(chat,platform_msg_id,sender,origin,segments_json,text,platform_time,received_at) VALUES
		('qq:g:1','p','qq:1','realtime','[]','SECRET',1,1),
		('qq:g:1','q','qq:1','realtime','[]','正常',2,2),
		('qq:g:1','r','qq:1','realtime','[{"type":"long"}]','旧长文',3,3)`,
		`INSERT INTO context_manifests(manifest_id,att_id,ses_id,chat,mode,delivery,est_tokens,system_hash,created_at)
		VALUES('cm','a','s','qq:g:1','new','succeeded',0,'',1)`,
		`INSERT INTO context_items(manifest_id,idx,section,item_kind,item_key,item_ref,outcome) VALUES
		('cm',1,'history','backfill','1','m1','included'),
		('cm',2,'new_messages','msg','2','m2','included'),
		('cm',3,'earlier','msg','3','m3','included')`,
	} {
		if _, err = w.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	in, out, err := UsageTotals(ctx, db, time.UnixMilli(10), time.UnixMilli(11))
	if err != nil || in != 9 || out != 5 {
		t.Fatal("旧用量应按原请求时间统计", in, out, err)
	}
	rows, err := EpisodeSources(ctx, db, "s")
	if err != nil || len(rows) != 1 || rows[0].Body != "正常" {
		t.Fatal(rows, err)
	}
}
