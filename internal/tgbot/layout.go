// layout.go 对齐 tg_bot/layout.py：卡片版式骨架（标题行、信息行、
// 卡片组装、caption 上限、主界面按钮行）与品牌图路径解析。
package tgbot

import (
	"os"
	"path/filepath"
	"strings"
)

// CaptionLimit 是 Telegram sendPhoto/editMessageCaption 的
// caption 上限（layout.CAPTION_LIMIT）。
const CaptionLimit = 1024

// HomeCallback 主界面回调数据（layout.HOME_CALLBACK）。
const HomeCallback = "menu:main"

// btn 构造一个 inline 按钮（字段序 text → callback_data / url，
// 与 Python dict 字面量一致；JSON 对拍按解析形态比对）。
func btn(text string, kv ...any) map[string]any {
	m := map[string]any{"text": text}
	for i := 0; i+1 < len(kv); i += 2 {
		if k, ok := kv[i].(string); ok {
			m[k] = kv[i+1]
		}
	}
	return m
}

func cbBtn(text, data string) map[string]any { return btn(text, "callback_data", data) }
func urlBtn(text, url string) map[string]any { return btn(text, "url", url) }

func markup(rows ...[]map[string]any) map[string]any {
	kb := make([]any, 0, len(rows))
	for _, r := range rows {
		row := make([]any, 0, len(r))
		for _, b := range r {
			row = append(row, b)
		}
		kb = append(kb, row)
	}
	return map[string]any{"inline_keyboard": kb}
}

// Title 对齐 layout.title：▎<b>标题</b>＋可选用户名后缀（转义后）。
func Title(text string, username *string) string {
	suffix := ""
	if username != nil && *username != "" {
		suffix = escAny(*username)
	}
	return "▎<b>" + text + "</b>" + suffix
}

// Row 对齐 layout.row：· emoji <b>标签</b> | 值。
func Row(emoji, label string, value any) string {
	return "· " + emoji + " <b>" + label + "</b> | " + pyStr(value)
}

// Card 对齐 layout.card：标题＋信息行＋可选说明行（空行分隔）。
func Card(titleLine string, rows []string, notes ...string) string {
	lines := []string{titleLine}
	lines = append(lines, rows...)
	if len(notes) > 0 {
		lines = append(lines, "")
		lines = append(lines, notes...)
	}
	return strings.Join(lines, "\n")
}

// CaptionFits 对齐 layout.caption_fits（按码点数）。
func CaptionFits(text string) bool {
	return len([]rune(text)) <= CaptionLimit
}

// HomeRow 对齐 layout.home_row：整行返回主界面按钮。
func HomeRow(texts ...string) []map[string]any {
	text := "♻️ 主界面"
	if len(texts) > 0 {
		text = texts[0]
	}
	return []map[string]any{cbBtn(text, HomeCallback)}
}

// BackMarkup 对齐 layout.back_markup。
func BackMarkup(texts ...string) map[string]any {
	return markup(HomeRow(texts...))
}

// AppendHomeRow 对齐 layout.append_home_row：末尾追加主界面行
// （已有则不重复）。
func AppendHomeRow(m map[string]any, texts ...string) map[string]any {
	text := "♻️ 主界面"
	if len(texts) > 0 {
		text = texts[0]
	}
	var rows [][]map[string]any
	if m != nil {
		if kb, ok := m["inline_keyboard"].([]any); ok {
			for _, r := range kb {
				if rowArr, ok := r.([]any); ok {
					row := make([]map[string]any, 0, len(rowArr))
					for _, b := range rowArr {
						if bm, ok := b.(map[string]any); ok {
							row = append(row, bm)
						}
					}
					rows = append(rows, row)
				}
			}
		}
	}
	found := false
	for _, r := range rows {
		for _, b := range r {
			if b["callback_data"] == HomeCallback {
				found = true
			}
		}
	}
	if !found {
		rows = append(rows, HomeRow(text))
	}
	return markup(rows...)
}

// ---- 品牌图（layout.BRAND_IMAGE / panel_image） ----

// BrandImagePath 解析品牌图路径：Python 侧是 tg_bot/assets/
// aetrix-card.png（随源码仓）。Go 侧按约定搜索：环境变量直指 →
// AETRIX_TG_ASSETS_DIR → 部署约定位 → 工作目录相对位；都找不到
// 回空串（发送层据此回退纯文本，与 Python 文件缺失时 open 失败
// 回退同效）。
func BrandImagePath() string {
	if v := os.Getenv("AETRIX_TG_BRAND_IMAGE"); v != "" {
		if isFile(v) {
			return v
		}
	}
	var candidates []string
	if d := os.Getenv("AETRIX_TG_ASSETS_DIR"); d != "" {
		candidates = append(candidates, filepath.Join(d, "aetrix-card.png"))
	}
	candidates = append(candidates,
		"/usr/local/share/aetrix/tg-assets/aetrix-card.png",
		"backend/tg_bot/assets/aetrix-card.png",
		"assets/aetrix-card.png",
	)
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates,
			filepath.Join(filepath.Dir(exe), "tg-assets", "aetrix-card.png"),
			filepath.Join(filepath.Dir(exe), "..", "share", "aetrix", "tg-assets", "aetrix-card.png"),
		)
	}
	for _, c := range candidates {
		if isFile(c) {
			return c
		}
	}
	return ""
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// PanelImage 对齐 layout.panel_image：专属图在则用它，否则品牌图
// （品牌图也缺失回空串，发送层回退纯文本）。
func PanelImage(override *string) string {
	if override != nil && isFile(*override) {
		return *override
	}
	return BrandImagePath()
}
