package readapi

// C0 观测：普通分支分段日志的 shape 键（形态直测）与 projection-c
// 分段行口径（C2 读分支用；C0 只定义口径、不建读分支）。
//
// shape 只记形态维度（类型集/排序键/方向/Recursive/ParentId 有无/
// 各过滤维度的有无），不记用户身份、不记具体参数值、不记 ParentId
// 本身。projection-c 行与普通分支共用 "items segments" 消息，
// 只含 total_ms 与页行数（投影读法无候选/去重两段）。

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// C 形态的两种请求拼写必须落到同一 shape：显式 Movie,Series（含
// 顺序调换）与缺省拼写（无 Recursive、无显式类型，默认 movie/series）。
func TestItemsShapeCSpellings(t *testing.T) {
	explicit := itemsShape(itemsShapeInput{
		explicitTypes: true, mappedTypes: []string{"movie", "series"},
		recursive: true, sortBy: []string{"SortName"},
	})
	reversed := itemsShape(itemsShapeInput{
		explicitTypes: true, mappedTypes: []string{"series", "movie"},
		recursive: true, sortBy: []string{"SortName"},
	})
	def := itemsShape(itemsShapeInput{
		sortBy: []string{"SortName"},
	})
	wantExplicit := "types=movie,series;sort=sortname;dir=asc;recursive=true;parent=none;facet=false;userfilter=false;ids=false;provider=false;exclude=false;scoped=false;dynamic=false"
	wantDefault := "types=movie,series;sort=sortname;dir=asc;recursive=false;parent=none;facet=false;userfilter=false;ids=false;provider=false;exclude=false;scoped=false;dynamic=false"
	if explicit != wantExplicit {
		t.Errorf("显式 C 拼写 shape = %q, want %q", explicit, wantExplicit)
	}
	if reversed != wantExplicit {
		t.Errorf("顺序调换的显式 C 拼写 shape = %q, want %q", reversed, wantExplicit)
	}
	if def != wantDefault {
		t.Errorf("缺省 C 拼写 shape = %q, want %q", def, wantDefault)
	}
}

func TestItemsShapeDimensions(t *testing.T) {
	base := itemsShapeInput{sortBy: []string{"SortName"}}
	cases := []struct {
		name string
		in   itemsShapeInput
		want string
	}{
		{
			"单类型剧集递归",
			itemsShapeInput{explicitTypes: true, mappedTypes: []string{"episode"}, recursive: true, sortBy: []string{"SortName"}},
			"types=episode;sort=sortname;dir=asc;recursive=true;parent=none;facet=false;userfilter=false;ids=false;provider=false;exclude=false;scoped=false;dynamic=false",
		},
		{
			"递归无显式类型即全类型",
			itemsShapeInput{recursive: true, sortBy: []string{"SortName"}},
			"types=all;sort=sortname;dir=asc;recursive=true;parent=none;facet=false;userfilter=false;ids=false;provider=false;exclude=false;scoped=false;dynamic=false",
		},
		{
			"DatePlayed 降序",
			itemsShapeInput{sortBy: []string{"DatePlayed"}, desc: true},
			"types=movie,series;sort=dateplayed;dir=desc;recursive=false;parent=none;facet=false;userfilter=false;ids=false;provider=false;exclude=false;scoped=false;dynamic=false",
		},
		{
			"多排序键保持原序小写化",
			itemsShapeInput{sortBy: []string{"SortName", "DateCreated"}},
			"types=movie,series;sort=sortname,datecreated;dir=asc;recursive=false;parent=none;facet=false;userfilter=false;ids=false;provider=false;exclude=false;scoped=false;dynamic=false",
		},
		{
			"空排序键回落 SortName",
			itemsShapeInput{sortBy: []string{""}},
			"types=movie,series;sort=sortname;dir=asc;recursive=false;parent=none;facet=false;userfilter=false;ids=false;provider=false;exclude=false;scoped=false;dynamic=false",
		},
		{
			"单库 ParentId",
			itemsShapeInput{hasParent: true, projLib: true, sortBy: []string{"SortName"}},
			"types=movie,series;sort=sortname;dir=asc;recursive=false;parent=library;facet=false;userfilter=false;ids=false;provider=false;exclude=false;scoped=false;dynamic=false",
		},
		{
			"非库 ParentId 只记 other 不记值",
			itemsShapeInput{hasParent: true, sortBy: []string{"SortName"}},
			"types=movie,series;sort=sortname;dir=asc;recursive=false;parent=other;facet=false;userfilter=false;ids=false;provider=false;exclude=false;scoped=false;dynamic=false",
		},
		{
			"各过滤维度有无只记布尔",
			itemsShapeInput{sortBy: []string{"SortName"}, facet: true, userFilter: true, hasIDs: true, provider: true, exclude: true, scoped: true, dynamic: true},
			"types=movie,series;sort=sortname;dir=asc;recursive=false;parent=none;facet=true;userfilter=true;ids=true;provider=true;exclude=true;scoped=true;dynamic=true",
		},
	}
	_ = base
	for _, c := range cases {
		if got := itemsShape(c.in); got != c.want {
			t.Errorf("%s: shape = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestLogItemsSegmentsIncludesShape(t *testing.T) {
	var buf bytes.Buffer
	s := failTestServer(&buf)
	s.logItemsSegments(context.Background(), itemsSegments{
		Branch: "ordinary", CandidateMs: 10, CandidateRows: 100,
		DedupMs: 5, DedupIn: 100, DedupOut: 90,
		PageMs: 20, PageRows: 50, TotalMs: 40,
		Shape: "types=movie,series;sort=sortname;dir=asc;recursive=true;parent=none;facet=false;userfilter=false;ids=false;provider=false;exclude=false;scoped=false;dynamic=false",
	})
	out := buf.String()
	for _, want := range []string{
		`"msg":"items segments"`,
		`"branch":"ordinary"`,
		`"shape":"types=movie,series;sort=sortname;dir=asc;recursive=true;parent=none;facet=false;userfilter=false;ids=false;provider=false;exclude=false;scoped=false;dynamic=false"`,
		`"candidate_ms":10`, `"total_ms":40`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("分段日志缺 %s，日志：%s", want, out)
		}
	}
}

// projection-c 分段行契约（C2 读分支将按此口径调用）：
// branch=projection-c、total_ms、page_rows 三字段在位；
// 不含候选/去重字段（投影读法无此两段，零值会误导聚合）。
func TestLogProjectionSegmentsContract(t *testing.T) {
	var buf bytes.Buffer
	s := failTestServer(&buf)
	ctx := httpx.WithRequestID(context.Background(), "req-c0-1")
	s.logProjectionSegments(ctx, "projection-c", 42, 50)
	out := buf.String()
	for _, want := range []string{
		`"msg":"items segments"`,
		`"branch":"projection-c"`,
		`"total_ms":42`,
		`"page_rows":50`,
		`"request_id":"req-c0-1"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("projection-c 分段日志缺 %s，日志：%s", want, out)
		}
	}
	for _, absent := range []string{`"candidate_ms"`, `"candidate_rows"`, `"dedup_ms"`, `"dedup_in"`, `"dedup_out"`, `"page_ms"`, `"shape"`} {
		if strings.Contains(out, absent) {
			t.Fatalf("projection-c 分段日志不应含 %s，日志：%s", absent, out)
		}
	}
}
