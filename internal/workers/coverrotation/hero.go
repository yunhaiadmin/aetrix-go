package coverrotation

// hero.go —— 拼贴 hero 候选、同轮跨库去重与 hero 指纹（2026-12-29 方案 B）。
//
// 每轮每日换组前按库 id 升序为每个库规划一张 hero（横图优先、无横图
// 回落海报），并维护本轮已用 hero 集合（按条目 id 与规范化图源两套
// 键）：多个库排到同一个条目（例如库 16「热门剧集」与库 17「本周热门
// 剧集」的 rank 0 都是同一条目）时，前一个库取走它，后一个库顺延到
// 下一个不同条目的可用横图；整库候选都被用光（极端小库）则回落原始
// 首选，绝不留空封面。
//
// 每个库上次成功生成封面时把渲染输入指纹写入 emby_libraries.
// cover_hero_fingerprint；下一轮指纹一致且 cover_path 文件仍在 → 直接
// skipped：不写新随机文件名、不更新 cover_path、不动文件 mtime，
// Views ETag 不变，Emby 客户端零重拉。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// HeroCandidate.Kind 取值。
const (
	HeroKindBackdrop = "backdrop"
	HeroKindPoster   = "poster"
)

// heroCandidatesPerLib 是每库每轮取的 hero 候选窗口（横图按 rank /
// last_scraped_at 倒序）。窗口够大才能在同轮多个库撞同一批条目时
// 顺延到不同条目；超出窗口的候选视为没有（极端小库走原始首选回落）。
const heroCandidatesPerLib = 64

// HeroCandidate 是一张可用作拼贴 hero 的图源候选（usableSource 已验
// 本地文件存在或为 http(s) URL）。
type HeroCandidate struct {
	ItemID int64  // emby_items.id（条目图片）；未知为 0
	Kind   string // HeroKindBackdrop / HeroKindPoster
	Source string // 本地路径或 http(s) URL
}

// frameOwner 是框架缓存键里的库标识：GUID 优先（trim 后非空），空则
// 用 id 兜底。
func (lib Library) frameOwner() string {
	if g := strings.TrimSpace(lib.GUID); g != "" {
		return "guid:" + g
	}
	return "id:" + strconv.FormatInt(lib.ID, 10)
}

// normalizeHeroSource 规范化 hero 图源用于同轮去重：本地路径走
// filepath.Clean；http(s) URL 仅把 scheme/host 小写（query 可能承载
// 图源身份，不剥）。
func normalizeHeroSource(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") ||
		strings.HasPrefix(strings.ToLower(s), "http://") || strings.HasPrefix(strings.ToLower(s), "https://") {
		u, err := url.Parse(s)
		if err != nil {
			return s
		}
		u.Scheme = strings.ToLower(u.Scheme)
		u.Host = strings.ToLower(u.Host)
		return u.String()
	}
	return filepath.Clean(s)
}

// heroUsage 记录同一轮 RunBatch 内已被前面库选走的 hero。
type heroUsage struct {
	items   map[int64]bool
	sources map[string]bool
}

func newHeroUsage() *heroUsage {
	return &heroUsage{items: map[int64]bool{}, sources: map[string]bool{}}
}

func (u *heroUsage) has(c HeroCandidate) bool {
	if c.ItemID > 0 && u.items[c.ItemID] {
		return true
	}
	if src := normalizeHeroSource(c.Source); src != "" && u.sources[src] {
		return true
	}
	return false
}

func (u *heroUsage) add(c HeroCandidate) {
	if c.ItemID > 0 {
		u.items[c.ItemID] = true
	}
	if src := normalizeHeroSource(c.Source); src != "" {
		u.sources[src] = true
	}
}

// pickRoundHero 从有序候选里取第一个本轮未被其他库用过的条目并记入
// 已用集合；全部被用光（极端小库）回落原始首选（第一个非空候选），
// 保证绝不留空封面。候选为空返回零值（该库走无图文字兜底）。
func pickRoundHero(cands []HeroCandidate, used *heroUsage) HeroCandidate {
	var first HeroCandidate
	for _, c := range cands {
		if c.Source == "" {
			continue
		}
		if first.Source == "" {
			first = c
		}
		if !used.has(c) {
			used.add(c)
			return c
		}
	}
	if first.Source != "" {
		used.add(first)
	}
	return first
}

// heroFingerprint 是拼贴封面渲染输入的稳定快照，序列化后取 sha256
// 落库为 emby_libraries.cover_hero_fingerprint。
//
// 副标题不在指纹输入里：拼贴模板（templateCollage / composeCollage /
// renderTextFallback）只排标题文字，副标题不参与渲染（见 render.go
// requireFonts 「副标题在拼贴中不用」）；把副标题算进指纹只会在它变化
// 时触发像素不变的重绘、换 ETag。
type heroFingerprint struct {
	Version   string `json:"v"`               // 渲染逻辑/几何/字体版本
	Template  string `json:"tpl"`             // 固定 collage
	Title     string `json:"title,omitempty"` // 展开后的标题文字
	Fonts     string `json:"fonts,omitempty"` // 字体文件 size+mtime 串
	HeroKind  string `json:"hkind,omitempty"`
	HeroItem  int64  `json:"hitem,omitempty"`
	HeroSrc   string `json:"hsrc,omitempty"`   // 规范化的路径/URL
	HeroSize  int64  `json:"hsize,omitempty"`  // 本地文件大小（URL 无）
	HeroMtime int64  `json:"hmtime,omitempty"` // 本地文件 mtime 纳秒
}

// HeroFingerprint 实现 Renderer：计算轮换路径（拼贴模板）的渲染输入
// 指纹。标题口径与 RenderCover 一致（空则回退库名）；副标题不进指纹
// （拼贴模板不渲染副标题，只盯真正影响像素的输入）。
func (fr *FileRenderer) HeroFingerprint(lib Library, hero HeroCandidate) string {
	title := strVal(lib.CoverTitle)
	if title == "" {
		title = lib.Name
	}
	titleText, _ := fr.coverTexts(lib, title, "")
	fp := heroFingerprint{
		Version:  coverRenderVersion,
		Template: CollageTemplate,
		Title:    titleText,
		Fonts:    fr.fonts.versionKey(),
		HeroKind: hero.Kind,
		HeroItem: hero.ItemID,
		HeroSrc:  normalizeHeroSource(hero.Source),
	}
	if size, mtime, ok := heroSourceStat(hero.Source); ok {
		fp.HeroSize, fp.HeroMtime = size, mtime
	}
	raw, err := json.Marshal(fp)
	if err != nil {
		// 结构全是字符串/整数，Marshal 不会失败；兜底仍给稳定串。
		raw = []byte(fmt.Sprintf("%+v", fp))
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// heroSourceStat 取本地 hero 文件的大小与 mtime（纳秒）；URL、缺失或
// 非普通文件返回 ok=false（此时指纹只依赖图源串）。
func heroSourceStat(src string) (size int64, mtime int64, ok bool) {
	src = strings.TrimSpace(src)
	if src == "" || strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		return 0, 0, false
	}
	fi, err := os.Stat(src)
	if err != nil || !fi.Mode().IsRegular() {
		return 0, 0, false
	}
	return fi.Size(), fi.ModTime().UnixNano(), true
}

// coverFileExists 报告库当前 cover_path 指向的生成封面文件是否仍在
// imageDir 之下。只认轮换自己写出的 library-covers/<name> 相对路径
// （安全校验同 localPathForCleanup）；外部 URL、手传值或非法路径一律
// 视为不存在（保守重绘）。
func coverFileExists(imageDir, coverPath string) bool {
	rel, ok := safeLibraryCoverRel(strings.TrimSpace(coverPath))
	if !ok {
		return false
	}
	absDir, err := filepath.Abs(imageDir)
	if err != nil {
		return false
	}
	p := filepath.Join(absDir, rel)
	within, err := filepath.Rel(absDir, p)
	if err != nil || within == ".." ||
		strings.HasPrefix(within, ".."+string(filepath.Separator)) || filepath.IsAbs(within) {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}
