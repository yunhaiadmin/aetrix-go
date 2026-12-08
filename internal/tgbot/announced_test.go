package tgbot

// 未播出集占位行（W5 / PR-2）TG 日报摘要回归：digestBaseWhere
// 含 is_announced 守卫（占位行 date_added=建行时刻，不进摘要）。

import (
	"strings"
	"testing"
)

func TestDigestBaseWhereSkipsAnnounced(t *testing.T) {
	for _, extra := range []bool{false, true} {
		w := digestBaseWhere(extra)
		if !strings.Contains(w, "is_announced IS NOT TRUE") {
			t.Errorf("digestBaseWhere(%v) 缺 is_announced 守卫: %s", extra, w)
		}
	}
}
