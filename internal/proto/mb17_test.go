package proto

// MB-17 收尾（深挖报告 go-port-missed-behaviors-20261202）：
// emby_direct_issue_logs 的 created_at 是 Python ORM 侧默认
// （models.DirectIssueLog: default=datetime.now；写路径
// transfer_variant.note_usercopy_issued 更显式传 created_at=now），
// 不是 DB 默认。s5.go noteUsercopyIssued 的 INSERT 漏写该列——
// 函数当前休眠（applyUsercopyDirect 恒 False、零调用），一旦
// S7 收口接线 usercopy 直发，落库行 created_at 即为 NULL 静默
// 坏数据。本守卫照 MB-13/18 先例（biz/mb1318_test.go）扫源码
// 静态 SQL 字面量，钉死该 INSERT 必须显式写 created_at 与 via
// （via 同为 ORM 默认列 default="usercontent"，双边现均显式
// 写、一并钉住防回归）；表其余列（user_id/item_id 非空、
// variant_id/variant_file_id 可空）INSERT 已逐列写齐、无默认
// 依赖，id 为自增主键由 DB 生成。

import (
	"os"
	"strings"
	"testing"
)

func TestMB17DirectIssueInsertWritesCreatedAt(t *testing.T) {
	b, err := os.ReadFile("s5.go")
	if err != nil {
		t.Fatalf("read s5.go: %v", err)
	}
	src := string(b)
	const kw = "INSERT INTO emby_direct_issue_logs"
	var found int
	for at := 0; ; {
		i := strings.Index(src[at:], kw)
		if i < 0 {
			break
		}
		i += at
		at = i + len(kw)
		found++
		open := strings.LastIndex(src[:i], "`")
		cls := strings.Index(src[i:], "`")
		if open < 0 || cls < 0 {
			t.Fatalf("s5.go: 关键字 %s 不在反引号字面量内", kw)
		}
		cls += i
		if cls+1 < len(src) && src[cls+1] == '+' {
			continue // 动态拼接，本仓该 INSERT 为静态字面量、不应出现
		}
		lit := src[open+1 : cls]
		if !strings.Contains(lit, "created_at") {
			t.Errorf("s5.go: INSERT emby_direct_issue_logs 缺 created_at（MB-17）: %.80s", lit)
		}
		if !strings.Contains(lit, "via") {
			t.Errorf("s5.go: INSERT emby_direct_issue_logs 缺 via（ORM 默认列，须显式写）: %.80s", lit)
		}
	}
	if found == 0 {
		t.Fatalf("s5.go: 未找到 %s（noteUsercopyIssued 应保留落账实现供 S7 接线）", kw)
	}
}
