// bridge_s5.go —— 第 5 步 S5（PlaybackInfo＋播放门禁＋play_sign
// 签发）的导出桥：把 readapi 内部的媒体源组装、签名构造、配置热读
// 以 S5 需要的形态导出给 internal/proto。全部是既有实现的薄包装，
// 不改变 S1–S4 任何端点行为（横切只许一套：DTO 与签名构造仍只有
// mediasource.go / fill.go / playsign 这一份实现）。
package readapi

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/playsign"
)

// APIKeyFor 导出 apiKeyFor（_api_key_for）：回显请求里带的 Emby
// 令牌原文；JWT 与签名轨不回显。
func (s *Server) APIKeyFor(r *http.Request) string { return s.apiKeyFor(r) }

// panelRemovedEnv 是 integrations/store.py 的 PANEL_REMOVED_SWITCHES
// 中与播放面有关的键 → env 名映射。Python 读口径（store.get_value /
// read_values 的 _apply_switch_env）：env 显式设置且非空即接管，
// 其次 SystemConfig 行，再次消费方默认。readapi store 的
// GetValueCtx 不做这层覆盖，S5 的执法面经 ExactConfigValue 补齐。
var panelRemovedEnv = map[string]string{
	"hotlink_protection_enabled": "HOTLINK_PROTECTION_ENABLED",
	"drive_direct_play_enabled":  "DRIVE_DIRECT_PLAY_ENABLED",
	// S6：失败锁定的 enabled 开关（ratelimit.login_lockout_config
	// 经 store.switch_env_value 读同一映射）。
	"login_lockout_enabled": "LOGIN_LOCKOUT_ENABLED",
}

// PanelRemovedEnvValue 对齐 store.switch_env_value：键在已摘面板
// 映射内且 env 显式设置（去空白后非空）→ 返回 env 原文；否则
// ok=false（消费方回落 DB 行值）。供直查 DB 的消费方（S6 锁定
// 配置 5 键直查、不走热读缓存）补 env 接管这一层。
func (s *Server) PanelRemovedEnvValue(key string) (string, bool) {
	envName, ok := panelRemovedEnv[key]
	if !ok {
		return "", false
	}
	v := os.Getenv(envName)
	if strings.TrimSpace(v) == "" {
		return "", false
	}
	return v, true
}

// ExactConfigValue 对齐 store.get_value 的完整读口径：已摘面板键先
// 看 env 接管，其余走 SystemConfig 热读（60 秒 TTL，与 Python
// get_value 同口径）；行不存在回 def，行存在即用行值（哪怕空串）。
func (s *Server) ExactConfigValue(ctx context.Context, key, def string) string {
	if envName, ok := panelRemovedEnv[key]; ok {
		if v := os.Getenv(envName); strings.TrimSpace(v) != "" {
			return v
		}
	}
	if v, found := s.store.GetValueCtx(ctx, key); found {
		return v
	}
	return def
}

// ExactConfigValueErr 是 ExactConfigValue 的错误透传版：行不存在回
// def 且 err=nil（与旧口径一致）；DB 读失败回 error。门禁判定等
// fail-closed 路径必须用本变体——冷缓存＋DB 抖动时旧口径把“读失败”
// 与“行不存在”都坍缩成 def，配额缺省 nil 会被当成“无限额”放行
// （批 10 #239 第 8 项）。
func (s *Server) ExactConfigValueErr(ctx context.Context, key, def string) (string, error) {
	if envName, ok := panelRemovedEnv[key]; ok {
		if v := os.Getenv(envName); strings.TrimSpace(v) != "" {
			return v, nil
		}
	}
	if v, found, err := s.store.GetValueCtxErr(ctx, key); err != nil {
		return "", err
	} else if found {
		return v, nil
	}
	return def, nil
}

// HotlinkEnabledExact 对齐 play_sign.hotlink_enabled（经 store 热读
// ＋env 接管）：默认开；真值集 true/1/yes/on（大小写不敏感、去空白）。
func (s *Server) HotlinkEnabledExact(ctx context.Context) bool {
	raw := s.ExactConfigValue(ctx, "hotlink_protection_enabled", "true")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on":
		return true
	}
	return false
}

// DriveDirectPlayEnabled 对齐 playback_strategy.drive_direct_play_
// enabled：env 接管优先，否则直查 system_configs（不走 60 秒热读
// 缓存——管理端保存后出流节点立即生效），默认开；读到的值不在
// {0,false,no,off} 即开（空串视为开，与缺省回 "true" 一致）。
func (s *Server) DriveDirectPlayEnabled(ctx context.Context) bool {
	raw := ""
	if v := os.Getenv("DRIVE_DIRECT_PLAY_ENABLED"); strings.TrimSpace(v) != "" {
		raw = v
	} else if v, found := s.store.GetValueDirect(ctx, "drive_direct_play_enabled"); found {
		raw = v
	} else {
		raw = "true"
	}
	raw = strings.ToLower(strings.TrimSpace(raw))
	switch raw {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// DirectBoolConfig 直查 system_configs 的布尔开关读法（不走 60 秒热读
// 缓存）：用于管理端可热切换的播放策略键（drive_relay_enabled /
// mount_direct_play_enabled），保证管理员保存后出流节点立即生效。
// def / emptyIsFalse 语义与 StoreBoolConfig 相同。
func (s *Server) DirectBoolConfig(ctx context.Context, key string, def bool, emptyIsFalse bool) bool {
	raw, found := s.store.GetValueDirect(ctx, key)
	if !found {
		if def {
			raw = "true"
		}
	}
	raw = strings.ToLower(strings.TrimSpace(raw))
	switch raw {
	case "0", "false", "no", "off":
		return false
	case "":
		return !emptyIsFalse && def
	}
	return true
}

// StoreBoolConfig 对齐 playback_strategy 的同族读法（drive_relay /
// byos_direct_gray / usercopy_quota_relay_fallback）：get_value 热读
// 后按各自缺省与假值集判定。def 与 falseWords 由调用方按 Python
// 原文传入（relay/gray：默认关、假值集含空串；quota fallback：
// 默认开、假值集不含空串——空串走 get_value 缺省回默认）。
func (s *Server) StoreBoolConfig(ctx context.Context, key string, def bool, emptyIsFalse bool) bool {
	raw := ""
	if v, found := s.store.GetValueCtx(ctx, key); found {
		raw = v
	} else if def {
		raw = "true"
	}
	raw = strings.ToLower(strings.TrimSpace(raw))
	switch raw {
	case "0", "false", "no", "off":
		return false
	case "":
		return !emptyIsFalse && def
	}
	return true
}

// MediaSourceBase 对齐 playback_info 里的基础体构建：
// _media_source(item, base, api_key="", db, user=user)——不合成流、
// 字幕 DeliveryUrl 以 "?api_key=" 结尾（凭据由调用方按本次请求补）。
// readapi 的 streamDTO 在 apiKey/authQs 皆空时不拼查询串，这里按
// Python 的 f"?{auth_qs or f'api_key={api_key}'}" 口径补回尾巴。
func (s *Server) MediaSourceBase(ctx context.Context, user *User, it *Item, base string) M {
	// 不做列表预取：mediaSource 只需 streamsOf/winningSegments/
	// relation 三处单查，列表预取的五分支（UMD/关系/计数/未看/
	// 演员）对单条基础体全是浪费往返（PlaybackInfo p50 主因之一）。
	dc := s.newDtoCtx(ctx, user)
	src := dc.mediaSource(it, base, "", "", false)
	if streams, ok := src["MediaStreams"].([]any); ok {
		for _, raw := range streams {
			st, ok := raw.(M)
			if !ok {
				continue
			}
			du, _ := st["DeliveryUrl"].(string)
			if du != "" && !strings.Contains(du, "?") {
				st["DeliveryUrl"] = du + "?api_key="
			}
		}
	}
	return src
}

// SignedStreamURL 对齐 _signed_local_stream_url（唯一构造点）：
// 返回 (url, exp, sign)；withSign=false 时后两项为 0/""。
// 签名经 playsign 纯计算签发（TTL 按条目时长，旋钮热读）。
func (s *Server) SignedStreamURL(ctx context.Context, user *User, it *Item, base, apiKey string, withSign bool) (string, int64, string) {
	// 只需 runTimeTicks：条目自带时长零查询，episode 回退才懒查
	// series 关系行；列表预取在此纯浪费。
	dc := s.newDtoCtx(ctx, user)
	var sign string
	var exp int64
	signedQs := ""
	if withSign && user != nil {
		ttl := playsign.TTLForRuntime(dc.runTimeTicks(it)/10000000,
			playsign.RuntimeKnobs(s.store))
		sign, exp = playsign.Issue(s.secret, user.ID, it.GUID, ttl,
			nowWall().Unix())
		signedQs = "&uid=" + strconv.FormatInt(user.ID, 10) +
			"&exp=" + strconv.FormatInt(exp, 10) + "&sign=" + sign
	}
	keyQs := ""
	if apiKey != "" {
		keyQs = "&api_key=" + apiKey
	}
	suffix := directStreamSuffix(containerOf(it))
	url := base + "/emby/Videos/" + it.GUID + "/stream" + suffix +
		"?static=true&MediaSourceId=" + it.GUID + keyQs + signedQs
	return url, exp, sign
}

// VerifyPlaySign 对齐 play_sign.verify_play_sign（经常量时间比对）。
func (s *Server) VerifyPlaySign(uidRaw, guid, expRaw, sign string) bool {
	return playsign.Verify(s.secret, uidRaw, guid, expRaw, sign,
		nowWall().Unix())
}

// IssuePlaySign 现签一份（详情/清单面的 _url_auth_qs 同口径）：
// 返回 (sign, exp)。纯计算＋旋钮热读，无 DB 往返写。
func (s *Server) IssuePlaySign(userID int64, guid string, runtimeSeconds int64) (string, int64) {
	ttl := playsign.TTLForRuntime(runtimeSeconds,
		playsign.RuntimeKnobs(s.store))
	return playsign.Issue(s.secret, userID, guid, ttl, nowWall().Unix())
}

// RunTimeTicksOf 导出 dtoCtx.runTimeTicks（_run_time_ticks）。
func (s *Server) RunTimeTicksOf(ctx context.Context, it *Item) int64 {
	dc := s.newDtoCtx(ctx, nil)
	return dc.runTimeTicks(it)
}

// EffectiveBitrateOf 导出 effectiveBitrate（_effective_bitrate）。
func (s *Server) EffectiveBitrateOf(it *Item) *int64 { return effectiveBitrate(it) }

// VersionGroupItemsOf 导出 dtoCtx.versionGroupItems
// （_version_group_items）：同组全部活行（含本体）。
func (s *Server) VersionGroupItemsOf(ctx context.Context, it *Item) []*Item {
	// versionGroupItems 自带同组查询，列表预取不喂它任何输入。
	dc := s.newDtoCtx(ctx, nil)
	return dc.versionGroupItems(it)
}

// CachedConfigValue 导出 store 热读（60 秒 TTL）：行存在回
// (value,true)，不存在回 ("",false)。供 proto 门禁配置读走
// 同一热缓存，不再每请求直查 system_configs。
func (s *Server) CachedConfigValue(ctx context.Context, key string) (string, bool) {
	return s.store.GetValueCtx(ctx, key)
}
