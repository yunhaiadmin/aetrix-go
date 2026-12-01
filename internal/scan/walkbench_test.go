package scan

// walkbench_test.go —— walk 吞吐基准（修复前后同夹具对比用）。
// 自包含、只用 WalkMedia 公共接口，基线与修复分支都能编译运行。
//
// 夹具：fake rcd 固定列举延迟，树形 = 40 剧 × 5 季 × 每季 3 文件
// （241 个目录、600 个文件）。报告口径：目录/秒 = 241 / 单轮耗时。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type benchDir struct {
	entries []rcListEntry
	delay   time.Duration
}

func benchHandler(dirs map[string]*benchDir) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/operations/list") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var body struct {
			Remote string `json:"remote"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		d := dirs[body.Remote]
		if d == nil {
			http.Error(w, `{"error":"directory not found"}`, http.StatusNotFound)
			return
		}
		if d.delay > 0 {
			time.Sleep(d.delay)
		}
		list := d.entries
		if list == nil {
			list = []rcListEntry{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"list": list})
	}
}

func benchWalk(b *testing.B, latency time.Duration) {
	dirs := map[string]*benchDir{}
	var rootEnts []rcListEntry
	for s := 0; s < 40; s++ {
		show := fmt.Sprintf("show%02d", s)
		rootEnts = append(rootEnts, dirEntry(show))
		var seasonEnts []rcListEntry
		for q := 1; q <= 5; q++ {
			season := fmt.Sprintf("Season %d", q)
			seasonEnts = append(seasonEnts, dirEntry(season))
			dirs["root/"+show+"/"+season] = &benchDir{
				entries: []rcListEntry{fileEntry("e1.mkv", 1), fileEntry("e2.mkv", 1), fileEntry("e3.mkv", 1)},
				delay:   latency,
			}
		}
		dirs["root/"+show] = &benchDir{entries: seasonEnts, delay: latency}
	}
	dirs["root"] = &benchDir{entries: rootEnts, delay: latency}

	srv := httptest.NewServer(benchHandler(dirs))
	defer srv.Close()
	m := &StorageMount{
		ID: 9, Name: "fake", MountType: "rclone", Path: "rclone:fake:",
		Config: fmt.Sprintf(`{"rc_url":%q,"fs":"fake:"}`, srv.URL),
	}
	p := NewRcloneProvider(m)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		files, err := p.WalkMedia("root")
		if err != nil {
			b.Fatalf("walk 报错: %v", err)
		}
		if len(files) != 600 {
			b.Fatalf("文件数不符: %d", len(files))
		}
	}
	b.ReportMetric(241.0/(float64(b.Elapsed())/float64(b.N)/1e9), "dirs/s")
}

// BenchmarkWalkMediaLatency20ms 列举延迟 20ms（近似快 rcd）。
func BenchmarkWalkMediaLatency20ms(b *testing.B) { benchWalk(b, 20*time.Millisecond) }

// BenchmarkWalkMediaLatency100ms 列举延迟 100ms（慢目录口径）。
func BenchmarkWalkMediaLatency100ms(b *testing.B) { benchWalk(b, 100*time.Millisecond) }
