package proto

import (
	"strings"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

func userForTest(id int64, staff bool, parent *int64) *readapi.User {
	return &readapi.User{ID: id, IsStaff: staff, ParentUserID: parent}
}

// 门禁缓存：键含用户指纹（id/staff/parent），不同用户同路径不串人；
// 失效上界一到即失效。
func TestGateCacheIsolationAndExpiry(t *testing.T) {
	c := &gateCache{}
	now := time.Now()
	k1 := "canplay/" + userFingerprint(userForTest(1, false, nil))
	k2 := "canplay/" + userFingerprint(userForTest(2, false, nil))
	if k1 == k2 {
		t.Fatal("fingerprints must differ per user")
	}
	staffK := "canplay/" + userFingerprint(userForTest(1, true, nil))
	if staffK == k1 {
		t.Fatal("staff flag must be part of fingerprint")
	}
	parent := int64(9)
	subK := "canplay/" + userFingerprint(userForTest(1, false, &parent))
	if subK == k1 {
		t.Fatal("parent must be part of fingerprint")
	}
	c.put(k1, true, now.Add(10*time.Second))
	if got, ok := c.get(k1, now); !ok || !got {
		t.Fatalf("expected cached allow, got %v %v", got, ok)
	}
	if _, ok := c.get(k2, now); ok {
		t.Fatal("other user must not hit cache")
	}
	if _, ok := c.get(k1, now.Add(11*time.Second)); ok {
		t.Fatal("entry must expire at horizon")
	}
	// 拒绝结果同样进缓存（短 TTL 由调用方给上界）。
	c.put(k2, false, now.Add(5*time.Second))
	if got, ok := c.get(k2, now); !ok || got {
		t.Fatalf("expected cached deny, got %v %v", got, ok)
	}
}

// gateHorizon：取短 TTL 与资格到期中更早者；无资格 horizon 只用短 TTL。
func TestGateHorizon(t *testing.T) {
	now := time.Now()
	far := now.Add(time.Hour)
	if h := gateHorizon(now, false, &far); !h.Equal(now.Add(gateCacheTTL)) {
		t.Fatalf("far horizon should clamp to TTL, got %v", h)
	}
	near := now.Add(3 * time.Second)
	if h := gateHorizon(now, true, &near); !h.Equal(near) {
		t.Fatalf("near horizon should win, got %v", h)
	}
	if h := gateHorizon(now, false, nil); !h.Equal(now.Add(gateCacheTTL)) {
		t.Fatalf("nil horizon should use TTL, got %v", h)
	}
	// 放行结果 60 秒、拒绝 15 秒（PlaybackInfo 冷判定往返治理）。
	if h := gateHorizon(now, true, &far); !h.Equal(now.Add(gateCachePositiveTTL)) {
		t.Fatalf("positive should use positive TTL, got %v", h)
	}
}

// canonicalJSON 与 Python json.dumps(sort_keys, 紧凑, ensure_ascii
// =False) 对齐：键序、中文不转义、无空格。
func TestCanonicalJSON(t *testing.T) {
	out := string(canonicalJSON(map[string]any{"b": "中文", "a": 1.0}))
	if out != `{"a":1,"b":"中文"}` {
		t.Fatalf("canonical mismatch: %s", out)
	}
}

// raiseForTransferGate：preparing/failed → 409、error → 503、其余放行；
// detail 优先裁决自带文案。
func TestRaiseForTransferGate(t *testing.T) {
	if ge := raiseForTransferGate("proceed", ""); ge != nil {
		t.Fatal("proceed must pass")
	}
	ge := raiseForTransferGate("preparing", "")
	if ge == nil || ge.Status != 409 || !strings.Contains(ge.Detail, "转存准备中") {
		t.Fatalf("preparing gate wrong: %+v", ge)
	}
	ge = raiseForTransferGate("failed", "自定义失败")
	if ge == nil || ge.Status != 409 || ge.Detail != "自定义失败" {
		t.Fatalf("failed gate wrong: %+v", ge)
	}
	ge = raiseForTransferGate("error", "")
	if ge == nil || ge.Status != 503 {
		t.Fatalf("error gate wrong: %+v", ge)
	}
}

func TestNormalizeDomain(t *testing.T) {
	if got := licenseNormalizeDomain("HTTPS://Example.COM:8443/x"); got != "example.com" {
		t.Fatalf("normalizeDomain: %s", got)
	}
	if got := normalizeAccelDomain("https://CDN.Example.com/path"); got != "cdn.example.com" {
		t.Fatalf("normalizeAccelDomain: %s", got)
	}
}

// periodBounds：锚点日逐月滚动 + 月末钳制。
func TestPeriodBounds(t *testing.T) {
	start, end := periodBounds(31, time.Date(2026, 2, 10, 0, 0, 0, 0, time.Local))
	if start.Month() != 1 || start.Day() != 31 {
		t.Fatalf("start should clamp back to Jan 31, got %v", start)
	}
	if end.Month() != 2 || end.Day() != 28 {
		t.Fatalf("end should clamp to Feb 28, got %v", end)
	}
	start, _ = periodBounds(15, time.Date(2026, 3, 20, 0, 0, 0, 0, time.Local))
	if start.Month() != 3 || start.Day() != 15 {
		t.Fatalf("start wrong: %v", start)
	}
}

// classifySource：变体名优先（direct 不计量、其余计量），无变体名时
// IsRemote/RequiredHttpHeaders 判 direct，其余 unknown。
func TestClassifySource(t *testing.T) {
	guid := "abc123"
	if got := classifySource(map[string]any{"Id": guid + ":drive_direct"}); got != "direct" {
		t.Fatalf("drive_direct should be direct, got %s", got)
	}
	if got := classifySource(map[string]any{"Id": guid + ":mount_relay"}); got != "metered" {
		t.Fatalf("mount_relay should be metered, got %s", got)
	}
	if got := classifySource(map[string]any{"Id": guid, "IsRemote": true}); got != "direct" {
		t.Fatalf("remote should be direct, got %s", got)
	}
	if got := classifySource(map[string]any{"Id": guid}); got != "unknown" {
		t.Fatalf("plain should be unknown, got %s", got)
	}
}
