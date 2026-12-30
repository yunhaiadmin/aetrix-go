package biz

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/playsign"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是 api/user.py 的设备/诊断小面（G2）：emby/devices
// 列表与移除、stream-ranges、network-info。network_info.py
// 的纯函数（mask_ip / region_label）一并移植。

var countryAreas = map[string]string{
	"CN": "中国", "HK": "中国香港", "MO": "中国澳门", "TW": "中国台湾",
	"SG": "东南亚", "MY": "东南亚", "TH": "东南亚", "VN": "东南亚",
	"ID": "东南亚", "PH": "东南亚", "KH": "东南亚", "MM": "东南亚",
	"LA": "东南亚", "BN": "东南亚",
	"JP": "日本", "KR": "韩国",
	"IN": "南亚", "PK": "南亚", "BD": "南亚",
	"US": "北美", "CA": "北美", "MX": "北美",
	"GB": "欧洲", "DE": "欧洲", "FR": "欧洲", "NL": "欧洲",
	"IT": "欧洲", "ES": "欧洲", "SE": "欧洲", "CH": "欧洲", "RU": "欧洲",
	"TR": "西亚", "AE": "西亚", "SA": "西亚", "IL": "西亚",
	"AU": "大洋洲", "NZ": "大洋洲",
	"BR": "南美", "AR": "南美", "CL": "南美",
	"ZA": "非洲", "EG": "非洲", "NG": "非洲",
}

// maskIP 对齐 network_info.mask_ip：IPv4 保留前两段（按原始
// 文本切分），IPv6 exploded 保留前两组；解析失败回 nil。
func maskIP(ip string) any {
	if ip == "" {
		return nil
	}
	text := strings.TrimSpace(ip)
	addr := net.ParseIP(text)
	if addr == nil {
		return nil
	}
	if addr.To4() != nil {
		parts := strings.Split(text, ".")
		if len(parts) < 2 {
			return nil
		}
		return parts[0] + "." + parts[1] + ".**.**"
	}
	// Python 用 exploded（全展开）形态取前两组。
	exploded := explodeIPv6(addr)
	if exploded == nil {
		return nil
	}
	return exploded[0] + ":" + exploded[1] + ":**:**"
}

func explodeIPv6(addr net.IP) []string {
	b := addr.To16()
	if b == nil {
		return nil
	}
	groups := make([]string, 8)
	for i := 0; i < 8; i++ {
		groups[i] = strconv.FormatUint(uint64(b[i*2])<<8|uint64(b[i*2+1]), 16)
	}
	return groups
}

// regionLabel 对齐 network_info.region_label：code 须 2 字符
// 全 alpha（Python str.isalpha 含 Unicode 字母；CF 头实际为
// ASCII，此处以 unicode 字母判定对齐）。
func regionLabel(code string) any {
	if code == "" {
		return nil
	}
	code = strings.ToUpper(strings.TrimSpace(code))
	runes := []rune(code)
	if len(runes) != 2 {
		return nil
	}
	for _, r := range runes {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' ||
			(r >= 0x4E00 && r <= 0x9FFF)) {
			// Python isalpha 覆盖全部 Unicode 字母，这里只近似
			// 常见范围；CF-IPCountry 恒为 ASCII 两字母，实际
			// 输入无差异。
			if !isUnicodeLetter(r) {
				return nil
			}
		}
	}
	if area, ok := countryAreas[code]; ok {
		return code + " / " + area
	}
	return code
}

func isUnicodeLetter(r rune) bool {
	return (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') ||
		(r >= 0x00C0 && r <= 0x024F) || (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3040 && r <= 0x30FF) || (r >= 0x0400 && r <= 0x04FF)
}

// deviceOnlineWindow 在线判定窗口：last_seen_at 由鉴权路径节流
// 300 秒刷新（touchDevice），窗口取其两倍，活跃设备不会闪断；
// 超出窗口前端显示最后活跃相对时间。
const deviceOnlineWindow = 10 * time.Minute

func deviceOnline(lastSeen *time.Time, blocked bool, now time.Time) bool {
	if blocked || lastSeen == nil {
		return false
	}
	return now.Sub(*lastSeen) < deviceOnlineWindow
}

// ---- 端点 ----

func (s *Server) hEmbyDevices(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	devices, err := s.listDevices(ctx, s.pool, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	limit := s.deviceLimit(ctx, s.pool)
	autoEvict := s.deviceAutoEvict(ctx, s.pool)
	now := nowNaive()
	cutoff := now.AddDate(0, 0, -30)
	items := []any{}
	activeCount := 0
	for _, d := range devices {
		dto := deviceDTO(d)
		// is_online_recent 是「30 天内活跃」的有效设备口径（计数用），
		// 不是在线状态；在线单独下发 is_online（见 deviceOnline）。
		online := !d.IsBlocked && (d.LastSeenAt == nil || !d.LastSeenAt.Before(cutoff))
		dto.Set("is_online_recent", online)
		dto.Set("is_online", deviceOnline(d.LastSeenAt, d.IsBlocked, now))
		if online {
			activeCount++
		}
		items = append(items, dto)
	}
	out := newPyObj()
	out.Set("limit", PyNum{Raw: itoa64(limit)})
	out.Set("count", PyNum{Raw: itoa64(int64(len(items)))})
	out.Set("active_count", PyNum{Raw: itoa64(int64(activeCount))})
	if limit != 0 {
		remaining := limit - int64(activeCount)
		if remaining < 0 {
			remaining = 0
		}
		out.Set("remaining", PyNum{Raw: itoa64(remaining)})
	} else {
		out.Set("remaining", nil)
	}
	out.Set("auto_evict", autoEvict)
	out.Set("active_days", PyNum{Raw: "30"})
	out.Set("devices", items)
	writeJSON(w, 200, out)
}

func (s *Server) hEmbyDeviceDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	done, err := s.removeDevice(ctx, nil, user.ID, params["device_id"], true)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !done {
		writeDetail(w, 404, "设备不存在")
		return
	}
	// 移除的是网页专用图片鉴权令牌所在设备：本浏览器里的图片鉴权 Cookie 一并清除。
	if params["device_id"] == webPortalDeviceIDBiz {
		webauth.ClearImageCookie(w, r)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "设备已移除，对应客户端需重新登录")
	writeJSON(w, 200, out)
}

func (s *Server) hStreamRanges(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	itemID, ok := requireQuery(w, r, "item_id")
	if !ok {
		return
	}
	expRaw, ok := requireQuery(w, r, "exp")
	if !ok {
		return
	}
	exp, ok := parseIntParam(w, expRaw, []any{"query", "exp"})
	if !ok {
		return
	}
	sign, ok := requireQuery(w, r, "sign")
	if !ok {
		return
	}
	_ = ctx
	if !playsign.Verify(s.secret, itoa64(user.ID), itemID, strconv.FormatInt(exp, 10), sign, time.Now().Unix()) {
		writeDetail(w, 403, "播放签名无效")
		return
	}
	out := newPyObj()
	out.Set("item_id", itemID)
	out.Set("ranges", recentStreamRanges(sign))
	writeJSON(w, 200, out)
}

// recentStreamRanges 对齐 streaming.recent_stream_ranges：
// 记录缓冲在出流进程内（Python 单体同进程、Go 分进程时本
// 进程无记录——见规格 §14 的分进程口径）。biz 进程内缓冲由
// recordStreamRange 写入（当前无 biz 内出流点，恒空）。
func recentStreamRanges(sign string) []any {
	if sign == "" {
		return []any{}
	}
	streamRangeMu.Lock()
	defer streamRangeMu.Unlock()
	buf := streamRangeRecent[sign]
	out := make([]any, 0, len(buf))
	out = append(out, buf...)
	return out
}

var (
	streamRangeMu     sync.Mutex
	streamRangeRecent = map[string][]any{}
)

// recordStreamRange 镜像 _record_stream_range 的缓冲段（每
// sign 最近 3 笔、键上限 512 先入先出淘汰）。
func recordStreamRange(sign string, entry *PyObj) {
	if sign == "" {
		return
	}
	streamRangeMu.Lock()
	defer streamRangeMu.Unlock()
	buf := streamRangeRecent[sign]
	if buf == nil {
		if len(streamRangeRecent) >= 512 {
			for k := range streamRangeRecent {
				delete(streamRangeRecent, k)
				break
			}
		}
		buf = []any{}
	}
	buf = append(buf, entry)
	if len(buf) > 3 {
		buf = buf[len(buf)-3:]
	}
	streamRangeRecent[sign] = buf
}

func (s *Server) hNetworkInfo(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentUser(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	out := newPyObj()
	out.Set("ip_masked", maskIP(s.clientIPFull(r)))
	out.Set("region", regionLabel(r.Header.Get("Cf-Ipcountry")))
	out.Set("operator", nil)
	writeJSON(w, 200, out)
}
