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
