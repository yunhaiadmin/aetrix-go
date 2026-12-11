// Package clockutil 放上海自然日口径的时间小工具（批 13a：
// biz/seeksvc 两份 todayStartUTCNaive 合一）。
package clockutil

import "time"

var shanghaiLoc = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()

// TodayStartUTCNaive 返回上海自然日 00:00 换算成的 UTC 时刻。
// tzdata 缺失时回落固定 +8（seeksvc 旧口径；biz 旧口径回落
// UTC，tzdata 在场时两口径结果逐字相同）。
func TodayStartUTCNaive() time.Time {
	now := time.Now().In(shanghaiLoc)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, shanghaiLoc)
	return start.UTC()
}
