package biz

import "strings"

// accessguard_page.go 是 access_guard.render_block_page 的逐字
// 移植（自包含提示页：不引任何外部资源；浅/深色跟随系统）。

var accessGuardTones = map[string][2]string{
	"ua_blocked":         {"访问受限", "你的客户端已被本站屏蔽"},
	"ua_not_allowed":     {"访问受限", "当前客户端不在允许访问的名单内"},
	"region_blocked":     {"访问受限", "当前所在地区已被本站屏蔽"},
	"region_not_allowed": {"访问受限", "当前所在地区不在本站允许访问的范围内"},
	"unavailable":        {"访问受限", "当前请求无法处理"},
}

const accessGuardBlockCSS = `
*,*::before,*::after{box-sizing:border-box}
html,body{margin:0;padding:0}
body{
  min-height:100vh;display:flex;align-items:center;justify-content:center;
  padding:24px;background:#e9edf1;color:#1f2328;
  font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC",
    "Hiragino Sans GB","Microsoft YaHei",sans-serif;
  -webkit-font-smoothing:antialiased;line-height:1.6;
}
.card{
  width:100%;max-width:30rem;background:#fff;border:1px solid #98a2ad;
  border-radius:14px;padding:32px 28px;text-align:center;
  box-shadow:0 1px 3px rgba(31,35,40,.08);
}
.badge{
  display:inline-flex;align-items:center;justify-content:center;
  width:52px;height:52px;border-radius:50%;margin-bottom:18px;
  background:#fff4e5;color:#8a5a00;border:1px solid #cf9440;
}
.badge svg{width:26px;height:26px}
h1{margin:0 0 8px;font-size:1.25rem;font-weight:650;letter-spacing:.01em}
p.lead{margin:0 0 20px;color:#57606a;font-size:.95rem}
.note{
  margin:0;padding:12px 14px;border-radius:10px;font-size:.85rem;
  background:#f1f4f7;border:1px solid #a2acb8;color:#57606a;text-align:left;
}
.site{margin-top:22px;font-size:.8rem;color:#57606a}
code{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.85em}
/* 深色：跟随系统，与用户端 aurora 主题的观感保持一致 */
@media (prefers-color-scheme:dark){
  body{background:#0d1117;color:#e6edf3}
  .card{background:#1b222d;border-color:#4a525c;box-shadow:none}
  .badge{background:#2a2110;color:#e3b341;border-color:#7a5a1c}
  p.lead{color:#9aa5b1}
  .note{background:#11161d;border-color:#4d5560;color:#9aa5b1}
  .site{color:#9aa5b1}
}
/* 窄屏：手机上把留白收一点，避免一张卡片上下都是空的 */
@media (max-width:480px){
  body{padding:16px;align-items:flex-start}
  .card{padding:26px 20px;margin-top:8vh;border-radius:12px}
  .badge{width:44px;height:44px;margin-bottom:14px}
  h1{font-size:1.1rem}
}
@media (prefers-reduced-motion:no-preference){
  .card{animation:rise .28s ease-out both}
}
@keyframes rise{from{opacity:0;transform:translateY(8px)}to{opacity:1;transform:none}}
`

const accessGuardIcon = `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="10"/><path d="M4.9 4.9l14.2 14.2"/><path d="M12 8v5"/><path d="M12 16.5h.01"/></svg>`

// renderAccessGuardBlockPage 对齐 render_block_page（转义走本包
// 既有 pyHTMLEscape，与 Python html.escape(quote=True) 一致）。
func renderAccessGuardBlockPage(siteName, reason, message string) string {
	tone, ok := accessGuardTones[reason]
	if !ok {
		tone = accessGuardTones["unavailable"]
	}
	title, lead := tone[0], tone[1]
	site := siteName
	if site == "" {
		site = "本站"
	}
	siteEsc := pyHTMLEscape(site)
	note := message
	if note == "" {
		note = reason
	}
	if note == "" {
		note = "策略限制"
	}
	var b strings.Builder
	b.WriteString("<!doctype html>\n")
	b.WriteString(`<html lang="zh-CN"><head><meta charset="utf-8">`)
	b.WriteString(`<meta name="viewport" content="width=device-width,initial-scale=1">`)
	b.WriteString(`<meta name="robots" content="noindex,nofollow">`)
	b.WriteString("<title>" + pyHTMLEscape(title) + " · " + siteEsc + "</title>")
	b.WriteString("<style>" + accessGuardBlockCSS + "</style></head><body>")
	b.WriteString(`<main class="card">`)
	b.WriteString(`<div class="badge">` + accessGuardIcon + "</div>")
	b.WriteString("<h1>" + pyHTMLEscape(lead) + "</h1>")
	b.WriteString(`<p class="lead">如果这是误判，请联系站点管理员处理。</p>`)
	b.WriteString(`<p class="note">拦截原因：<code>` + pyHTMLEscape(note) + "</code></p>")
	b.WriteString(`<p class="site">` + siteEsc + "</p>")
	b.WriteString("</main></body></html>")
	return b.String()
}
