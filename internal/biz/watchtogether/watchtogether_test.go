package watchtogether

import (
	"regexp"
	"testing"
)

// 批 A：邀请码改 8 位纯数字（友站口径）；存量 6 位混合码房间
// 在 TTL 内仍可加入（joinRoom 按码查房、不校验格式），不失效。
func TestWtNewCodeEightDigits(t *testing.T) {
	re := regexp.MustCompile(`^[0-9]{8}$`)
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		c := wtNewCode()
		if !re.MatchString(c) {
			t.Fatalf("邀请码应为 8 位纯数字，得到 %q", c)
		}
		seen[c] = true
	}
	if len(seen) < 190 {
		t.Fatalf("邀请码分布异常：200 次只有 %d 个不同值", len(seen))
	}
}
