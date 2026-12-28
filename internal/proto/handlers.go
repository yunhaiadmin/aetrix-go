package proto

import (
	_ "embed"
	"encoding/base64"
	"net/http"
	"os"
	"strings"
)

// 本文件的每个 handler 逐个对齐 gate-shell-repo/backend/emby_server
// 的现行 Python 实现（文件头注 Python 出处）；载荷字段顺序按 Python
// dict 插入序用结构体钉死，保证逐字对拍。

// emptyItems 对齐 api._empty_items / compat 的空集结构。
type emptyItems struct {
	Items            []any `json:"Items"`
	TotalRecordCount int   `json:"TotalRecordCount"`
	StartIndex       int   `json:"StartIndex"`
}

func newEmptyItems() emptyItems {
	return emptyItems{Items: []any{}, TotalRecordCount: 0, StartIndex: 0}
}

// ---- A1 无鉴权 ----

// systemInfo 对齐 api.system_info：ServerName 走
// servers.server_display_name 口径（SystemConfig emby_server_name
// 非空 > env EMBY_SERVER_NAME > "Aetrix Media Server"，DB 读失败
// 回落不 500）；LocalAddress/WanAddress 同为 client_base_url。
type systemInfo struct {
	Id                       string `json:"Id"`
	ServerName               string `json:"ServerName"`
	Version                  string `json:"Version"`
	ProductName              string `json:"ProductName"`
	OperatingSystem          string `json:"OperatingSystem"`
	TranscodingJobs          int    `json:"TranscodingJobs"`
	LocalAddress             string `json:"LocalAddress"`
	WanAddress               string `json:"WanAddress"`
	SupportsLibraryMonitor   bool   `json:"SupportsLibraryMonitor"`
	SupportsSynchronization  bool   `json:"SupportsSynchronization"`
	StartupWizardCompleted   bool   `json:"StartupWizardCompleted"`
	HasUpdateAvailable       bool   `json:"HasUpdateAvailable"`
	CastReceiverApplications []any  `json:"CastReceiverApplications"`
	CanSelfRestart           bool   `json:"CanSelfRestart"`
	CanLaunchWebApp          bool   `json:"CanLaunchWebApp"`
	HavePendingRestart       bool   `json:"HavePendingRestart"`
	CompletedInstallations   []any  `json:"CompletedInstallations"`
}

func (s *Server) serverDisplayName(r *http.Request) string {
	if v := s.shared.ConfigString(r.Context(), "emby_server_name", ""); strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if name := s.cfg.Get("EMBY_SERVER_NAME", ""); name != "" {
		return name
	}
	return "Aetrix Media Server"
}

func (s *Server) handleSystemInfo(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	base := s.shared.ClientBaseURL(r)
	writeJSON(w, http.StatusOK, systemInfo{
		Id:                       s.shared.ServerID(),
		ServerName:               s.serverDisplayName(r),
		Version:                  serverVersion,
		ProductName:              "Emby Server",
		OperatingSystem:          "Linux",
		TranscodingJobs:          0,
		LocalAddress:             base,
		WanAddress:               base,
		SupportsLibraryMonitor:   false,
		SupportsSynchronization:  false,
		StartupWizardCompleted:   true,
		HasUpdateAvailable:       false,
		CastReceiverApplications: []any{},
		CanSelfRestart:           false,
		CanLaunchWebApp:          true,
		HavePendingRestart:       false,
		CompletedInstallations:   []any{},
	})
}

// handleEmbyRoot 对齐 api.emby_root（GET /emby）。
func (s *Server) handleEmbyRoot(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, struct {
		ProductName string `json:"ProductName"`
		Version     string `json:"Version"`
		Id          string `json:"Id"`
	}{"Emby Server", serverVersion, s.shared.ServerID()})
}

// handlePing 对齐 api.system_ping / system_ping_post：纯文本。
func (s *Server) handlePing(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeText(w, http.StatusOK, "Emby Server")
}

// handleServerDomains 对齐 api.system_ext_server_domains：恒空表。
func (s *Server) handleServerDomains(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, []any{})
}

// handleBrandingConfig 对齐 api.branding_config。
func (s *Server) handleBrandingConfig(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, struct {
		LoginDisclaimer     string `json:"LoginDisclaimer"`
		CustomCss           string `json:"CustomCss"`
		SplashscreenEnabled bool   `json:"SplashscreenEnabled"`
	}{"", "", false})
}

// handleBrandingCss 对齐 Emby/Jellyfin GET /Branding/Css：
// 返回站点自定义 CSS。本站 CustomCss 恒为空（见
// handleBrandingConfig），故回 200 + 空 text/css；此前路由
// 缺失，无条件探它的客户端（登录页样式加载）吃 404。与
// Branding/Configuration、Splashscreen 同为免鉴权——登录前
// 就要加载，且内容与 Configuration 里公开的 CustomCss 同源。
func (s *Server) handleBrandingCss(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.WriteHeader(http.StatusOK)
}

// handleLiveTVChannels 对齐 compat.livetv_channels：恒空集。
func (s *Server) handleLiveTVChannels(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, newEmptyItems())
}

// handleCultures 对齐 compat.localization_cultures：两条写死条目。
func (s *Server) handleCultures(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	type culture struct {
		Name                       string `json:"Name"`
		TwoLetterISOLanguageName   string `json:"TwoLetterISOLanguageName"`
		ThreeLetterISOLanguageName string `json:"ThreeLetterISOLanguageName"`
	}
	writeJSON(w, http.StatusOK, []culture{
		{"Chinese (Simplified)", "zh", "chi"},
		{"English", "en", "eng"},
	})
}

// handleCountries 对齐 compat.localization_countries：一条写死条目
// （TwoLetter 原样小写 "cn"，与 Python 逐字一致，不做规范化）。
func (s *Server) handleCountries(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, []struct {
		Name                       string `json:"Name"`
		TwoLetterISOLanguageName   string `json:"TwoLetterISOLanguageName"`
		ThreeLetterISOLanguageName string `json:"ThreeLetterISOLanguageName"`
	}{{"China", "cn", "CHN"}})
}

// handleRoutingMap 对齐 compat.default_routing_map。
func (s *Server) handleRoutingMap(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, struct {
		Routes []any `json:"Routes"`
	}{[]any{}})
}

// handleMediaBackupStatus 对齐 compat.media_backup_status。
func (s *Server) handleMediaBackupStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, struct {
		Status string `json:"Status"`
	}{"Disabled"})
}

// handleSwagger 对齐 compat.swagger_json。
func (s *Server) handleSwagger(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, struct {
		Swagger string `json:"swagger"`
		Info    struct {
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"info"`
		Paths struct{} `json:"paths"`
	}{Swagger: "2.0", Info: struct {
		Title   string `json:"title"`
		Version string `json:"version"`
	}{"Emby", serverVersion}, Paths: struct{}{}})
}

// handleQuickConnect 对齐 compat.quickconnect_info。
func (s *Server) handleQuickConnect(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, struct {
		Available bool   `json:"Available"`
		State     string `json:"State"`
	}{false, "Unavailable"})
}

// handleUsersPublic 对齐 api.users_public：恒空表（隐私口径）。
func (s *Server) handleUsersPublic(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, []any{})
}

// ---- A1 需鉴权 ----

// handleSystemEndpoint 对齐 compat.system_endpoint。
func (s *Server) handleSystemEndpoint(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, struct {
		IsLocal     bool `json:"IsLocal"`
		IsInNetwork bool `json:"IsInNetwork"`
	}{true, true})
}

// handleEmptyList 对齐 compat 的 parental_ratings / plugins /
// scheduled_tasks：恒空表。
func (s *Server) handleEmptyList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, []any{})
}

// handleEmptyItems 对齐 compat.activity_log（_empty_items 形状）。
func (s *Server) handleEmptyItems(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, newEmptyItems())
}

// handleAdditionalParts 回空数组：本站无多段拼片（AdditionalParts）
// 概念，客户端探测该端点时回 [] 而非 404，避免误判条目损坏/重试。
func (s *Server) handleAdditionalParts(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, []any{})
}

// logoFallbackPNG 是 compat.branding_logo 的 1x1 透明 PNG 兜底
// （与 Python 的 _LOGO_FALLBACK_PNG_B64 逐字节一致）。
var logoFallbackPNG, _ = base64.StdEncoding.DecodeString(
	"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk" +
		"+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")

// brandingLogoPNG 是内嵌的服务器头像（512x512 PNG，彩虹三角＋
// 熊猫，与 TG 头像 avatar-light.png 同图、由其下采样生成）。
// 单容器生产形态下工作目录里没有 user_frontend/public/
// favicon.ico、BRANDING_LOGO_FILE 也未配，旧逻辑恒回 1x1
// 透明图，第三方客户端资源库里本站显示 Emby 默认绿图标
// （2026-12-11 用户截图）。内嵌进二进制后头像不依赖部署
// 文件位置，任何形态都发得出真图。
//
//go:embed assets/branding-logo.png
var brandingLogoPNG []byte

// handleBrandingLogo 对齐 compat.branding_logo 并补内嵌兜底：
// 配了台标文件（BRANDING_LOGO_FILE / 工作目录 favicon.ico）
// 且读得到则发其字节（image/x-icon，现行行为不变）；否则发
// 内嵌 logo（image/png）；内嵌图也不可用时才回 1x1 透明
// PNG（理论上不会发生，保留防线）。
func (s *Server) handleBrandingLogo(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if s.logoFile != "" {
		if data, err := os.ReadFile(s.logoFile); err == nil {
			w.Header().Set("Content-Type", "image/x-icon")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
	}
	writeBrandingLogoPNG(w)
}

// handleBrandingSplashscreen 对齐 Jellyfin GET
// /Branding/Splashscreen（加载图登录前展示，免鉴权）：发同一
// 张内嵌 logo。此前路由缺失，无条件探它的客户端吃 404；
// Branding/Configuration 的 SplashscreenEnabled 保持 false，
// 不让守规矩的客户端把方图拉伸成加载背景。
func (s *Server) handleBrandingSplashscreen(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeBrandingLogoPNG(w)
}

func writeBrandingLogoPNG(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "image/png")
	w.WriteHeader(http.StatusOK)
	if len(brandingLogoPNG) > 0 {
		_, _ = w.Write(brandingLogoPNG)
		return
	}
	_, _ = w.Write(logoFallbackPNG)
}

// emptyDanmuXML 是合法空弹幕文档（实现见 danmu.go）。
const emptyDanmuXML = `<?xml version="1.0" encoding="utf-8"?><i></i>`
