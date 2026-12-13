package biz

import (
	"context"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/geoip"
)

// IP 归属地（integrations/geoip.py 移植）的实现已移入
// internal/biz/geoip：本包只认 Config 接口（s.cfg 即 bizcfg.Reader），
// 不碰 Server。这里保留 Server 方法形态与 geoipResult 别名，调用点
// （admincap / adminops2 / authlog / shareguard）零改动。

// geoipResult 是 geoip.Result 的同义别名。
type geoipResult = geoip.Result

// geoipLookup 对齐 geoip.lookup（带进程内缓存）。
func (s *Server) geoipLookup(ctx context.Context, ip string) geoipResult {
	return geoip.Lookup(ctx, s.cfg, ip)
}

// geoipProvider 对齐 geoip.provider。
func (s *Server) geoipProvider(ctx context.Context) string {
	return geoip.Provider(ctx, s.cfg)
}

// geoipRegionOf 对齐 geoip.region_of（查不到回空串）。
func (s *Server) geoipRegionOf(ctx context.Context, ip string) string {
	return geoip.RegionOf(ctx, s.cfg, ip)
}
