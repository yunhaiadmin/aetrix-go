package scan

// L-051 回归：改名 guid 写回撞唯一键不得中止来源枚举。
//
// 生产实证（2026-12-02 03:02–03:53 UTC）：含 #53/#54/#57 的
// go-worker 在 6h 内报 15 条 ix_emby_items_guid 23505，覆盖剧集库
// 1–5 全部 15 个挂载来源，每条都是 "scan: 批次写入失败，中止本
// 来源枚举"；#53 的设防日志 0 次、5 轮 conflict_taken_over /
// conflict_skipped 均为 0——撞键根本没走 #53 设防的剧集父行
// InsertItem。
//
// 已定触发（全仓审计，见 PR 描述）：扫描事务内 emby_items 的
// guid 写点只有四处——ClaimGUID（ON CONFLICT DO NOTHING，不会
// 23505）、剧集父行 InsertItem（#53 已设防）、季行 InsertItem
// （同款设防）、改名分支的 guid UPDATE（processOne 先把
// item.GUID 改成新 guid，再由末尾 UpdateItemDiff 写回——
// 本处未设防）。改名分支先 GuidHeldByOther 查持有者、后 UPDATE，
// 两者之间是 TOCTOU 窗口：并发扫描事务在检查之后、UPDATE 之前
// 提交同 guid 行，UPDATE 即撞 23505（READ COMMITTED 下检查时
// 看不到尚未提交的行）。本波 5 轮 renamed_updated 合计 21,212，
// 改名量把窗口放大了 4 个数量级，潜伏的竞态于是连撞 15 次。
//
// 本测试用内存 fake tx 复现该交错：fake 的第一次
// GuidHeldByOther 在返回检查结果前 rendezvous——测试主 goroutine
// 此时把并发写入方的占位行提交进共享 fake 库，再放行；随后
// processOne 末尾的 UPDATE 撞上已提交的持有者行，
// 必须返回 nil（跳过本文件、记 rename_collision_skipped），
// 而不是把 23505 抛回 emitBatch 中止来源枚举。
//
// 局限：本机无真 Postgres，fake 只建模 READ COMMITTED 交错
// （检查时刻无持有者 → 并发提交 → UPDATE 见持有者撞键）；
// 不复现真库的锁等待/死锁等并发语义。

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// fakeL051DB 内存「库」：按 guid/id 存 Item，带互斥（两个
// goroutine 交错访问：processOne 所在 tx 与模拟并发提交方）。
type fakeL051DB struct {
	mu     sync.Mutex
	byGUID map[string]*Item
	byID   map[int64]*Item
	nextID int64
}

func newFakeL051DB() *fakeL051DB {
	return &fakeL051DB{byGUID: map[string]*Item{}, byID: map[int64]*Item{}, nextID: 1000}
}

func (db *fakeL051DB) put(it *Item) int64 {
	db.mu.Lock()
	defer db.mu.Unlock()
	// 存一份拷贝：真库里行状态只随 SQL 变，不随调用方原地改
	// 对象而变；不拷贝则 processOne 对 p.Item 的原地改动会
	// 直接漏进「已入库」状态，断言失真。
	cp := *it
	it = &cp
	if it.ID == 0 {
		db.nextID++
		it.ID = db.nextID
	} else if it.ID > db.nextID {
		db.nextID = it.ID
	}
	db.byGUID[it.GUID] = it
	db.byID[it.ID] = it
	return it.ID
}

func (db *fakeL051DB) guidHeldByOther(guid string, excludeID int64) *Item {
	db.mu.Lock()
	defer db.mu.Unlock()
	if it, ok := db.byGUID[guid]; ok && it.ID != excludeID {
		return it
	}
	return nil
}

func (db *fakeL051DB) byGUIDLookup(guid string) *Item {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.byGUID[guid]
}

func (db *fakeL051DB) byIDLookup(id int64) *Item {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.byID[id]
}

// insertFromArgs InsertItem 的 INSERT（args 与 itemColumns 同序）。
func (db *fakeL051DB) insertFromArgs(args []any) (int64, error) {
	guid := ""
	for i, c := range itemColumns {
		if c == "guid" {
			guid, _ = args[i].(string)
		}
	}
	if guid == "" {
		return 0, errors.New("fakeL051DB: INSERT 缺 guid")
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if _, ok := db.byGUID[guid]; ok {
		return 0, &pgconn.PgError{
			Code:           "23505",
			Message:        `duplicate key value violates unique constraint "ix_emby_items_guid"`,
			ConstraintName: "ix_emby_items_guid",
		}
	}
	db.nextID++
	it := &Item{ID: db.nextID}
	v := reflect.ValueOf(it).Elem()
	for i, fi := range itemFieldIdx {
		av := reflect.ValueOf(args[i])
		if av.IsValid() {
			v.Field(fi).Set(av)
		}
	}
	db.byGUID[guid] = it
	db.byID[it.ID] = it
	return it.ID, nil
}

var l051guidSetRe = regexp.MustCompile(`guid=\$(\d+)`)

// execUpdate UpdateItemDiff 的 UPDATE：SET 含 guid 时按持有者
// 判定撞键（23505），否则应用 guid 改动。
func (db *fakeL051DB) execUpdate(sql string, args []any) error {
	m := l051guidSetRe.FindStringSubmatch(sql)
	if m == nil {
		return nil
	}
	var k int
	if _, err := fmt.Sscanf(m[1], "%d", &k); err != nil {
		return fmt.Errorf("fakeL051DB: 解析 guid 占位失败: %s", m[1])
	}
	newGUID, _ := args[k-1].(string)
	targetID, _ := args[len(args)-1].(int64)
	db.mu.Lock()
	defer db.mu.Unlock()
	if holder, ok := db.byGUID[newGUID]; ok && holder.ID != targetID {
		return &pgconn.PgError{
			Code:           "23505",
			Message:        `duplicate key value violates unique constraint "ix_emby_items_guid"`,
			ConstraintName: "ix_emby_items_guid",
		}
	}
	if row, ok := db.byID[targetID]; ok {
		delete(db.byGUID, row.GUID)
		row.GUID = newGUID
		db.byGUID[newGUID] = row
	}
	return nil
}

// fakeL051Row 实现 pgx.Row：单 id（GuidHeldByOther）或整行。
type fakeL051Row struct {
	item *Item
	id   int64
	err  error
}

func (r *fakeL051Row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if r.item != nil {
		if len(dest) != 1+len(itemFieldIdx) {
			return fmt.Errorf("fakeL051Row: 整行 Scan 预期 %d 个 dest，实得 %d", 1+len(itemFieldIdx), len(dest))
		}
		*dest[0].(*int64) = r.item.ID
		v := reflect.ValueOf(r.item).Elem()
		for i, fi := range itemFieldIdx {
			reflect.ValueOf(dest[1+i]).Elem().Set(v.Field(fi))
		}
		return nil
	}
	if r.id == 0 {
		return pgx.ErrNoRows
	}
	if len(dest) != 1 {
		return fmt.Errorf("fakeL051Row: 单 id Scan 预期 1 个 dest，实得 %d", len(dest))
	}
	*dest[0].(*int64) = r.id
	return nil
}

// fakeL051Rows 空结果集（FindDuplicateSeries：本用例无重名剧）。
type fakeL051Rows struct{}

func (fakeL051Rows) Close()                        {}
func (fakeL051Rows) Err() error                    { return nil }
func (fakeL051Rows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (fakeL051Rows) FieldDescriptions() []pgconn.FieldDescription {
	return nil
}
func (fakeL051Rows) Next() bool             { return false }
func (fakeL051Rows) Scan(dest ...any) error { return errors.New("fakeL051Rows: 不应 Scan") }
func (fakeL051Rows) Values() ([]any, error) { return nil, errors.New("fakeL051Rows: 不应 Values") }
func (fakeL051Rows) RawValues() [][]byte    { return nil }
func (fakeL051Rows) Conn() *pgx.Conn        { return nil }
func (fakeL051Rows) TypeMap() *pgtype.Map   { return nil }

// fakeL051Tx 实现 pgx.Tx，写操作走共享内存 fakeL051DB。
//
// checked/released 是 rendezvous 通道：第一次 GuidHeldByOther
// （改名检查）执行时，先按检查时刻求值、再通知测试主 goroutine
// 模拟并发提交、等放行后才返回检查时刻的结果——即检查已执行、
// 提交发生在检查与 UPDATE 之间，与生产 READ COMMITTED 交错一致。
type fakeL051Tx struct {
	db             *fakeL051DB
	checked        chan struct{}
	released       chan struct{}
	guidCheckFired bool
}

func (tx *fakeL051Tx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "FROM emby_items") {
		return fakeL051Rows{}, nil
	}
	return nil, fmt.Errorf("fakeL051Tx.Query: 未预期的 SQL: %s", sql)
}

func (tx *fakeL051Tx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.HasPrefix(sql, "INSERT INTO emby_items"):
		id, err := tx.db.insertFromArgs(args)
		return &fakeL051Row{id: id, err: err}
	case strings.Contains(sql, "WHERE guid=$1 AND id <> $2"):
		guid, _ := args[0].(string)
		excludeID, _ := args[1].(int64)
		// 检查时刻求值（并发提交尚未发生），再 rendezvous。
		holder := tx.db.guidHeldByOther(guid, excludeID)
		if !tx.guidCheckFired {
			tx.guidCheckFired = true
			tx.checked <- struct{}{}
			select {
			case <-tx.released:
			case <-time.After(10 * time.Second):
			}
		}
		if holder == nil {
			return &fakeL051Row{}
		}
		return &fakeL051Row{id: holder.ID}
	case strings.Contains(sql, "WHERE guid=$1"):
		guid, _ := args[0].(string)
		if it := tx.db.byGUIDLookup(guid); it != nil {
			return &fakeL051Row{item: it}
		}
		return &fakeL051Row{}
	case strings.Contains(sql, "series_id=$1"):
		// LoadSeasonBySeriesNo：本用例季行从未预先存在。
		return &fakeL051Row{}
	case strings.Contains(sql, "WHERE id=$1"):
		id, _ := args[0].(int64)
		if it := tx.db.byIDLookup(id); it != nil {
			return &fakeL051Row{item: it}
		}
		return &fakeL051Row{}
	default:
		return &fakeL051Row{err: fmt.Errorf("fakeL051Tx.QueryRow: 未预期的 SQL: %s", sql)}
	}
}

func (tx *fakeL051Tx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(sql, "UPDATE emby_items SET ") {
		return pgconn.CommandTag{}, tx.db.execUpdate(sql, args)
	}
	// L-053 保存点：改名写回走 SAVEPOINT / ROLLBACK TO /
	// RELEASE。fake 不模拟事务中止，保存点是无操作成功。
	if strings.HasPrefix(sql, "SAVEPOINT ") || strings.HasPrefix(sql, "RELEASE SAVEPOINT ") ||
		strings.HasPrefix(sql, "ROLLBACK TO SAVEPOINT ") {
		return pgconn.CommandTag{}, nil
	}
	return pgconn.CommandTag{}, fmt.Errorf("fakeL051Tx.Exec: 未预期的 SQL: %s", sql)
}

func (tx *fakeL051Tx) Begin(ctx context.Context) (pgx.Tx, error) { return tx, nil }
func (tx *fakeL051Tx) Commit(ctx context.Context) error          { return nil }
func (tx *fakeL051Tx) Rollback(ctx context.Context) error        { return nil }
func (tx *fakeL051Tx) CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error) {
	return 0, errors.New("fakeL051Tx: 不支持 CopyFrom")
}
func (tx *fakeL051Tx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	return nil
}
func (tx *fakeL051Tx) LargeObjects() pgx.LargeObjects { return pgx.LargeObjects{} }
func (tx *fakeL051Tx) Prepare(ctx context.Context, name, sql string) (*pgconn.StatementDescription, error) {
	return nil, errors.New("fakeL051Tx: 不支持 Prepare")
}
func (tx *fakeL051Tx) Conn() *pgx.Conn { return nil }

func newL051Context() *ScanContext {
	return &ScanContext{
		Ctx:                context.Background(),
		Store:              &Store{},
		LibID:              2,
		Stats:              NewScanStats(),
		Cfg:                Config{},
		SeriesItems:        map[string]*Item{},
		SeasonItems:        map[string]*Item{},
		SeasonBySeries:     map[seasonKey]*Item{},
		NewSeriesIDs:       map[int64]bool{},
		seriesOrig:         map[int64]*Item{},
		SeriesTmdbSearched: map[string]bool{},
		NfoSeriesDetails:   map[string]map[string]any{},
	}
}

func TestL051RenameGUIDUpdateConflictSkips(t *testing.T) {
	db := newFakeL051DB()
	mountID := int64(4)
	oldPath := "mount://4/Old Show/Season 1/Old Show S01E01.mkv"
	newPath := "mount://4/New Show/Season 1/New Show S01E01.mkv"
	oldGUID := ItemGUID(oldPath)
	newGUID := ItemGUID(newPath)

	// 旧行：文件原路径对应的已入库行（改名识别已把它挂到新路径
	// pending 上，Renamed=true）。
	oldRow := &Item{
		ID: 500, GUID: oldGUID, LibraryID: 2, ItemType: "episode",
		Name: "Old Show", FilePath: &oldPath, ProbeStatus: strPtr("done"),
		EnrichStatus: strPtr(EnrichPending),
	}
	db.put(oldRow)

	sf := &ScanFile{
		Path: newPath, Name: "New Show S01E01.mkv",
		DirRel: "/New Show/Season 1", MountID: &mountID,
		Size: 1234, DriveFileID: "drive-l051",
	}
	seriesGUID := SeriesGUIDOf(sf)
	seasonGUID := ItemGUID(fmt.Sprintf("%s:S%02d", seriesGUID, 1))
	pending := &Pending{
		SF: sf, GUID: newGUID,
		Parsed:     Parsed{Name: "New Show", Season: intPtr(1), Episode: intPtr(1)},
		ItemType:   "episode",
		Item:       oldRow,
		Renamed:    true,
		SeriesGUID: seriesGUID,
		SeasonGUID: seasonGUID,
		SeriesName: "New Show",
	}

	ctx := newL051Context()
	tx := &fakeL051Tx{db: db, checked: make(chan struct{}, 1), released: make(chan struct{})}

	done := make(chan error, 1)
	go func() { done <- ctx.processOne(tx, pending) }()

	// 并发写入方：在改名检查与 UPDATE 之间为同一新路径提交占位行。
	select {
	case <-tx.checked:
		holder := &Item{
			GUID: newGUID, LibraryID: 2, ItemType: "episode",
			Name: "New Show", FilePath: &newPath, ProbeStatus: strPtr("done"),
		}
		db.put(holder)
		close(tx.released)
	case <-time.After(10 * time.Second):
		t.Fatal("processOne 未在限内走到改名检查")
	}

	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("processOne 未在限内返回")
	}
	if err != nil {
		t.Fatalf("改名 guid 写回撞唯一键应跳过本文件、不得中止枚举，实得错误: %v", err)
	}
	if got := ctx.Stats.Get("rename_collision_skipped"); got != 1 {
		t.Errorf("rename_collision_skipped = %d，应为 1", got)
	}
	// 旧行 guid 未被改动（跳过不损坏旧行）；持有者仍占新 guid；
	// 剧集父行与季行已照常建出（只跳过本集写回，不中止批处理）。
	if row := db.byIDLookup(500); row == nil || row.GUID != oldGUID {
		t.Errorf("旧行 guid 应保持 %s，实得 %+v", oldGUID, row)
	}
	if holder := db.byGUIDLookup(newGUID); holder == nil || holder.ID == 500 {
		t.Errorf("新 guid 应仍由并发先建行持有，实得 %+v", holder)
	}
	if series := db.byGUIDLookup(seriesGUID); series == nil || series.ItemType != "series" {
		t.Errorf("剧集父行应已建出（guid=%s），实得 %+v", seriesGUID, series)
	}
	if season := db.byGUIDLookup(seasonGUID); season == nil || season.ItemType != "season" {
		t.Errorf("季行应已建出（guid=%s），实得 %+v", seasonGUID, season)
	}
}
