package biz

// DV-80：额度驾驶舱用户盘配额探针的 biz 侧装配（探针本体在
// internal/proto 的 BindingAboutQuota——凭据解封/令牌刷新/
// Drive about 请求全仓只有那一套实现，本文件只做进程内缓存
// 与逐行降级组装，不碰凭据）。
//
// 缓存口径（本包 admindanmaku 外部源缓存同款形态：包级
// Mutex+map、条目带 at/ttl、满 512 整体重置）：
//   - 探针成功缓存 600 秒：配额数字变化慢，驾驶舱是管理端
//     观测页；且 Python 侧注释明示「探针高频调配额查询本身
//     就是限流源」，不能每次开页都对最多 50 个绑定各打一发
//     about。
//   - 探针失败缓存 60 秒（负缓存）：坏绑定不因反复开页被
//     反复打，恢复后最多一分钟自动重试。
// Python 现状无缓存（每次请求逐行现查）；本缓存是 parent
// 裁定的 Go 侧强化，行级口径不变：成功 status=ok＋三数
// （测不到的数为 null），失败 status=unknown＋三数 null，
// 单行失败绝不拖垮整口。

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/proto"
)

const (
	driveQuotaOKTTL   = 600 * time.Second
	driveQuotaFailTTL = 60 * time.Second
)

// errDriveQuotaProbeFailed 是负缓存命中的哨兵错误（行组装
// 只看 err 非空，不看文案）。
var errDriveQuotaProbeFailed = errors.New("drive quota probe failed (cached)")

type driveQuotaCacheEntry struct {
	at    time.Time
	ttl   time.Duration
	quota *proto.DriveQuota // nil = 上次探针失败（负缓存条目）
}

var (
	driveQuotaCacheMu sync.Mutex
	driveQuotaCache   = map[int64]driveQuotaCacheEntry{}
)

// aboutProbeFn 是单行探针的函数口（测试替换点）；生产实现
// 走 proto 的仓内唯一令牌口。
var aboutProbeFn = func(ctx context.Context, s *Server, bindingID int64) (*proto.DriveQuota, error) {
	return proto.BindingAboutQuota(ctx, s.pool, string(s.secret), bindingID)
}

// driveAboutQuota 带进程内缓存地取一个绑定的配额三数。
func (s *Server) driveAboutQuota(ctx context.Context, bindingID int64) (*proto.DriveQuota, error) {
	driveQuotaCacheMu.Lock()
	if e, hit := driveQuotaCache[bindingID]; hit && time.Since(e.at) < e.ttl {
		quota := e.quota
		driveQuotaCacheMu.Unlock()
		if quota == nil {
			return nil, errDriveQuotaProbeFailed
		}
		return quota, nil
	}
	driveQuotaCacheMu.Unlock()

	quota, err := aboutProbeFn(ctx, s, bindingID)

	driveQuotaCacheMu.Lock()
	if len(driveQuotaCache) >= 512 {
		driveQuotaCache = map[int64]driveQuotaCacheEntry{}
	}
	if err != nil {
		driveQuotaCache[bindingID] = driveQuotaCacheEntry{
			at: time.Now(), ttl: driveQuotaFailTTL}
	} else {
		driveQuotaCache[bindingID] = driveQuotaCacheEntry{
			at: time.Now(), ttl: driveQuotaOKTTL, quota: quota}
	}
	driveQuotaCacheMu.Unlock()
	return quota, err
}

// quotaDiskRow 组装驾驶舱用户盘的一行（对齐 Python
// _user_disks_section 的逐行口径）：探针成功 status=ok＋
// 三数（测不到为 null）；探针失败只降级本行（status=
// unknown＋三数 null）并记一条 warning，不影响其它行与整口。
func (s *Server) quotaDiskRow(ctx context.Context, id, uid int64, label *string) *PyObj {
	o := newPyObj()
	o.Set("binding_id", id)
	o.Set("user_id", uid)
	o.Set("account_label", strPtrOrNil(label))
	quota, err := s.driveAboutQuota(ctx, id)
	if err != nil {
		if s.log != nil {
			s.log.Warn("额度驾驶舱用户盘配额失败", "binding", id, "err", err)
		}
		o.Set("limit", nil)
		o.Set("usage", nil)
		o.Set("free", nil)
		o.Set("status", "unknown")
		return o
	}
	o.Set("limit", intPtrOrNil(quota.Limit))
	o.Set("usage", intPtrOrNil(quota.Usage))
	o.Set("free", intPtrOrNil(quota.Free))
	o.Set("status", "ok")
	return o
}
