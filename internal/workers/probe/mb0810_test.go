package probe

// MB-08 / MB-10 回归（深挖报告 go-port-missed-behaviors-20261202）：
//   - MB-08：probe 重建 emby_media_streams 时漏写 is_default /
//     is_forced / is_external 三列。Python media_probe.replace_streams
//     的白名单 _PROBE_STREAM_COLS 不含这三列，探针行三列恒为 ORM
//     默认 False；Go 漏写则为 NULL，读面按 False/NULL 混杂。
//   - MB-10：probe 章节派生段 INSERT emby_media_segments 漏写
//     is_suppressed。Python derive 的 MediaSegment 不设该列、ORM
//     默认 False；proto 的 upsert 路径显式写 false，probe 应对齐。
//
// 本文件用记录型 fake pgx.Tx 钉住两处 INSERT 的列清单与参数。

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type mbExec struct {
	sql  string
	args []any
}

type mbFakeRows struct {
	rows [][]any
	pos  int
}

func (r *mbFakeRows) Close()                                       {}
func (r *mbFakeRows) Err() error                                   { return nil }
func (r *mbFakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *mbFakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *mbFakeRows) Next() bool {
	if r.pos < len(r.rows) {
		r.pos++
		return true
	}
	return false
}
func (r *mbFakeRows) Scan(dest ...any) error {
	row := r.rows[r.pos-1]
	for i, d := range dest {
		switch p := d.(type) {
		case *int64:
			*p = row[i].(int64)
		case *int:
			*p = row[i].(int)
		case *string:
			*p = row[i].(string)
		}
	}
	return nil
}
func (r *mbFakeRows) Values() ([]any, error) { return nil, nil }
func (r *mbFakeRows) RawValues() [][]byte    { return nil }
func (r *mbFakeRows) Conn() *pgx.Conn        { return nil }
func (r *mbFakeRows) TypeMap() *pgtype.Map   { return nil }

type mbFakeRow struct{ err error }

func (r *mbFakeRow) Scan(dest ...any) error { return r.err }

type mbFakeTx struct {
	execs   []mbExec
	queries map[string][][]any // 按 SQL 关键字匹配的预置行
}

func (f *mbFakeTx) Begin(ctx context.Context) (pgx.Tx, error) { return f, nil }
func (f *mbFakeTx) Commit(ctx context.Context) error          { return nil }
func (f *mbFakeTx) Rollback(ctx context.Context) error        { return nil }
func (f *mbFakeTx) CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error) {
	return 0, nil
}
func (f *mbFakeTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults { return nil }
func (f *mbFakeTx) LargeObjects() pgx.LargeObjects                               { return pgx.LargeObjects{} }
func (f *mbFakeTx) Prepare(ctx context.Context, name, sql string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (f *mbFakeTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.execs = append(f.execs, mbExec{sql: sql, args: args})
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}
func (f *mbFakeTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	for key, rows := range f.queries {
		if strings.Contains(sql, key) {
			return &mbFakeRows{rows: rows}, nil
		}
	}
	return &mbFakeRows{}, nil
}
func (f *mbFakeTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return &mbFakeRow{err: pgx.ErrNoRows}
}
func (f *mbFakeTx) Conn() *pgx.Conn { return nil }

func (f *mbFakeTx) findExec(substr string) *mbExec {
	for i := range f.execs {
		if strings.Contains(f.execs[i].sql, substr) {
			return &f.execs[i]
		}
	}
	return nil
}

// insertColArgs 把 INSERT 的列清单与 VALUES 按位置配对：$n 取
// args[n-1]，true/false/'字面量' 解析为对应 Go 值。
func insertColArgs(t *testing.T, e *mbExec) map[string]any {
	t.Helper()
	open := strings.Index(e.sql, "(")
	cls := strings.Index(e.sql, ")")
	if open < 0 || cls < 0 {
		t.Fatalf("INSERT 无列清单: %s", e.sql)
	}
	cols := strings.Split(e.sql[open+1:cls], ",")
	vi := strings.Index(strings.ToUpper(e.sql), "VALUES")
	if vi < 0 {
		t.Fatalf("INSERT 无 VALUES: %s", e.sql)
	}
	rest := e.sql[vi+len("VALUES"):]
	vo := strings.Index(rest, "(")
	vc := strings.Index(rest, ")")
	toks := strings.Split(rest[vo+1:vc], ",")
	if len(toks) != len(cols) {
		t.Fatalf("列数 %d 与 VALUES 数 %d 不符: %s", len(cols), len(toks), e.sql)
	}
	out := map[string]any{}
	for i, c := range cols {
		tok := strings.TrimSpace(toks[i])
		var v any
		switch {
		case strings.HasPrefix(tok, "$"):
			var n int
			if _, err := fmt.Sscanf(tok, "$%d", &n); err != nil || n < 1 || n > len(e.args) {
				t.Fatalf("占位 %s 无对应参数", tok)
			}
			v = e.args[n-1]
		case tok == "true":
			v = true
		case tok == "false":
			v = false
		case strings.HasPrefix(tok, "'"):
			v = strings.Trim(tok, "'")
		default:
			v = tok
		}
		out[strings.TrimSpace(c)] = v
	}
	return out
}

func TestMB08ReplaceStreamsWritesFalseFlags(t *testing.T) {
	tx := &mbFakeTx{}
	codec := "h264"
	streams := []StreamInfo{{
		StreamIndex: 0, StreamType: "Video", Codec: &codec, Language: "und",
		BitRate: 1000,
	}}
	if err := replaceStreamsTx(context.Background(), tx, 42, streams); err != nil {
		t.Fatalf("replaceStreamsTx: %v", err)
	}
	ins := tx.findExec("INSERT INTO emby_media_streams")
	if ins == nil {
		t.Fatalf("未见 INSERT INTO emby_media_streams，execs=%v", tx.execs)
	}
	vals := insertColArgs(t, ins)
	for _, col := range []string{"is_default", "is_forced", "is_external"} {
		v, ok := vals[col]
		if !ok {
			t.Fatalf("INSERT 缺列 %s（MB-08）: %s", col, ins.sql)
		}
		if b, isBool := v.(bool); !isBool || b {
			t.Fatalf("列 %s 应为 false（Python 探针行 ORM 默认），实得 %#v", col, v)
		}
	}
}

func TestMB10ChapterSegmentsWriteIsSuppressedFalse(t *testing.T) {
	tx := &mbFakeTx{}
	chapters := []Chapter{
		{Name: "Opening", StartTicks: 0},
		{Name: "Main", StartTicks: 500},
		{Name: "Ending Credits", StartTicks: 900},
	}
	if err := syncChapterSegmentsTx(context.Background(), tx, 42, chapters, 1000); err != nil {
		t.Fatalf("syncChapterSegmentsTx: %v", err)
	}
	ins := tx.findExec("INSERT INTO emby_media_segments")
	if ins == nil {
		t.Fatalf("未见 INSERT INTO emby_media_segments，execs=%v", tx.execs)
	}
	vals := insertColArgs(t, ins)
	v, ok := vals["is_suppressed"]
	if !ok {
		t.Fatalf("INSERT 缺列 is_suppressed（MB-10）: %s", ins.sql)
	}
	if b, isBool := v.(bool); !isBool || b {
		t.Fatalf("is_suppressed 应为 false（对齐 proto upsert 口径），实得 %#v", v)
	}
}
