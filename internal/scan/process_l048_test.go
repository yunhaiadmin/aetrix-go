package scan

// L-048 回归：两个并发扫描任务同时处理同一部新剧时，后到的
// processEpisode 在剧集父行 INSERT 上撞唯一键
// （ix_emby_items_guid，23505）不得中止本来源枚举；应照季行
// ensureSeasonRow 的口径，按 guid 重查复用并发先建的行。
//
// 本测试不用真库：fakeL048Tx 是内存 pgx.Tx，INSERT 按 guid 去重
// （第二份同 guid 插入返回 23505），LoadItemByGUID 按 guid 重查。
// 生产复现形态：2026-12-01 17:11–18:33 UTC，13 个剧集库来源
// 同报 "scan: 批次写入失败，中止本来源枚举" + 23505。

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// fakeL048DB 内存「库」：按 guid 存 Item，INSERT 同 guid 即撞键。
type fakeL048DB struct {
	rows   map[string]*Item
	nextID int64
}

func (db *fakeL048DB) insert(args []any) (int64, error) {
	guid := ""
	for i, c := range itemColumns {
		if c == "guid" {
			guid, _ = args[i].(string)
		}
	}
	if _, ok := db.rows[guid]; ok {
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
	db.rows[guid] = it
	return it.ID, nil
}

// fakeL048Row 实现 pgx.Row：INSERT 返回 id；SELECT 返回整行
// （按 scanOneItem 的 dest 顺序：id + itemFieldIdx 字段指针）。
type fakeL048Row struct {
	item *Item
	id   int64
	err  error
}

func (r *fakeL048Row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if r.item != nil {
		if len(dest) != 1+len(itemFieldIdx) {
			return fmt.Errorf("fakeL048Row: 整行 Scan 预期 %d 个 dest，实得 %d", 1+len(itemFieldIdx), len(dest))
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
		return fmt.Errorf("fakeL048Row: INSERT 预期 1 个 dest，实得 %d", len(dest))
	}
	*dest[0].(*int64) = r.id
	return nil
}

// fakeL048Rows 空结果集（FindDuplicateSeries：本用例无重名剧）。
type fakeL048Rows struct{}

func (fakeL048Rows) Close()                        {}
func (fakeL048Rows) Err() error                    { return nil }
func (fakeL048Rows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (fakeL048Rows) FieldDescriptions() []pgconn.FieldDescription {
	return nil
}
func (fakeL048Rows) Next() bool             { return false }
func (fakeL048Rows) Scan(dest ...any) error { return errors.New("fakeL048Rows: 不应 Scan") }
func (fakeL048Rows) Values() ([]any, error) { return nil, errors.New("fakeL048Rows: 不应 Values") }
func (fakeL048Rows) RawValues() [][]byte    { return nil }
func (fakeL048Rows) Conn() *pgx.Conn        { return nil }
func (fakeL048Rows) TypeMap() *pgtype.Map   { return nil }

// fakeL048Tx 实现 pgx.Tx，写操作走内存 fakeL048DB。
type fakeL048Tx struct{ db *fakeL048DB }

func (tx *fakeL048Tx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "FROM emby_items") {
		return fakeL048Rows{}, nil
	}
	return nil, fmt.Errorf("fakeL048Tx.Query: 未预期的 SQL: %s", sql)
}

func (tx *fakeL048Tx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.HasPrefix(sql, "INSERT INTO emby_items"):
		id, err := tx.db.insert(args)
		return &fakeL048Row{id: id, err: err}
	case strings.Contains(sql, "WHERE guid=$1"):
		guid, _ := args[0].(string)
		if it, ok := tx.db.rows[guid]; ok {
			return &fakeL048Row{item: it}
		}
		return &fakeL048Row{}
	case strings.Contains(sql, "series_id=$1"):
		// 本用例季行从未预先存在：LoadSeasonBySeriesNo 恒无行。
		return &fakeL048Row{}
	default:
		return &fakeL048Row{err: fmt.Errorf("fakeL048Tx.QueryRow: 未预期的 SQL: %s", sql)}
	}
}

func (tx *fakeL048Tx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (tx *fakeL048Tx) Begin(ctx context.Context) (pgx.Tx, error) { return tx, nil }
func (tx *fakeL048Tx) Commit(ctx context.Context) error          { return nil }
func (tx *fakeL048Tx) Rollback(ctx context.Context) error        { return nil }
func (tx *fakeL048Tx) CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error) {
	return 0, errors.New("fakeL048Tx: 不支持 CopyFrom")
}
func (tx *fakeL048Tx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	return nil
}
func (tx *fakeL048Tx) LargeObjects() pgx.LargeObjects { return pgx.LargeObjects{} }
func (tx *fakeL048Tx) Prepare(ctx context.Context, name, sql string) (*pgconn.StatementDescription, error) {
	return nil, errors.New("fakeL048Tx: 不支持 Prepare")
}
func (tx *fakeL048Tx) Conn() *pgx.Conn { return nil }

func newL048Context() *ScanContext {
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

func TestL048SeriesInsertConflictReuse(t *testing.T) {
	db := &fakeL048DB{rows: map[string]*Item{}, nextID: 100}
	tx := &fakeL048Tx{db: db}
	seriesGUID := "series-guid:l048-test-show"
	seasonGUID := "series-guid:l048-test-show:s1"

	pending := func(ep int) *Pending {
		return &Pending{
			SF:         &ScanFile{Path: "mount://1/Test Show/Season 1/Test Show S01E01.mkv"},
			Parsed:     Parsed{Name: "Test Show", Season: intPtr(1), Episode: &ep},
			SeriesGUID: seriesGUID,
			SeasonGUID: seasonGUID,
			SeriesName: "Test Show",
		}
	}

	// 两路独立 ScanContext = 两个并发扫描任务，各处理同一新剧的一集。
	ctx1 := newL048Context()
	ctx2 := newL048Context()

	season1, err := ctx1.processEpisode(tx, pending(1), &Item{})
	if err != nil {
		t.Fatalf("第一路 processEpisode 失败: %v", err)
	}
	if season1 == nil {
		t.Fatal("第一路未返回季行")
	}
	season2, err := ctx2.processEpisode(tx, pending(2), &Item{})
	if err != nil {
		t.Fatalf("第二路 processEpisode 撞唯一键未复用（L-048）: %v", err)
	}
	if season2 == nil {
		t.Fatal("第二路未返回季行")
	}
	if season1.ID != season2.ID {
		t.Errorf("两路季行 ID 不一致: %d vs %d（应复用同一季行）", season1.ID, season2.ID)
	}
	s1 := ctx1.SeriesItems[seriesGUID]
	s2 := ctx2.SeriesItems[seriesGUID]
	if s1 == nil || s2 == nil {
		t.Fatal("某一路上 SeriesItems 未缓存剧集父行")
	}
	if s1.ID != s2.ID {
		t.Errorf("两路剧集父行 ID 不一致: %d vs %d（应复用并发先建的行）", s1.ID, s2.ID)
	}
	if ctx2.NewSeriesIDs[s2.ID] {
		t.Errorf("复用的剧集行（id=%d）不应记为新行", s2.ID)
	}
}
