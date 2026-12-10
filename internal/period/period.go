// Package period 是流量周期唯一口径（批 8b，§4 H6）。
//
// 此前周期在三处各算一份、时区基底打架：门禁
// internal/proto/s5_quota.go 用 time.Local、展示
// internal/biz/econ_traffic_read.go 用 time.UTC、记账
// internal/proto/s7_gates.go 用 time.Now() 的 UTC 日期；容器 TZ=UTC
// 时锚点日前后 8 小时窗口内三处算出的周期不一致（“页面显示还有
// 流量却播不了”或反向）。自本批起周期只由这里算：锚点日逐月滚动、
// 月末钳制、时区基底一律 Asia/Shanghai，与进程 time.Local / 容器
// TZ 无关。本包只依赖标准库，避免 import 环。
package period

import (
	"log/slog"
	"sync"
	"time"
)

// shanghaiZone 是全站周期口径的唯一时区基底。
const shanghaiZone = "Asia/Shanghai"

// loadLocation 加载指定 IANA 时区；tzdata 缺失时记一条 Error 日志
// 并回退 UTC，绝不静默回退（H7 同源问题：此前 8+ 处 LoadLocation
// 回退全部静默）。
func loadLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		slog.Default().Error("period: timezone data unavailable, falling back to UTC",
			"zone", name, "error", err)
		return time.UTC
	}
	return loc
}

var shanghaiLoc = sync.OnceValue(func() *time.Location { return loadLocation(shanghaiZone) })

// Location 返回上海时区（加载一次；tzdata 缺失时回退 UTC 并记日志）。
func Location() *time.Location {
	return shanghaiLoc()
}

// Bounds 对齐 traffic_quota.period_bounds：锚点日逐月滚动、钳月末。
// ref 按上海墙钟日期解读（与调用方传入的时区/容器 TZ 无关）：
//   - anchorDay 超出 1..31 时钳制到边界；
//   - 当月锚点日已过 ref 所在上海日期时，周期起于上月锚点日；
//   - 返回 [本周期起, 下周期起)，均为上海零点。
func Bounds(anchorDay int, ref time.Time) (time.Time, time.Time) {
	loc := Location()
	anchor := anchorDay
	if anchor < 1 {
		anchor = 1
	}
	if anchor > 31 {
		anchor = 31
	}
	anchorIn := func(y int, m time.Month) time.Time {
		last := time.Date(y, m+1, 0, 0, 0, 0, 0, loc).Day()
		d := anchor
		if d > last {
			d = last
		}
		return time.Date(y, m, d, 0, 0, 0, 0, loc)
	}
	inSH := ref.In(loc)
	refDay := time.Date(inSH.Year(), inSH.Month(), inSH.Day(), 0, 0, 0, 0, loc)
	cur := anchorIn(inSH.Year(), inSH.Month())
	if cur.After(refDay) {
		y, m := inSH.Year(), inSH.Month()-1
		if m < 1 {
			m = 12
			y--
		}
		cur = anchorIn(y, m)
	}
	y, m := cur.Year(), cur.Month()+1
	if m > 12 {
		m = 1
		y++
	}
	return cur, anchorIn(y, m)
}
