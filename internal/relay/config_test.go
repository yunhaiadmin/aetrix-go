package relay

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

func loadCfgFromEnv(t *testing.T, env map[string]string) Config {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := ""
	for k, v := range env {
		content += k + "=" + v + "\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// 进程环境会覆盖 .env：把要测的键从进程环境里摘掉，避免 CI 污染。
	for k := range env {
		os.Unsetenv(k)
	}
	c, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return LoadConfig(c)
}

func TestLoadConfigClamps(t *testing.T) {
	cfg := loadCfgFromEnv(t, map[string]string{
		"RELAY_MAX_CONNECTIONS":               "9999", // 钳到 512
		"RELAY_MAX_KEEPALIVE_CONNECTIONS":     "999",  // 钳到 max
		"DRIVE_RELAY_MAX_CONNECTIONS":         "0",    // 钳到 1
		"MOUNT_RELAY_STALL_TIMEOUT_SEC":       "-5",   // 钳到 0（关看门狗）
		"STREAM_RELAY_PREFETCH_CHUNKS":        "99",   // 钳到 8
		"DRIVE_RELAY_FINAL_URL_CACHE_TTL_SEC": "9999", // 钳到 600
		"DRIVE_RELAY_POOL_BREAKER_THRESHOLD":  "0",    // 钳到 1
		"RELAY_HOT_CACHE_PREFETCH_BYTES":      "100000000",
		"EMBY_DNS_PINNING":                    "banana", // 不在开集合 → 关
		"EDGE_CACHE_MODE":                     "query-ignore",
	})
	if cfg.MountMaxConns != 512 {
		t.Errorf("MountMaxConns = %d", cfg.MountMaxConns)
	}
	if cfg.MountKeepalive != 512 {
		t.Errorf("MountKeepalive = %d, want clamped to max 512", cfg.MountKeepalive)
	}
	if cfg.DriveMaxConns != 1 {
		t.Errorf("DriveMaxConns = %d", cfg.DriveMaxConns)
	}
	if cfg.StallTimeout != 0 {
		t.Errorf("StallTimeout = %v, want 0", cfg.StallTimeout)
	}
	if cfg.StreamPrefetchChunks != 8 {
		t.Errorf("StreamPrefetchChunks = %d", cfg.StreamPrefetchChunks)
	}
	if cfg.FinalURLCacheTTL != 600*time.Second {
		t.Errorf("FinalURLCacheTTL = %v", cfg.FinalURLCacheTTL)
	}
	if cfg.BreakerThreshold != 1 {
		t.Errorf("BreakerThreshold = %d", cfg.BreakerThreshold)
	}
	// 100000000 向下对齐整段：95 * 1048576 = 99614720。
	if cfg.PrefetchBytes != 99614720 {
		t.Errorf("PrefetchBytes = %d", cfg.PrefetchBytes)
	}
	if cfg.DNSPinningEnabled {
		t.Error("EMBY_DNS_PINNING=banana must disable pinning")
	}
	if cfg.EdgeCacheMode != "query_ignore" {
		t.Errorf("EdgeCacheMode = %q", cfg.EdgeCacheMode)
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg := loadCfgFromEnv(t, map[string]string{})
	if cfg.MountMaxConns != 32 || cfg.DriveMaxConns != 32 {
		t.Errorf("pool defaults = %d/%d", cfg.MountMaxConns, cfg.DriveMaxConns)
	}
	if cfg.PrefetchBytes != 128<<20 || cfg.PrefetchFetchBytes != 32<<20 || cfg.WarmupBytes != SegmentSize {
		t.Errorf("prefetch defaults = %d/%d/%d", cfg.PrefetchBytes, cfg.PrefetchFetchBytes, cfg.WarmupBytes)
	}
	if cfg.HotCacheMinFreeBytes != 10<<30 {
		t.Errorf("min free = %d", cfg.HotCacheMinFreeBytes)
	}
	if !cfg.HotCacheEnabled || !cfg.HotCachePartialEnabled || !cfg.DNSPinningEnabled {
		t.Error("defaults should be on")
	}
	if cfg.DefaultUA != defaultPan115UA {
		t.Errorf("default UA = %q", cfg.DefaultUA)
	}
	if cfg.SAFailoverMaxAttempts != 3 {
		t.Errorf("SA attempts = %d", cfg.SAFailoverMaxAttempts)
	}
}
