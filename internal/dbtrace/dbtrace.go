// Package dbtrace 是慢查询日志（工程攻坚批 12b）：pgx QueryTracer
// 挂到各角色连接池，超过阈值的查询打一条结构化 Warn，并维护进程内
// 计数（总查询/慢查询/错误）供 /api/admin/metrics 暴露。
//
// 口径：
//   - 阈值 env SLOW_QUERY_MS（毫秒，缺省 1000；0 或负数=关；
//     非法回落缺省），进程启动时读一次；
//   - 日志只记脱敏 SQL（单引号字面量替换为 '?'、空白归一、
//     截断 500 字）、耗时与错误类型；**永不记参数值**（参数里
//     可能有令牌/密码）；
//   - tracer 本体零业务影响：不改查询、不吞错误，计数走原子量。
package dbtrace

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/reqstats"
)

// ThresholdFromEnv 读 SLOW_QUERY_MS：缺省 1 秒，0/负数关闭，
// 非法回落缺省。
func ThresholdFromEnv() time.Duration {
	v := strings.TrimSpace(os.Getenv("SLOW_QUERY_MS"))
	if v == "" {
		return time.Second
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return time.Second
	}
	if n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Millisecond
}

// ScrubSQL 脱敏 SQL 文本供日志：单引号字面量（含 ” 转义）替换
// 为 '?'，空白归一为单空格，截断 500 字。占位符 $n 保留。
func ScrubSQL(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	inQuote := false
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if inQuote {
			if c == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					i++ // '' 转义，仍在字面量内
					continue
				}
				inQuote = false
				b.WriteByte('\'')
			}
			continue
		}
		if c == '\'' {
			inQuote = true
			b.WriteString("'?'")
			continue
		}
		b.WriteByte(c)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if r := []rune(out); len(r) > 500 {
		out = string(r[:500]) + "…"
	}
	return out
}

// Stats 是 tracer 的进程内计数快照。
type Stats struct {
	Queries int64
	Slow    int64
	Errors  int64
}

type ctxKey struct{}

type querySpan struct {
	start time.Time
	sql   string
}

// Tracer 实现 pgx.QueryTracer。
type Tracer struct {
	log       *slog.Logger
	threshold time.Duration
	queries   atomic.Int64
	slow      atomic.Int64
	errors    atomic.Int64
}

// New 建 tracer；threshold<=0 时不打慢查询日志（计数照常）。
func New(log *slog.Logger, threshold time.Duration) *Tracer {
	if log == nil {
		log = slog.Default()
	}
	return &Tracer{log: log, threshold: threshold}
}

// FromEnv 按 SLOW_QUERY_MS 建 tracer（各角色 main 装配用）。
func FromEnv(log *slog.Logger) *Tracer {
	return New(log, ThresholdFromEnv())
}

func (t *Tracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, ctxKey{}, querySpan{start: time.Now(), sql: data.SQL})
}

func (t *Tracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	span, ok := ctx.Value(ctxKey{}).(querySpan)
	if !ok {
		return
	}
	t.queries.Add(1)
	if data.Err != nil {
		t.errors.Add(1)
	}
	dur := time.Since(span.start)
	// 请求级往返计数（FYMS 借鉴②）：ctx 带 reqstats 计数器时
	// 累加（AccessLog 注入）；后台任务无计数器空转。只记次数
	// 与耗时，不记 SQL/参数。
	reqstats.AddDB(ctx, dur)
	if t.threshold <= 0 || dur < t.threshold {
		return
	}
	t.slow.Add(1)
	args := []any{
		"duration_ms", dur.Milliseconds(),
		"sql", ScrubSQL(span.sql),
		"rows_affected", data.CommandTag.RowsAffected(),
	}
	if data.Err != nil {
		args = append(args, "error_type", errorType(data.Err))
	}
	t.log.Warn("慢查询", args...)
}

// Stats 返回计数快照。
func (t *Tracer) Stats() Stats {
	return Stats{
		Queries: t.queries.Load(),
		Slow:    t.slow.Load(),
		Errors:  t.errors.Load(),
	}
}

func errorType(err error) string {
	// 只记类型不记原文：pg 错误原文可能内嵌参数值（如唯一键冲突
	// 的 Key (email)=(...) 明细）。
	return fmt.Sprintf("%T", err)
}
