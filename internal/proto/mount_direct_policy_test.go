package proto

import "testing"

func TestMountTargetDirectEligible(t *testing.T) {
	cases := []struct {
		name   string
		target playTarget
		want   bool
	}{
		{
			name:   "public url with UA only",
			target: playTarget{Kind: "url", Value: "https://drive.google.com/uc?id=abc", Headers: map[string]string{"User-Agent": "x"}},
			want:   true,
		},
		{
			name:   "public url no headers",
			target: playTarget{Kind: "url", Value: "https://cdn.example.com/a/b.mkv"},
			want:   true,
		},
		{
			name:   "rclone rc internal host",
			target: playTarget{Kind: "url", Value: "http://host.docker.internal:5574/[MP:]/a.mkv", Headers: map[string]string{"User-Agent": "x"}},
			want:   false,
		},
		{
			name:   "loopback literal",
			target: playTarget{Kind: "url", Value: "http://127.0.0.1:5574/a.mkv"},
			want:   false,
		},
		{
			name:   "private ip literal",
			target: playTarget{Kind: "url", Value: "http://192.168.1.10:8080/a.mkv"},
			want:   false,
		},
		{
			name:   "single label internal name",
			target: playTarget{Kind: "url", Value: "http://rclone/a.mkv"},
			want:   false,
		},
		{
			name:   "internal suffix",
			target: playTarget{Kind: "url", Value: "http://mount.svc.internal/a.mkv"},
			want:   false,
		},
		{
			name:   "authorization header not eligible",
			target: playTarget{Kind: "url", Value: "https://drive.google.com/uc?id=abc", Headers: map[string]string{"Authorization": "Bearer t"}},
			want:   false,
		},
		{
			name:   "cookie header not eligible",
			target: playTarget{Kind: "url", Value: "https://cdn.example.com/a.mkv", Headers: map[string]string{"Cookie": "c=1"}},
			want:   false,
		},
		{
			name:   "userinfo not eligible",
			target: playTarget{Kind: "url", Value: "https://user:pass@cdn.example.com/a.mkv"},
			want:   false,
		},
		{
			name:   "non http scheme",
			target: playTarget{Kind: "url", Value: "ftp://cdn.example.com/a.mkv"},
			want:   false,
		},
		{
			name:   "local target",
			target: playTarget{Kind: "local", Value: "/data/a.mkv"},
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mountTargetDirectEligible(tc.target); got != tc.want {
				t.Fatalf("mountTargetDirectEligible(%+v) = %v, want %v", tc.target, got, tc.want)
			}
		})
	}
}

func TestMountDirectVariantTables(t *testing.T) {
	def, ok := variantTable["mount_direct"]
	if !ok {
		t.Fatal("variantTable missing mount_direct")
	}
	if !def.IsRemote || def.NeedsRelay || def.Protocol != "Http" {
		t.Fatalf("mount_direct def wrong: %+v", def)
	}
	if !variantEnum["mount_direct"] {
		t.Fatal("variantEnum missing mount_direct")
	}
	if !preflightKnownVariants["mount_direct"] || !preflightDirectVariants["mount_direct"] {
		t.Fatal("preflight maps missing mount_direct")
	}
	if got := classifySource(map[string]any{"Id": "guid:mount_direct"}); got != "direct" {
		t.Fatalf("mount_direct should be direct, got %s", got)
	}
	if got := classifySource(map[string]any{"Id": "guid:mount_relay"}); got != "metered" {
		t.Fatalf("mount_relay should stay metered, got %s", got)
	}
}

func TestMountVariantNames(t *testing.T) {
	tr, fl := true, false
	cases := []struct {
		name      string
		enabled   bool
		candidate bool
		canGen    *bool
		wantNames []string
	}{
		{"enabled+candidate -> direct main then relay", true, true, nil, []string{"mount_direct", "mount_relay"}},
		{"disabled -> relay only", false, true, &tr, []string{"mount_relay"}},
		{"local candidate -> relay only", true, false, &tr, []string{"mount_relay"}},
		{"cannot generate -> none", true, true, &fl, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mountVariantNames(tc.enabled, tc.candidate, tc.canGen)
			if len(got) != len(tc.wantNames) {
				t.Fatalf("mountVariantNames = %v, want %v", got, tc.wantNames)
			}
			for i := range got {
				if got[i] != tc.wantNames[i] {
					t.Fatalf("mountVariantNames = %v, want %v", got, tc.wantNames)
				}
			}
		})
	}
}
