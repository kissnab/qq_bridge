package store

import (
	"context"
	"time"
)

// UsageRequest 是一次模型请求的用量（00 §6.5）。
type UsageRequest struct {
	ID          int64     `gorm:"column:id;primaryKey;autoIncrement"`
	AttID       string    `gorm:"column:att_id"`
	RunNo       int       `gorm:"column:run_no"`
	MsgID       string    `gorm:"column:msg_id"`
	Model       string    `gorm:"column:model"`
	Scope       string    `gorm:"column:scope"`
	WindowKey   string    `gorm:"column:window_key"`
	Input       int64     `gorm:"column:input"`
	CacheWrite  int64     `gorm:"column:cache_write"`
	CacheRead   int64     `gorm:"column:cache_read"`
	Output      int64     `gorm:"column:output"`
	Weighted    int64     `gorm:"column:weighted"`
	SettledAt   time.Time `gorm:"column:settled_at;serializer:millis"`
	Provisional bool      `gorm:"column:provisional"`
	At          time.Time `gorm:"column:at;serializer:millis"`
}

func (UsageRequest) TableName() string { return "usage_requests" }

// Reservation 是一次尝试的预留（00 §6.4）。
type Reservation struct {
	ID        string    `gorm:"column:rsv_id;primaryKey"`
	AttID     string    `gorm:"column:att_id"`
	Scope     string    `gorm:"column:scope"`
	WindowKey string    `gorm:"column:window_key"`
	Total     int64     `gorm:"column:total"`
	Closing   int64     `gorm:"column:closing"`
	LastInput int64     `gorm:"column:last_input"`
	State     string    `gorm:"column:state"`
	CreatedAt time.Time `gorm:"column:created_at;serializer:millis"`
	OutCap    int64     `gorm:"column:out_cap"` // 这条预留之下每次请求的输出上限；0 表示用账本的配置（05 §6.5）
}

func (Reservation) TableName() string { return "reservations" }

// Settlement 是一次尝试的结算（00 §6.6）。
type Settlement struct {
	AttID     string    `gorm:"column:att_id;primaryKey"`
	Scope     string    `gorm:"column:scope"`
	WindowKey string    `gorm:"column:window_key"`
	Weighted  int64     `gorm:"column:weighted"`
	Unknown   bool      `gorm:"column:unknown"`
	At        time.Time `gorm:"column:at;serializer:millis"`
}

func (Settlement) TableName() string { return "settlements" }

// ProWindow 是一个 Pro 使用率窗口（00 §6.2）。Utilization 为 nil 表示没有使用率。
type ProWindow struct {
	Provider    string    `gorm:"column:provider;primaryKey"`
	Name        string    `gorm:"column:name;primaryKey"`
	Utilization *float64  `gorm:"column:utilization"`
	Status      string    `gorm:"column:status"`
	ObservedAt  time.Time `gorm:"column:observed_at;serializer:millis"`
	ResetsAt    time.Time `gorm:"column:resets_at;serializer:millis"`
	AttID       string    `gorm:"column:att_id"`
}

func (ProWindow) TableName() string { return "pro_windows" }

// ReservationRun 是正式账本内的运行段交付与用量完整标记。
type ReservationRun struct {
	AttID      string    `gorm:"column:att_id;primaryKey"`
	RunNo      int       `gorm:"column:run_no;primaryKey"`
	Delivered  bool      `gorm:"column:delivered"`
	UsageKnown bool      `gorm:"column:usage_known"`
	UpdatedAt  time.Time `gorm:"column:updated_at;serializer:millis"`
}

func (ReservationRun) TableName() string { return "reservation_runs" }

// InsertUsageRequest 写入一次请求；同一次尝试中 message.id 重复时不写入，返回 false。
func (t *Tx) InsertUsageRequest(ctx context.Context, u *UsageRequest) (bool, error) {
	return insertIgnore(t.q(ctx), u)
}

// UsageRequests 返回一次尝试的全部请求。
func (t *Tx) UsageRequests(ctx context.Context, att string) ([]UsageRequest, error) {
	return list[UsageRequest](t.q(ctx), "id", 0, "att_id = ?", att)
}

// SetUsageWeighted 校正一次请求的用量。
func (t *Tx) SetUsageWeighted(ctx context.Context, id int64, output, weighted int64, settledAt time.Time) error {
	_, err := updateWhere[UsageRequest](t.q(ctx), map[string]any{"output": output, "weighted": weighted, "provisional": false, "settled_at": Ms(settledAt)}, "id = ?", id)
	return err
}

// GetReservation 读取一次尝试的预留。
func (t *Tx) GetReservation(ctx context.Context, att string) (Reservation, bool, error) {
	return get[Reservation](t.q(ctx), "att_id = ?", att)
}

// InsertReservation 写入预留。
func (t *Tx) InsertReservation(ctx context.Context, r *Reservation) error { return insert(t.q(ctx), r) }

// UpdateReservation 更新预留的总额、收尾余量和最近一次输入。
func (t *Tx) UpdateReservation(ctx context.Context, att string, total, closing, lastInput int64) error {
	_, err := updateWhere[Reservation](t.q(ctx), map[string]any{"total": total, "closing": closing, "last_input": lastInput},
		"att_id = ? AND state = ?", att, "open")
	return err
}

// WindowUsed 返回某个窗口中已用的加权 token；scope 为空时统计所有范围（总上限）。
func (t *Tx) WindowUsed(ctx context.Context, windowKey, scope string) (int64, error) {
	var n *int64
	q := t.q(ctx).Model(&UsageRequest{}).Select("SUM(weighted)").Where("window_key = ?", windowKey)
	if scope != "" {
		q = q.Where("scope = ?", scope)
	}
	err := q.Scan(&n).Error
	if n == nil {
		return 0, err
	}
	return *n, err
}

// OpenReservations 返回某个窗口中仍在进行的预留；scope 为空时返回全部。
func (t *Tx) OpenReservations(ctx context.Context, windowKey, scope string) ([]Reservation, error) {
	if scope == "" {
		return list[Reservation](t.q(ctx), "", 0, "state = ? AND window_key = ?", "open", windowKey)
	}
	return list[Reservation](t.q(ctx), "", 0, "state = ? AND window_key = ? AND scope = ?", "open", windowKey, scope)
}

// AttemptUsed 返回一次尝试已用的加权 token。
func (t *Tx) AttemptUsed(ctx context.Context, att string) (int64, error) {
	var n *int64
	err := t.q(ctx).Model(&UsageRequest{}).Select("SUM(weighted)").Where("att_id = ?", att).Scan(&n).Error
	if n == nil {
		return 0, err
	}
	return *n, err
}

// Settle 结算一次尝试：写入结算，关闭预留。已结算时返回 false（00 §6.6：只结算一次）。
func (t *Tx) Settle(ctx context.Context, s *Settlement) (bool, error) {
	ok, err := insertIgnore(t.q(ctx), s)
	if err != nil || !ok {
		return ok, err
	}
	_, err = updateWhere[Reservation](t.q(ctx), map[string]any{"state": "settled"}, "att_id = ?", s.AttID)
	return true, err
}

// GetSettlement 读取一次尝试的结算。
func (db *DB) GetSettlement(ctx context.Context, att string) (Settlement, bool, error) {
	return get[Settlement](db.read(ctx), "att_id = ?", att)
}

// UpsertProWindow 保存一个 Pro 窗口。
func (t *Tx) UpsertProWindow(ctx context.Context, w ProWindow) error {
	if w.Provider == "" {
		w.Provider = "claude"
	}
	g := t.q(ctx)
	_, ok, err := get[ProWindow](g, "provider = ? AND name = ?", w.Provider, w.Name)
	if err != nil {
		return err
	}
	if !ok {
		return insert(g, &w)
	}
	set := map[string]any{"status": w.Status, "observed_at": ms(w.ObservedAt), "resets_at": ms(w.ResetsAt), "att_id": w.AttID}
	if w.Utilization != nil { // 没有使用率就不更新这个窗口的使用率，不当作 0（00 §6.2）
		set["utilization"] = *w.Utilization
	}
	_, err = updateWhere[ProWindow](g, set, "provider = ? AND name = ?", w.Provider, w.Name)
	return err
}

// ProWindows 返回所有 Pro 窗口。
func (db *DB) ProWindows(ctx context.Context) ([]ProWindow, error) {
	return list[ProWindow](db.read(ctx), "provider, name", 0, "")
}

// UpsertReservationRun 记录或刷新运行段的交付与用量状态。
func (t *Tx) UpsertReservationRun(ctx context.Context, rr ReservationRun) error {
	g := t.q(ctx)
	_, ok, err := get[ReservationRun](g, "att_id = ? AND run_no = ?", rr.AttID, rr.RunNo)
	if err != nil {
		return err
	}
	if !ok {
		return insert(g, &rr)
	}
	_, err = updateWhere[ReservationRun](g, map[string]any{"delivered": rr.Delivered, "usage_known": rr.UsageKnown, "updated_at": ms(rr.UpdatedAt)},
		"att_id = ? AND run_no = ?", rr.AttID, rr.RunNo)
	return err
}

// MarkReservationRunKnown 仅在运行段已存在且已交付时标记用量为已知。
func (t *Tx) MarkReservationRunKnown(ctx context.Context, attID string, runNo int, at time.Time) error {
	_, err := updateWhere[ReservationRun](t.q(ctx), map[string]any{"usage_known": true, "updated_at": ms(at)},
		"att_id = ? AND run_no = ? AND delivered = ?", attID, runNo, true)
	return err
}

// ReservationRuns 返回一次尝试的全部交付运行段记录。
func (t *Tx) ReservationRuns(ctx context.Context, attID string) ([]ReservationRun, error) {
	return list[ReservationRun](t.q(ctx), "run_no", 0, "att_id = ?", attID)
}

// WindowCharges 按尝试合并实耗和未结算预留，再按范围汇总。没有预留的实耗也计入。
func (t *Tx) WindowCharges(ctx context.Context, window string) (map[string]int64, error) {
	var rows []struct {
		Scope  string
		Charge int64
	}
	err := t.q(ctx).Raw(`
		WITH charges AS (
			SELECT scope, att_id, weighted AS used, 0 AS reserved
			FROM usage_requests WHERE window_key = ?
			UNION ALL
			SELECT scope, att_id, 0, total
			FROM reservations WHERE window_key = ? AND state = 'open'
		), attempts AS (
			SELECT scope, att_id, MAX(SUM(used), MAX(reserved)) AS charge
			FROM charges GROUP BY scope, att_id
		)
		SELECT scope, SUM(charge) AS charge FROM attempts GROUP BY scope`, window, window).Scan(&rows).Error
	out := make(map[string]int64, len(rows))
	for _, row := range rows {
		out[row.Scope] = row.Charge
	}
	return out, err
}
