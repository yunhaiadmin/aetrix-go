package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMergeEnv(t *testing.T) {
	got := mergeEnv(
		[]string{"A=1", "EMBY_IMAGE_DIR=/from/env", "B=2"},
		[]string{"EMBY_IMAGE_DIR=/data/images"},
	)
	want := []string{"A=1", "EMBY_IMAGE_DIR=/data/images", "B=2"}
	if len(got) != len(want) {
		t.Fatalf("mergeEnv = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("mergeEnv[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// 无覆盖时原样透传（含顺序）
	base := []string{"X=1", "Y=2"}
	got = mergeEnv(base, nil)
	if len(got) != 2 || got[0] != "X=1" || got[1] != "Y=2" {
		t.Errorf("mergeEnv passthrough = %v", got)
	}
}

func TestNextBackoff(t *testing.T) {
	cases := []struct {
		consec int
		want   time.Duration
	}{
		{1, time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
		{5, 16 * time.Second},
		{6, 30 * time.Second},
		{12, 30 * time.Second},
	}
	for _, c := range cases {
		if got := nextBackoff(c.consec); got != c.want {
			t.Errorf("nextBackoff(%d) = %v, want %v", c.consec, got, c.want)
		}
	}
}

// 角色 env 隔离是单容器合并的正确性核心：多读者键必须只出现在
// 该出现的角色上、且值与旧 compose 逐字一致（改值先改这里）。
func TestRoleEnvIsolation(t *testing.T) {
	envOf := func(name string) map[string]string {
		for _, spec := range roleSpecs() {
			if spec.name != name {
				continue
			}
			out := map[string]string{}
			for _, kv := range spec.env {
				k, v, _ := strings.Cut(kv, "=")
				out[k] = v
			}
			return out
		}
		t.Fatalf("role %s missing from roleSpecs", name)
		return nil
	}
	// RELAY_HOT_CACHE_DIR：proto 与 relay 两读者、两目录，不许同值
	if got := envOf("proto")["RELAY_HOT_CACHE_DIR"]; got != "/data/relay-hot-cache-proto" {
		t.Errorf("proto RELAY_HOT_CACHE_DIR = %q", got)
	}
	if got := envOf("relay")["RELAY_HOT_CACHE_DIR"]; got != "/data/relay-hot-cache-go" {
		t.Errorf("relay RELAY_HOT_CACHE_DIR = %q", got)
	}
	// EMBY_IMAGE_DIR：readapi/worker/biz 三读者同值（biz 内嵌的
	// 封面/图片/刮削模块与另两角色共读写 /data/images，缺此键会
	// 回退 /tmp/aetrix_cache/images 导致封面路径分裂）；web/proto/
	// relay 不许有。
	for _, name := range []string{"readapi", "worker", "biz"} {
		if got := envOf(name)["EMBY_IMAGE_DIR"]; got != "/data/images" {
			t.Errorf("%s EMBY_IMAGE_DIR = %q, want /data/images", name, got)
		}
	}
	for _, name := range []string{"web", "proto", "relay"} {
		if _, ok := envOf(name)["EMBY_IMAGE_DIR"]; ok {
			t.Errorf("%s must not carry EMBY_IMAGE_DIR in role env", name)
		}
	}
	// ENRICH_WORKER 只钉 biz=1
	if got := envOf("biz")["ENRICH_WORKER"]; got != "1" {
		t.Errorf("biz ENRICH_WORKER = %q, want 1", got)
	}
	// 探针面：worker 无 HTTP 探针，其余五角色各有且互不相同
	seen := map[string]string{}
	for _, spec := range roleSpecs() {
		if spec.name == "worker" {
			if spec.probe != "" {
				t.Errorf("worker probe = %q, want empty", spec.probe)
			}
			continue
		}
		if spec.probe == "" {
			t.Errorf("%s probe empty, want an endpoint", spec.name)
		}
		if prev, dup := seen[spec.probe]; dup {
			t.Errorf("probe %s shared by %s and %s", spec.probe, prev, spec.name)
		}
		seen[spec.probe] = spec.name
	}
}

func healthyStatus(now time.Time) *statusFile {
	st := &statusFile{UpdatedAt: now, Roles: map[string]roleStatus{}}
	for _, spec := range roleSpecs() {
		st.Roles[spec.name] = roleStatus{State: "running", PID: 100}
	}
	return st
}

func allProbesOK() map[string]bool {
	out := map[string]bool{}
	for _, spec := range roleSpecs() {
		if spec.probe != "" {
			out[spec.name] = true
		}
	}
	return out
}

func TestEvalHealth(t *testing.T) {
	now := time.Now()
	if problems := evalHealth(healthyStatus(now), allProbesOK(), now); len(problems) != 0 {
		t.Errorf("all-healthy: problems = %v, want none", problems)
	}
	// 状态过期（看护心跳丢了）必不健康
	if problems := evalHealth(healthyStatus(now), allProbesOK(), now.Add(statusStale+time.Second)); len(problems) == 0 {
		t.Error("stale status: problems empty, want non-empty")
	}
	// 任一角色退避中必不健康
	st := healthyStatus(now)
	r := st.Roles["worker"]
	r.State = "backoff"
	st.Roles["worker"] = r
	if problems := evalHealth(st, allProbesOK(), now); len(problems) == 0 {
		t.Error("worker in backoff: problems empty, want non-empty")
	}
	// HTTP 探针挂了必不健康（进程活着但服务楔住）
	probes := allProbesOK()
	probes["relay"] = false
	if problems := evalHealth(healthyStatus(now), probes, now); len(problems) == 0 {
		t.Error("relay probe failed: problems empty, want non-empty")
	}
	// 状态缺角色必不健康
	st = healthyStatus(now)
	delete(st.Roles, "biz")
	if problems := evalHealth(st, allProbesOK(), now); len(problems) == 0 {
		t.Error("biz missing: problems empty, want non-empty")
	}
}

// TestNginxSingleContainerForm 钉住单容器合并后的 nginx 形态：
// 三个 Go 上游改回环地址（同容器回环永不漂移，PR #460 的动态
// 重解析形态解决的是「跨容器重建换 IP」，合并后该前提消失）；
// 两个 SPA 壳 no-cache 块逐字保留（2026-11-13 白屏事故红线，
// 动 nginx.conf 不许删）。日志脱敏与死上游删除由 nginx_log_test.go 钉住。
//
// 历史：本测试先由 #154 落地；2026-12-08 回环形态被一次前端发版
// 带上六容器生产致 /api 全 502，遂回滚成容器名形态、本测试翻成
// TestNginxSeparateContainersForm 钉容器名；2026-12-09 切版修复
// 重新落回环，本测试随之恢复。六容器回滚只许用合并前镜像
// step20，绝不许拿新镜像配旧编排。
func TestNginxSingleContainerForm(t *testing.T) {
	path := filepath.Join("..", "..", "docker", "nginx.conf")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read nginx.conf: %v", err)
	}
	conf := string(data)
	for _, want := range []string{
		"server 127.0.0.1:18084;", // aetrix_biz
		"server 127.0.0.1:18083;", // aetrix_proto
		"server 127.0.0.1:18082;", // aetrix_readapi
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("nginx.conf missing loopback upstream %q", want)
		}
	}
	for _, banned := range []string{
		"aetrix-go-biz:18084", "aetrix-go-proto:18083", "aetrix-go-readapi:18082",
	} {
		if strings.Contains(conf, banned) {
			t.Errorf("nginx.conf still references container-name upstream %q", banned)
		}
	}
	if n := strings.Count(conf, "location = /index.html {"); n != 1 {
		t.Errorf("location = /index.html count = %d, want 1", n)
	}
	if n := strings.Count(conf, "location = /admin/index.html {"); n != 1 {
		t.Errorf("location = /admin/index.html count = %d, want 1", n)
	}
	if n := strings.Count(conf, `add_header Cache-Control "no-cache";`); n != 2 {
		t.Errorf("no-cache add_header count = %d, want 2 (both SPA shells)", n)
	}
}
