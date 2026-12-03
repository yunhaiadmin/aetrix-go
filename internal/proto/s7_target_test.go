package proto

// L-054：parseRequestedVariant 对齐 Python play_variants.parse_requested_variant。
// Python 只在 MediaSourceId 含冒号时取冒号后当变体名；无冒号 = 没带变体。
// Go 移植丢了 ":" 守卫（S7 db1ce75），裸 GUID 被当成变体名，resolve 判不在
// 变体枚举里回 404——Go readapi 下发的默认 DirectStreamUrl 本身就是裸 GUID
// 形态（static=true&MediaSourceId=<裸 GUID>），标准播放全中。
// 本文件 4+1 例：①裸 GUID ②带后缀 ③无 MediaSourceId ④variant 参数+裸 GUID
// ⑤真 mismatch（变体参数与后缀不一致，仍应 mismatch）。

import "testing"

func TestParseRequestedVariantL054(t *testing.T) {
	guid := "794f3da5b156adb79ee2426ca7b47551"

	cases := []struct {
		name         string
		query        map[string]string
		wantName     string
		wantMismatch bool
	}{
		{
			name:         "bare GUID: no variant (L-054 case A)",
			query:        map[string]string{"MediaSourceId": guid},
			wantName:     "",
			wantMismatch: false,
		},
		{
			name:         "suffixed GUID: variant from suffix",
			query:        map[string]string{"MediaSourceId": guid + ":drive_relay"},
			wantName:     "drive_relay",
			wantMismatch: false,
		},
		{
			name:         "no MediaSourceId: no variant",
			query:        map[string]string{},
			wantName:     "",
			wantMismatch: false,
		},
		{
			name:         "variant param + bare GUID: param wins, no mismatch (L-054 case D)",
			query:        map[string]string{"variant": "drive_relay", "MediaSourceId": guid},
			wantName:     "drive_relay",
			wantMismatch: false,
		},
		{
			name:         "genuine mismatch still detected",
			query:        map[string]string{"variant": "mount_relay", "MediaSourceId": guid + ":drive_relay"},
			wantName:     "",
			wantMismatch: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, mismatch := parseRequestedVariant(tc.query)
			if name != tc.wantName || mismatch != tc.wantMismatch {
				t.Errorf("parseRequestedVariant(%v) = (%q, %v), want (%q, %v)",
					tc.query, name, mismatch, tc.wantName, tc.wantMismatch)
			}
		})
	}
}

func TestResolveRequestedVariantL054(t *testing.T) {
	guid := "794f3da5b156adb79ee2426ca7b47551"
	available := []string{"drive_relay", "mount_relay"}

	cases := []struct {
		name     string
		query    map[string]string
		wantName string
		wantCode int
	}{
		{
			name:     "bare GUID resolves to no variant, no error (L-054 case A)",
			query:    map[string]string{"MediaSourceId": guid},
			wantName: "",
			wantCode: 0,
		},
		{
			name:     "suffixed GUID resolves to the variant",
			query:    map[string]string{"MediaSourceId": guid + ":drive_relay"},
			wantName: "drive_relay",
			wantCode: 0,
		},
		{
			name:     "no MediaSourceId resolves to no variant, no error",
			query:    map[string]string{},
			wantName: "",
			wantCode: 0,
		},
		{
			name:     "variant param + bare GUID resolves to the param (L-054 case D)",
			query:    map[string]string{"variant": "drive_relay", "MediaSourceId": guid},
			wantName: "drive_relay",
			wantCode: 0,
		},
		{
			name:     "genuine mismatch still 404",
			query:    map[string]string{"variant": "mount_relay", "MediaSourceId": guid + ":drive_relay"},
			wantName: "",
			wantCode: 404,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, code := resolveRequestedVariant(tc.query, available)
			if name != tc.wantName || code != tc.wantCode {
				t.Errorf("resolveRequestedVariant(%v) = (%q, %d), want (%q, %d)",
					tc.query, name, code, tc.wantName, tc.wantCode)
			}
		})
	}
}
