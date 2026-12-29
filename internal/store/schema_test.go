package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// 迁移和模型是两份定义：逐个比对每个模型的字段和迁移后的列，不一致就失败。新增表时把模型加进这个列表。
var allModels = []any{
	&Decision{}, &Chat{}, &ChatAdmission{}, &SyncState{}, &Gap{}, &ChannelStateRow{}, &Person{}, &RawEvent{}, &RejectedRow{},
	&Message{}, &ForwardNode{}, &PendingRecall{}, &Outbox{}, &Alert{},
	&UsageRequest{}, &Reservation{}, &Settlement{}, &ProWindow{},
	&Wake{}, &Attempt{}, &Session{}, &ChatState{}, &Pause{}, &BrainState{}, &BrainRuntime{}, &BrainProviderState{}, &AttemptRun{}, &ReservationRun{}, &Batch{}, &OutboxDep{},
	&Manifest{}, &ManifestItem{}, &Injection{}, &NoticeAck{}, &HeldMessage{}, &AttemptRef{}, &FollowupState{}, &Job{}, &ToolCall{}, &RelationSnapshot{}, &Sample{}, &SampleMessage{}, &SampleSource{}, &SampleAlias{}, &SamplePoint{}, &SampleBaseline{}, &SampleMedia{}, &ReplayRun{}, &ReplayItem{}, &ReplayScore{}, &MediaProbe{}, &MediaSummary{}, &Sticker{}, &Media{}, &MediaRef{}, &FileRef{}, &ChatDigest{},
	&EntityHead{}, &BatchEntity{}, &BatchEntityOp{}, &EntityPublish{}, &MemoryVersion{}, &Memory{}, &SourceLink{}, &GrantRequest{}, &Grant{}, &MemoryVector{}, &MemoryAccess{}, &SelfNoteVersion{}, &SelfNote{},
	&EpisodeVersion{}, &Episode{}, &MindDocVersion{}, &MindDoc{}, &MindExportState{}, &PersonFamiliarityState{}, &PersonFamiliarityEvent{},
	&ReflectionRun{}, &DailyStat{},
	&AttemptExposure{}, &SessionExposure{}, &AttentionVersion{}, &AttentionState{}, &AttentionRuntime{}, &PlanVersion{}, &Plan{}, &PlanContactItem{}, &PlanDispatch{}, &PlanNotification{}, &AutonomyEvent{}, &ApprovalEvent{}, &Approval{}, &ApprovalAction{},
}

func TestModelsMatchSchema(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	if LatestVersion() != 23 {
		t.Fatalf("schema %d", LatestVersion())
	}
	if !db.w.Migrator().HasIndex(&MediaSummary{}, "media_summaries_last_used") {
		t.Fatal("missing media_summaries_last_used")
	}
	for _, idx := range []string{"stickers_updated", "stickers_last_used"} {
		if !db.w.Migrator().HasIndex(&Sticker{}, idx) {
			t.Fatal("missing", idx)
		}
	}
	for _, m := range allModels {
		want, err := columnsOf(m)
		if err != nil {
			t.Fatal(err)
		}
		cts, err := db.w.WithContext(ctx).Migrator().ColumnTypes(m)
		if err != nil {
			t.Fatalf("%T: %v", m, err)
		}
		var got []string
		for _, c := range cts {
			got = append(got, c.Name())
		}
		sort.Strings(want)
		sort.Strings(got)
		if strings.Join(want, ",") != strings.Join(got, ",") {
			t.Errorf("%T\n  模型：%v\n  表：  %v", m, want, got)
		}
	}
}

func TestUpgradeP3B17(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v16.db")
	w, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		t.Fatal(err)
	}
	if err := (&DB{wsql: w}).migrateTo(ctx, 16); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, "INSERT INTO approvals VALUES('a',1,'friend',1,2,'','','pending','','',0,0,0,0,0,1,1)"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	for range 2 {
		db, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if v, err := db.SchemaVersion(ctx); err != nil || v != LatestVersion() {
			t.Fatal(v, err)
		}
		if a, ok, err := Get[Approval](ctx, db, "apv_id='a'"); err != nil || !ok || a.TargetEpoch != 0 {
			t.Fatal(a, err)
		}
		if _, err := Count[AttemptExposure](ctx, db, "1=1"); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
}

func TestUpgradeAutonomy16(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v15.db")
	w, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := (&DB{wsql: w}).migrateTo(ctx, 15); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO chats(chat,type,status,status_at,first_seen_at) VALUES('qq:p:1','p','active',1,1)",
		"INSERT INTO sessions(ses_id,chat,model,system_hash,system_parts_json,state,opened_at) VALUES('s','qq:p:1','m','h','{}','active',1)",
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := (&DB{wsql: w}).migrateTo(ctx, 16); err != nil {
		t.Fatal(err)
	}
	var epoch, complete int
	if err := w.QueryRowContext(ctx, "SELECT chat_epoch, exposure_complete FROM chats JOIN sessions USING(chat) WHERE ses_id='s'").Scan(&epoch, &complete); err != nil || epoch != 1 || complete != 0 {
		t.Fatal(epoch, complete, err)
	}
	w.Close()
	for range 2 {
		db, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		c, ok, err := db.GetChat(ctx, "qq:p:1")
		if err != nil || !ok || c.ChatEpoch != 1 {
			t.Fatalf("chat %+v %v", c, err)
		}
		s, ok, err := Get[Session](ctx, db, "ses_id=?", "s")
		if err != nil || !ok || s.ExposureComplete {
			t.Fatalf("session %+v %v", s, err)
		}
		if v, err := db.SchemaVersion(ctx); err != nil || v != LatestVersion() {
			t.Fatalf("version %d %v", v, err)
		}
		db.Close()
	}
}

func TestUpgradeFileAssets18(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v17.db")
	w, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := (&DB{wsql: w}).migrateTo(ctx, 17); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, "INSERT INTO media VALUES('med_old','abc','image/png','.png',10,2,3,1,1)"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if m, ok, err := Get[Media](ctx, db, "med_id = ?", "med_old"); err != nil || !ok || m.Kind != "image" || m.OrigName != "" {
		t.Fatal(m, err)
	}
	row := FileRef{OwnerType: "forward_node", OwnerID: "m1:fn0#0", Chat: "qq:g:1", MsgSeq: 1, MedID: "med_old",
		Kind: "image", OrigName: "图.png", State: "saved", At: time.UnixMilli(1234)}
	if err := db.Write(ctx, func(tx *Tx) error { return Insert(ctx, tx, &row) }); err != nil {
		t.Fatal(err)
	}
	got, ok, err := Get[FileRef](ctx, db, "owner_type = ? AND owner_id = ?", row.OwnerType, row.OwnerID)
	if err != nil || !ok || !got.At.Equal(row.At) {
		t.Fatal(got, err)
	}
	got.At = row.At
	if got != row {
		t.Fatalf("got %+v want %+v", got, row)
	}
}

func TestUpgradeMemoryDisclosure19(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v18.db")
	w, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := (&DB{wsql: w}).migrateTo(ctx, 18); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO memory_versions(ver_id,mem_id,bat_id,op,category,evidence_kind,provider,source_chat,visibility,content,created_at)
		 VALUES('v','m','b','create','fact','self_report','qq:1','qq:p:1','private','old',1)`,
		`INSERT INTO memories(mem_id,ver_id,category,evidence_kind,provider,source_chat,visibility,content,created_at,updated_at)
		 SELECT mem_id,ver_id,category,evidence_kind,provider,source_chat,visibility,content,created_at,1 FROM memory_versions`,
	} {
		if _, err := w.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	w.Close()
	for range 2 {
		db, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := db.SchemaVersion(ctx); err != nil || n != LatestVersion() {
			t.Fatal(n, err)
		}
		m, ok, err := Get[Memory](ctx, db, "mem_id=?", "m")
		if err != nil || !ok || m.Content != "old" || m.DisclosureLevel != "" || m.SharedContent != "" || m.ApprovedByProvider {
			t.Fatal(m, err)
		}
		v, ok, err := Get[MemoryVersion](ctx, db, "ver_id=?", "v")
		if err != nil || !ok || v.Content != "old" || v.DisclosureLevel != "" || v.SharedContent != "" || v.ApprovedByProvider {
			t.Fatal(v, err)
		}
		db.Close()
	}
}

func TestUpgradeMemoryTier20(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v19.db")
	w, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := (&DB{wsql: w}).migrateTo(ctx, 19); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO memory_versions(ver_id,mem_id,bat_id,op,category,evidence_kind,provider,source_chat,visibility,content,created_at)
		 VALUES('v','m','b','create','fact','self_report','qq:1','qq:p:1','private','old',1)`,
		`INSERT INTO memories(mem_id,ver_id,category,evidence_kind,provider,source_chat,visibility,content,created_at,updated_at)
		 SELECT mem_id,ver_id,category,evidence_kind,provider,source_chat,visibility,content,created_at,1 FROM memory_versions`,
	} {
		if _, err := w.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	w.Close()
	for range 2 {
		db, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := db.SchemaVersion(ctx); err != nil || n != LatestVersion() {
			t.Fatal(n, err)
		}
		m, ok, err := Get[Memory](ctx, db, "mem_id=?", "m")
		if err != nil || !ok || m.Content != "old" || m.Tier != "permanent" || m.ExpiresAt != 0 {
			t.Fatal(m, err)
		}
		v, ok, err := Get[MemoryVersion](ctx, db, "ver_id=?", "v")
		if err != nil || !ok || v.Content != "old" || v.Tier != "permanent" || v.ExpiresAt != 0 {
			t.Fatal(v, err)
		}
		db.Close()
	}
}

func TestUpgradeFamiliarityEvolution21(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v20.db")
	w, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := (&DB{wsql: w}).migrateTo(ctx, 20); err != nil {
		t.Fatal(err)
	}
	w.Close()
	for i := range 2 {
		db, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := db.SchemaVersion(ctx); err != nil || n != LatestVersion() {
			t.Fatal(n, err)
		}
		if i == 0 {
			err = db.Write(ctx, func(tx *Tx) error {
				if err := Insert(ctx, tx, &PersonFamiliarityEvent{EvID: "e", Person: "qq:1", State: "published"}); err != nil {
					return err
				}
				return Insert(ctx, tx, &PersonFamiliarityState{Person: "qq:1", Level: "L2", UpdatedAt: time.UnixMilli(1234)})
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		if v, ok, err := Get[PersonFamiliarityState](ctx, db, "person=?", "qq:1"); err != nil || !ok || v.Level != "L2" || Ms(v.UpdatedAt) != 1234 {
			t.Fatal(v, err)
		}
		if n, err := Count[PersonFamiliarityEvent](ctx, db, "state='published'"); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		db.Close()
	}
}

func TestUpgradeStickers23(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "v22.db")
	conn, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		t.Fatal(err)
	}
	if err := (&DB{wsql: conn}).migrateTo(ctx, 22); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	conn.Close()
	for i := range 2 {
		db, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if version, err := db.SchemaVersion(ctx); err != nil || version != 23 {
			t.Fatal(version, err)
		}
		if i == 0 {
			err = db.Write(ctx, func(tx *Tx) error {
				return Insert(ctx, tx, &Sticker{ID: "stk_1", SHA256: "hash", Meaning: "笑",
					CreatedAt: time.UnixMilli(1001), UpdatedAt: time.UnixMilli(1002), LastUsedAt: time.UnixMilli(1003)})
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		row, ok, err := Get[Sticker](ctx, db, "stk_id=?", "stk_1")
		if err != nil || !ok || Ms(row.CreatedAt) != 1001 || Ms(row.UpdatedAt) != 1002 || Ms(row.LastUsedAt) != 1003 {
			t.Fatal(row, err)
		}
		db.Close()
	}
}
