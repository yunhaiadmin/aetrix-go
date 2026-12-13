package errlex

import (
	"regexp"
	"strings"
	"sync"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/pyjson"
)

// 本文件是 error_lexicon.translate 的 Go 移植（第 6 步 S5b）：
// /api/admin/logs 的 error_hint 用。数据表在 lexicon_data.go。
//
// 包内只有「错误文本 → 人话解释」一件事：biz 的 adminusers2/healthdetail
// 直接调 Translate；不依赖 biz 的任何类型（返回 pyjson.Obj 保序对象）。

var (
	lexiconOnce sync.Once
	lexiconRes  []*regexp.Regexp
)

func compiled() []*regexp.Regexp {
	lexiconOnce.Do(func() {
		lexiconRes = make([]*regexp.Regexp, len(lexicon))
		for i, e := range lexicon {
			// Python re.IGNORECASE 对应 Go (?i)；两条 special
			// 条目的 pattern 含 (?!...) 先行断言，RE2 编不出，
			// 留空走 match 的手判分支。
			if e.id == "probe_403_perm" || e.id == "net_conn_refused" {
				continue
			}
			re, err := regexp.Compile("(?i)" + e.pattern)
			if err == nil {
				lexiconRes[i] = re
			}
		}
	})
	return lexiconRes
}

// match 判断一条词条是否命中文本（special 两条按等价
// 语义手判负向先行断言：子式命中且其后文本不含被否定串）。
func match(idx int, e lexiconEntry, text string) bool {
	switch e.id {
	case "probe_403_perm":
		// http\s*403(?!.*配额) | forbidden(?!.*quota) | 权限不足
		if strings.Contains(text, "权限不足") {
			return true
		}
		lower := strings.ToLower(text)
		if loc := regexp.MustCompile(`(?i)http\s*403`).FindStringIndex(text); loc != nil {
			if !strings.Contains(text[loc[1]:], "配额") {
				return true
			}
		}
		if loc := strings.Index(lower, "forbidden"); loc >= 0 {
			if !strings.Contains(lower[loc+len("forbidden"):], "quota") {
				return true
			}
		}
		return false
	case "net_conn_refused":
		// connection.?refused(?!.*redis|.*db|.*postgres) | 连接.*拒绝
		if regexp.MustCompile(`连接.*拒绝`).MatchString(text) {
			return true
		}
		lower := strings.ToLower(text)
		if loc := regexp.MustCompile(`(?i)connection.?refused`).FindStringIndex(text); loc != nil {
			rest := lower[loc[1]:]
			if !strings.Contains(rest, "redis") &&
				!strings.Contains(rest, "db") &&
				!strings.Contains(rest, "postgres") {
				return true
			}
		}
		return false
	}
	re := compiled()[idx]
	return re != nil && re.MatchString(text)
}

// Translate 对齐 error_lexicon.translate：命中回
// {id, category, title, what, steps} 的保序对象；空/无命中回 nil。
func Translate(text string) *pyjson.Obj {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	for i, e := range lexicon {
		if !match(i, e, text) {
			continue
		}
		o := pyjson.New()
		o.Set("id", e.id)
		o.Set("category", e.category)
		o.Set("title", e.title)
		o.Set("what", e.what)
		steps := make([]any, len(e.steps))
		for j, s := range e.steps {
			steps[j] = s
		}
		o.Set("steps", steps)
		return o
	}
	return nil
}
