package biz

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestErrorCodesUniquePerHandler 守卫批 11a/11b 逐失败点换码口径：
// 同一函数内 writeInternalError / writeCodedError 的稳定码不许
// 重复（重复等于两个失败点共用一码，定位失效），且码须为小写
// 蛇形。静态扫描本包源码，不依赖运行期。
func TestErrorCodesUniquePerHandler(t *testing.T) {
	funcRe := regexp.MustCompile(`(?m)^func (?:\([^)]*\) )?(\w+)`)
	codeRe := regexp.MustCompile(`write(?:InternalError|CodedError)\(w, (?:http\.Status\w+, )?"([a-z0-9_]+)"`)
	anyCodeRe := regexp.MustCompile(`write(?:InternalError|CodedError)\(w, (?:http\.Status\w+, )?"([^"]+)"`)

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{} // handler+"\x00"+code -> file:line
	total := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(".", name))
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		funcs := funcRe.FindAllStringSubmatchIndex(src, -1)
		handlerAt := func(pos int) string {
			h := "?"
			for _, f := range funcs {
				if f[0] <= pos {
					h = src[f[2]:f[3]]
				} else {
					break
				}
			}
			return h
		}
		for _, m := range anyCodeRe.FindAllStringSubmatchIndex(src, -1) {
			code := src[m[2]:m[3]]
			line := 1 + strings.Count(src[:m[0]], "\n")
			if !codeRe.MatchString(src[m[0]:m[1]]) {
				t.Errorf("%s:%d 错误码 %q 非小写蛇形", name, line, code)
				continue
			}
			total++
			key := handlerAt(m[0]) + "\x00" + code
			if prev, dup := seen[key]; dup {
				t.Errorf("错误码 %q 在同一函数内重复：%s 与 %s:%d", code, prev, name, line)
			}
			seen[key] = name + ":" + strconv.Itoa(line)
		}
	}
	if total == 0 {
		t.Fatal("未扫到任何逐点错误码，守卫失效")
	}
	t.Logf("逐点错误码共 %d 处", total)
}
