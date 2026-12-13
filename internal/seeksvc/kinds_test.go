package seeksvc

import "testing"

// EA 节点 / 已有 Emby 入口已删（单服一体化）：可添加类型只剩
// 内容自动化（MoviePilot / qBittorrent）。
func TestServerKindsJSONNoEntryKinds(t *testing.T) {
	seen := map[string]bool{}
	for _, k := range ServerKindsJSON() {
		obj, _ := k.(*Obj)
		v, _ := obj.Get("value")
		seen[strOf(v)] = true
	}
	if seen["ea"] || seen["emby"] {
		t.Fatalf("kinds still offer entry kinds: %v", seen)
	}
	if !seen["moviepilot"] || !seen["qbittorrent"] {
		t.Fatalf("kinds lost automation kinds: %v", seen)
	}
}
