package coverrotation

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"io"
	"log/slog"
	"math"
	mathrand "math/rand"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gen2brain/webp"
	"github.com/yunhaiadmin/aetrix-go/internal/errgroup"
	_ "golang.org/x/image/bmp" // 解码广度对齐 Pillow
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	_ "golang.org/x/image/tiff" // 解码广度对齐 Pillow

	_ "image/gif"  // 注册 GIF 解码
	_ "image/jpeg" // 注册 JPEG 解码
	_ "image/png"  // 注册 PNG 解码
)

// 本文件复刻 Python library_cover_render.py 的渲染语义（选图在
// pgstore.go；这里是拼图与出图）：1920×1080 画布、四种模板
// （poster/visual/filmstrip＋2026-12-10 友站式拼贴 collage，
// 轮换路径一律用 collage）、标题变量替换、WebP quality=86/
// method=5 输出。渲染像素不要求与 PIL 逐字一致（Go 图像栈重写，
// 判据见规格 §21.3），但尺寸、版式几何、元素齐全性逐项对齐。
// 一处刻意偏离 Python：模板要排字而字体不可用时响亮报错
// （ErrFontUnavailable），不再静默省略文字出无字图；只有标题与
// 副标题都为空的显式无字渲染才允许无字体出图。

const (
	CanvasW = 1920
	CanvasH = 1080
)

// Templates 是合法模板名（与 Python TEMPLATES 同值，另加 Go 侧
// 2026-12-10 友站式拼贴 "collage"）。
var Templates = []string{"poster", "visual", "filmstrip", "collage"}

// CollageTemplate 是友站式撕纸拼贴模板名：2026-12-10 用户拍板，
// 15 个库的封面全部切到该模板（见 RenderCover）。
const CollageTemplate = "collage"

// coverRenderVersion 是封面渲染逻辑版本：任何会改变输出像素的改动
// （拼贴几何/配色常量、字体排版、模板逻辑）都必须递增它，让旧的框架
// 缓存键与旧的 hero 指纹失配、自动重绘。2026-12-29 加框架缓存与指纹
// 跳过时定为第一版。
const coverRenderVersion = "cover-render-v1"

// DefaultTemplate 是非法模板时的回退（Python DEFAULT_TEMPLATE）。
const DefaultTemplate = "poster"

// 各模板需要的海报张数（不够就少放，不补空白）。
const (
	templatePosterCount    = 3 // poster / visual
	templateFilmstripCount = 4 // filmstrip
)

// BrandKicker 是 poster 模板左上角眉题（品牌固定文案）。
const BrandKicker = "AETRIX · 媒体库"

// TypeLabels 复刻 TYPE_LABELS：collection_type 的 API 名 → 中文。
var TypeLabels = map[string]string{
	"tvshows": "剧集", "tvshow": "剧集", "series": "剧集",
	"movies": "电影", "movie": "电影", "film": "电影",
	"music": "音乐", "musicalbum": "音乐", "audio": "音乐",
	"mixed": "混合", "boxset": "合集",
}

// HumanMediaType 复刻 human_media_type：未知值原样返回。
func HumanMediaType(mediaType string) string {
	key := strings.ToLower(strings.TrimSpace(mediaType))
	if label, ok := TypeLabels[key]; ok {
		return label
	}
	return mediaType
}

// RenderText 复刻 render_text：{library}/{type}/{year} 替换，未知
// 占位符原样保留，纯空白返回空串。
func RenderText(text, libraryName, mediaType string, year int) string {
	if text == "" {
		return ""
	}
	out := strings.ReplaceAll(text, "{library}", libraryName)
	out = strings.ReplaceAll(out, "{type}", HumanMediaType(mediaType))
	out = strings.ReplaceAll(out, "{year}", fmt.Sprintf("%d", year))
	return strings.TrimSpace(out)
}

// FileRenderer 是默认 Renderer：从本地文件/远程 URL 取图、拼图、
// 编码 WebP。本地来源图的解码结果进程内缓存（同一批库共享海报时
// 不重复解码）；字体 Face 由 fontLoader 缓存；拼贴模板的固定框架图层
// （深色底＋奶油撕边＋胶带＋白斜线＋右侧文字块）也进程内缓存（见
// frame.go），每日重绘只剩 hero 解码/缩放/贴入与 WebP 编码。
type FileRenderer struct {
	cfg    Config
	fonts  *fontLoader
	client *http.Client
	now    func() time.Time
	log    *slog.Logger
	cache  *srcCache

	// frames 是拼贴框架前景层缓存（按库/标题/版本分键、有界并发安全）。
	frames     *collageFrameCache
	framesOnce sync.Once
	// base 是与库无关的拼贴底与固定蒙版（懒建一次，只读并发共享）。
	base     *collageBase
	baseOnce sync.Once
}

// NewFileRenderer 建默认渲染器。
func NewFileRenderer(cfg Config) *FileRenderer {
	return &FileRenderer{
		cfg:    cfg,
		fonts:  newFontLoader(cfg),
		client: &http.Client{Timeout: 15 * time.Second},
		now:    time.Now,
		log:    slog.Default().With("runner", "cover_daily_rotation"),
		cache:  newSrcCache(),
		frames: newCollageFrameCache(collageFrameCacheMaxBytes),
	}
}

// srcCache 是本地来源图的进程内解码缓存：键＝路径＋大小＋mtime
// （文件被替换即失效），上限 128MiB（按 RGBA 估算），超限整表
// 清空（简单有界，不做 LRU 链表）。远程 URL 不缓存（每次现拉，
// 与 Python 一致）。缓存的图解码后只读（coverFit/toOpaque 只读
// 源图），并发安全。
const srcCacheMaxBytes = 128 << 20

type srcCache struct {
	mu    sync.Mutex
	items map[string]*srcCacheItem
	bytes int64
}

type srcCacheItem struct {
	img   image.Image
	bytes int64
}

func newSrcCache() *srcCache {
	return &srcCache{items: make(map[string]*srcCacheItem)}
}

func (c *srcCache) get(key string) image.Image {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if it, ok := c.items[key]; ok {
		return it.img
	}
	return nil
}

func (c *srcCache) put(key string, img image.Image) {
	if c == nil {
		return
	}
	b := img.Bounds()
	est := int64(b.Dx()) * int64(b.Dy()) * 4
	if est > srcCacheMaxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.items[key]; ok {
		c.bytes -= old.bytes
	}
	if c.bytes+est > srcCacheMaxBytes {
		c.items = make(map[string]*srcCacheItem)
		c.bytes = 0
	}
	c.items[key] = &srcCacheItem{img: img, bytes: est}
	c.bytes += est
}

// RenderCover 轮换路径：2026-12-10 用户拍板，15 个库的封面全部
// 切友站式拼贴模板（CollageTemplate）；已存 CoverTemplate 只作
// “有样式”门禁（processLibrary 仍凭它判 skipped），不再决定版
// 式。无图库走同设计语言的纯文字兜底（renderWith 内），不再
// 返回 nil。
func (fr *FileRenderer) RenderCover(ctx context.Context, store Store, lib Library) ([]byte, error) {
	title := strVal(lib.CoverTitle)
	if title == "" {
		title = lib.Name
	}
	return fr.renderWith(ctx, store, lib, CollageTemplate, title, strVal(lib.CoverSubtitle))
}

// RenderCoverCustom 复刻 render_cover_bytes：模板/标题/副标题由调用
// 方给定（标题不回退库名，空标题即无字渲染）；拼不出图返回 nil；
// 标题/副标题非空而字体不可用时返回 ErrFontUnavailable。
// 管理端手动强制生成（hCoverPreview/hCoverRender/hCoverRegenerate）走
// 这里，不经过指纹跳过，永远无条件重绘。
func (fr *FileRenderer) RenderCoverCustom(ctx context.Context, store Store,
	lib Library, template, title, subtitle string) ([]byte, error) {
	if !validTemplate(template) {
		template = DefaultTemplate
	}
	return fr.renderWith(ctx, store, lib, template, title, subtitle)
}

// RenderCoverWithHero 是轮换路径：用调用方已按同轮去重选定的 hero
// 渲染拼贴封面，返回实际用上的 hero（hero 打不开回落到海报、或完全
// 无图走纯文字兜底时返回实际来源，无图时为零值）。
func (fr *FileRenderer) RenderCoverWithHero(ctx context.Context, store Store,
	lib Library, hero HeroCandidate) ([]byte, HeroCandidate, error) {
	title := strVal(lib.CoverTitle)
	if title == "" {
		title = lib.Name
	}
	return fr.renderWithHero(ctx, store, lib, CollageTemplate, title, strVal(lib.CoverSubtitle), &hero)
}

// coverTexts 按渲染年份把标题/副标题模板展开成最终文字（指纹与渲染
// 共用同一口径，避免两处漂移）。
func (fr *FileRenderer) coverTexts(lib Library, title, subtitle string) (string, string) {
	year := fr.now().Year()
	return RenderText(title, lib.Name, strVal(lib.CollectionType), year),
		RenderText(subtitle, lib.Name, strVal(lib.CollectionType), year)
}

func (fr *FileRenderer) renderWith(ctx context.Context, store Store,
	lib Library, template, title, subtitle string) ([]byte, error) {
	data, _, err := fr.renderWithHero(ctx, store, lib, template, title, subtitle, nil)
	return data, err
}

// renderWithHero 是 renderWith 的通用版：forced 非空（轮换路径）时用
// 已选定的 hero 作首选图源（打不开再回落第一张海报），forced 为空
// 保持旧口径自选（RenderCover / RenderCoverCustom）。
func (fr *FileRenderer) renderWithHero(ctx context.Context, store Store,
	lib Library, template, title, subtitle string, forced *HeroCandidate) ([]byte, HeroCandidate, error) {
	var used HeroCandidate
	if template == CollageTemplate {
		return fr.renderCollageRotation(ctx, store, lib, title, subtitle, forced)
	}
	need := templatePosterCount
	if template == "filmstrip" {
		need = templateFilmstripCount
	}
	posters, err := store.PickPosters(ctx, lib, need)
	if err != nil {
		return nil, used, err
	}
	var backdrop string
	if template != "filmstrip" && len(posters) > 0 {
		backdrop, err = store.PickBackdrop(ctx, lib)
		if err != nil {
			return nil, used, err
		}
		if backdrop == "" {
			backdrop = posters[0]
		}
	}
	titleText, subText := fr.coverTexts(lib, title, subtitle)
	if err := fr.requireFonts(template, titleText, subText); err != nil {
		return nil, used, err
	}
	return fr.renderCollage(ctx, posters, backdrop, template, titleText, subText), used, nil
}

// renderCollageRotation 是拼贴轮换路径的唯一实现：确定有序 hero 候选
// （forced 优先；否则横图优先、海报兜底），打开第一张可用图，用框架
// 缓存合成封面；无图（或取消）走同设计语言的纯文字兜底，不返回 nil。
func (fr *FileRenderer) renderCollageRotation(ctx context.Context, store Store,
	lib Library, title, subtitle string, forced *HeroCandidate) ([]byte, HeroCandidate, error) {
	var used HeroCandidate
	var heroCands []HeroCandidate
	if forced != nil {
		if forced.Source != "" {
			heroCands = append(heroCands, *forced)
		}
	} else {
		posters, err := store.PickPosters(ctx, lib, 1)
		if err != nil {
			return nil, used, err
		}
		backdrop, err := store.PickBackdrop(ctx, lib)
		if err != nil {
			return nil, used, err
		}
		if backdrop != "" {
			heroCands = append(heroCands, HeroCandidate{Kind: HeroKindBackdrop, Source: backdrop})
		}
		for _, p := range posters {
			if p != "" {
				heroCands = append(heroCands, HeroCandidate{Kind: HeroKindPoster, Source: p})
			}
		}
	}
	titleText, subText := fr.coverTexts(lib, title, subtitle)
	if err := fr.requireFonts(CollageTemplate, titleText, subText); err != nil {
		return nil, used, err
	}
	heroImg := fr.openHero(ctx, heroCands, &used)
	if heroImg == nil && forced != nil {
		// 强制 hero 打不开（文件缺失/远端 404）：回落第一张海报，与旧
		// 口径「横图打不开再试海报」一致。
		posters, err := store.PickPosters(ctx, lib, 1)
		if err != nil {
			return nil, HeroCandidate{}, err
		}
		var posterCands []HeroCandidate
		for _, p := range posters {
			if p != "" {
				posterCands = append(posterCands, HeroCandidate{Kind: HeroKindPoster, Source: p})
			}
		}
		heroImg = fr.openHero(ctx, posterCands, &used)
	}
	if heroImg == nil || ctx.Err() != nil {
		// 拼贴无图可贴（无海报＋无横图／图打不开）：同设计语言的
		// 纯文字兜底，不返回 nil；旧模板仍返回 nil（失败保旧）。
		return fr.renderTextFallback(titleText), HeroCandidate{}, nil
	}
	canvas := fr.composeCollage(heroImg, lib.frameOwner(), titleText)
	return fr.encodeCover(canvas), used, nil
}

// openHero 依次打开候选图源，返回第一张能打开的并把它记入 used。
func (fr *FileRenderer) openHero(ctx context.Context, cands []HeroCandidate, used *HeroCandidate) image.Image {
	for _, c := range cands {
		if c.Source == "" {
			continue
		}
		if img := fr.openSource(ctx, c.Source); img != nil {
			*used = c
			return img
		}
	}
	return nil
}

// ErrFontUnavailable 模板需要排字但 NotoSansSC 字体加载失败。
// 2026-12-04 起生产字体文件随阶段目录重建丢失，渲染器按旧口径
// 静默省略全部文字、三天生成了三代无字封面才被用户发现——从此
// 缺字体必须让生成失败并把原因带出去（轮换计 failed、管理端
// 接口回错误详情），不许再产出无字图冒充成功。
var ErrFontUnavailable = errors.New("封面字体不可用")

// requireFonts 标题/副标题非空时对应粗细的字体必须可用；两者都
// 为空是显式无字渲染，不要求字体。拼贴模板排三行字（手写体＋
// 渐变大写＋中文库名），标题非空时三档缺一即响亮失败；副标题
// 在拼贴中不用，不参与门禁。
func (fr *FileRenderer) requireFonts(template, titleText, subText string) error {
	dirs := strings.Join(fr.fonts.dirs, "、")
	if template == CollageTemplate {
		if titleText == "" {
			return nil
		}
		if !fr.fonts.available(true) {
			return fmt.Errorf("%w：粗体 NotoSansSC-Bold.ttf 未能加载（查找目录：%s）",
				ErrFontUnavailable, dirs)
		}
		if !fr.fonts.available(false) {
			return fmt.Errorf("%w：常规体 NotoSansSC-Regular.ttf 未能加载（查找目录：%s）",
				ErrFontUnavailable, dirs)
		}
		if !fr.fonts.availableScript() {
			return fmt.Errorf("%w：手写体 GreatVibes-Regular.ttf 未能加载（查找目录：%s）",
				ErrFontUnavailable, dirs)
		}
		return nil
	}
	if titleText != "" && !fr.fonts.available(true) {
		return fmt.Errorf("%w：粗体 NotoSansSC-Bold.ttf 未能加载（查找目录：%s）",
			ErrFontUnavailable, dirs)
	}
	if subText != "" && !fr.fonts.available(false) {
		return fmt.Errorf("%w：常规体 NotoSansSC-Regular.ttf 未能加载（查找目录：%s）",
			ErrFontUnavailable, dirs)
	}
	return nil
}

func validTemplate(t string) bool {
	for _, v := range Templates {
		if t == v {
			return true
		}
	}
	return false
}

// collageGradientStart 是拼贴模板渐变大写的统一左端（友站实测
// #60449B，样张对照页量测值）。
var collageGradientStart = color.RGBA{96, 68, 155, 255}

// collageWordEnd 是英文词对应的渐变右端：只用三档暖色尾（样张
// 对照页量测值），不另发明颜色——Anime/Kids 玫红、Movie 橙红、
// 其余琥珀。
var (
	collageEndRose      = color.RGBA{217, 79, 122, 255} // #D94F7A
	collageEndOrangeRed = color.RGBA{191, 77, 43, 255}  // #BF4D2B
	collageEndAmber     = color.RGBA{232, 145, 46, 255} // #E8912E
)

// collageWord 按库名派生拼贴模板的手写体／渐变大写英文词与渐变右端。
// 三档精确映射来自样张对照页（动漫 Anime、欧美剧 Drama、华语电影
// Movie）；其余 12 个库按名内关键词派生（规则为推导、非实测）：
// 动漫/动画 → Anime；演唱会 → Live；纪录 → Docu；儿童 → Kids；
// 综艺 → Show；电影 → Movie；剧 → Drama；无关键词默认 Movie。
// 顺序有讲究：动画电影含“动画”须先于“电影”命中 Anime。
func collageWord(name string) (string, color.RGBA) {
	n := strings.TrimSpace(name)
	switch {
	case strings.Contains(n, "动漫") || strings.Contains(n, "动画"):
		return "Anime", collageEndRose
	case strings.Contains(n, "演唱会"):
		return "Live", collageEndAmber
	case strings.Contains(n, "纪录"):
		return "Docu", collageEndAmber
	case strings.Contains(n, "儿童"):
		return "Kids", collageEndRose
	case strings.Contains(n, "综艺"):
		return "Show", collageEndAmber
	case strings.Contains(n, "电影"):
		return "Movie", collageEndOrangeRed
	case strings.Contains(n, "剧"):
		return "Drama", collageEndAmber
	default:
		return "Movie", collageEndOrangeRed
	}
}

// ---- 友站式撕纸拼贴模板（collage）----
// 几何与颜色常量均取自样张对照页量测值（见
// goals/aetrix-go/hidden_files/library-cover-redesign/friend-style/
// index.html）；右下角水印与底纹品牌 logo 不画，底纹留空。
const (
	collageSeed          = 7    // 锯齿边固定种子：同输入同输出
	collageTextCX        = 1490 // 照片版文字块中心 x
	fallbackTextCX       = 960  // 兜底版文字块中心 x
	collageScriptSize    = 212
	collageScriptCenterY = 357 // 手写体墨盒中心 y
	collageCapsSize      = 150
	collageCapsTracking  = 14
	collageCapsInkTop    = 510 // 渐变大写墨盒顶 y
	collageNameSize      = 48
	collageNameTracking  = 6
	collageNameInkTop    = 679 // 中文库名墨盒顶 y
)

var collageNavy = color.RGBA{23, 29, 55, 255}     // #171D37
var collageCream = color.RGBA{233, 226, 210, 255} // #E9E2D2

// collageTape 是半透明灰白胶带色：必须用 NRGBA——color.RGBA 是
// 预乘 alpha 类型，(238,241,246,112) 当 Uniform 源会再乘一次
// alpha、画出来是深色（实测 (61,68,117)）；NRGBA 才是正确
// 的半透明非预乘口径（实测 (183,189,234)，与手工混合一致）。
var collageTape = color.NRGBA{238, 241, 246, 112}

// templateCollage 是友站式撕纸拼贴模板（2026-12-10 用户拍板）：
// 整张填深色底 #171D37；左侧横图贴进锯齿撕边多边形、外扩一圈
// 奶油撕边带；半透明胶带压在图上；顶左 8 条白斜线；右侧文字块
// （手写体英文词＋渐变大写＋中文库名，中心 x=1490）。圆角不烤
// 进文件、由客户端切。
// hero 优先横图、其次第一张海报；都打不开返回 nil（调用方走
// 纯文字兜底）。与生成器 gen_friend.py 同配方（锯齿边种子 7、
// 撕边／胶带／斜线／文字几何逐项对齐）；Go 的 rand 与 Python
// random 的抖动值不同，只保证同分布与确定性，不逐像素复刻样张。
// 锐化增强（PIL Sharpness 1.12）无 Go 等价实现，略过。
//
// 与库相关的框架前景层（胶带＋斜线＋文字块）走 collageForeground
// 进程内缓存；与库无关的底/蒙版只建一次（frame.go）。匿名调用（直接
// 测 renderCollage）owner 为空。
func (fr *FileRenderer) templateCollage(ctx context.Context, posters []string, backdrop string, titleText, subText string) []byte {
	var cands []HeroCandidate
	if backdrop != "" {
		cands = append(cands, HeroCandidate{Kind: HeroKindBackdrop, Source: backdrop})
	}
	for _, p := range posters {
		if p != "" {
			cands = append(cands, HeroCandidate{Kind: HeroKindPoster, Source: p})
		}
	}
	var used HeroCandidate
	hero := fr.openHero(ctx, cands, &used)
	if hero == nil || ctx.Err() != nil {
		return nil
	}
	return fr.encodeCover(fr.composeCollage(hero, "", titleText))
}

// renderTextFallback 是拼贴模板的无图兜底：同款深色底＋同一套
// 文字块（手写体＋渐变大写＋中文库名），居中排布（中心 x=960）；
// 无照片、无胶带、无斜线、无奶油带。只在轮换路径（renderWith）
// 使用；旧模板无图仍返回 nil。
func (fr *FileRenderer) renderTextFallback(titleText string) []byte {
	canvas := image.NewRGBA(image.Rect(0, 0, CanvasW, CanvasH))
	fillAll(canvas, collageNavy)
	if titleText != "" {
		word, end := collageWord(titleText)
		drawCollageTextBlock(canvas, fr.fonts, fallbackTextCX, titleText, word, end)
	}
	return fr.encodeCover(canvas)
}

// drawCollageTextBlock 画拼贴模板的三行文字块（中心 x=cx）：手写
// 体英文词（墨盒中心 y=357）＋渐变大写（墨盒顶 y=510）＋中文
// 库名（墨盒顶 y=679）。标题为空时不画字（显式无字渲染）。
func drawCollageTextBlock(canvas *image.RGBA, fonts *fontLoader, cx int, title, word string, end color.RGBA) {
	if title == "" || word == "" {
		return
	}
	if f := fonts.faceScript(collageScriptSize); f != nil {
		drawTextInkCentered(canvas, f, word, float64(cx), collageScriptCenterY, color.White)
	}
	if f := fonts.face(collageCapsSize, true); f != nil {
		drawGradientCaps(canvas, f, strings.ToUpper(word), cx, collageCapsInkTop, collageGradientStart, end)
	}
	if f := fonts.face(collageNameSize, false); f != nil {
		w := measureSpacedText(f, title, collageNameTracking)
		x := float64(cx) - w/2
		y := float64(collageNameInkTop) - inkTopOffset(f, title)
		drawSpacedText(canvas, title, f, x, y, color.White, collageNameTracking)
	}
}

// drawGradientCaps 画横向渐变大写词：先把白字（带字距）排进
// Alpha mask，再把横向渐变贴进 mask（与生成器 gradient_text
// 同法：1 行渐变双线性拉高，忌只填一行再 resize 留黑行）。
// 渐变横跨字串全宽 [x0, x0+total]，墨盒顶落在 inkTop。
func drawGradientCaps(canvas *image.RGBA, face font.Face, word string, cx int, inkTop float64, start, end color.RGBA) {
	total := measureSpacedText(face, word, collageCapsTracking)
	if total <= 0 {
		return
	}
	x0 := float64(cx) - total/2
	y := inkTop - inkTopOffset(face, word)
	mask := image.NewAlpha(image.Rect(0, 0, CanvasW, CanvasH))
	drawSpacedTextTo(mask, word, face, x0, y, image.White, collageCapsTracking)
	gw := int(total) + 2
	if gw < 2 {
		gw = 2
	}
	row := image.NewRGBA(image.Rect(0, 0, gw, 1))
	for gx := 0; gx < gw; gx++ {
		t := float64(gx) / float64(gw-1)
		row.SetRGBA(gx, 0, lerpRGBA(start, end, t))
	}
	grad := image.NewRGBA(image.Rect(0, 0, gw, CanvasH))
	xdraw.CatmullRom.Scale(grad, grad.Bounds(), row, row.Bounds(), draw.Over, nil)
	x0i := int(math.Round(x0))
	r := image.Rect(x0i, 0, x0i+gw, CanvasH)
	draw.DrawMask(canvas, r, grad, image.Point{}, mask, image.Point{x0i, 0}, draw.Over)
}

// lerpRGBA 在两色之间线性插值（t=0 取 a、t=1 取 b；与生成器的
// int() 截断口径一致）。
func lerpRGBA(a, b color.RGBA, t float64) color.RGBA {
	return color.RGBA{
		R: uint8(float64(a.R) + float64(int(b.R)-int(a.R))*t),
		G: uint8(float64(a.G) + float64(int(b.G)-int(a.G))*t),
		B: uint8(float64(a.B) + float64(int(b.B)-int(a.B))*t),
		A: 255,
	}
}

// polyMask 返回若干多边形并集填充的 Alpha mask：扫描线 even-odd
// 填充，多边形自动闭合（末点连回首点）。点列含重复点无妨。
func polyMask(w, h int, polys ...[]image.Point) *image.Alpha {
	mask := image.NewAlpha(image.Rect(0, 0, w, h))
	for _, pts := range polys {
		fillPoly(mask, pts)
	}
	return mask
}

// fillPoly 把一个多边形填进 mask（扫描线 even-odd；水平边不参
// 与交点计算，共享顶点按半开区间 [lo,hi) 只计一次）。
func fillPoly(mask *image.Alpha, pts []image.Point) {
	if len(pts) < 3 {
		return
	}
	b := mask.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		yc := float64(y) + 0.5
		var xs []float64
		for i := range pts {
			a := pts[i]
			c := pts[(i+1)%len(pts)]
			if a.Y == c.Y {
				continue
			}
			lo, hi := a.Y, c.Y
			if lo > hi {
				lo, hi = hi, lo
			}
			if yc < float64(lo) || yc >= float64(hi) {
				continue
			}
			t := (yc - float64(a.Y)) / float64(c.Y-a.Y)
			xs = append(xs, float64(a.X)+t*float64(c.X-a.X))
		}
		sort.Float64s(xs)
		for i := 0; i+1 < len(xs); i += 2 {
			x0 := int(math.Ceil(xs[i]))
			x1 := int(math.Floor(xs[i+1]))
			if x0 < b.Min.X {
				x0 = b.Min.X
			}
			if x1 >= b.Max.X {
				x1 = b.Max.X - 1
			}
			for x := x0; x <= x1; x++ {
				mask.SetAlpha(x, y, color.Alpha{255})
			}
		}
	}
}

// jaggedEdge 沿 (x0,y0)->(x1,y1) 生成锯齿折线：与生成器
// jagged_edge 同算法——沿线插值、法向加均匀抖动（端点无抖动）；
// rnd 固定种子，同输入同输出。Go 的 rand 与 Python random 的抖
// 动值不同，只保证同分布与确定性。
func jaggedEdge(x0, y0, x1, y1, step, amp float64, rnd *mathrand.Rand) []image.Point {
	dx, dy := x1-x0, y1-y0
	dist := math.Hypot(dx, dy)
	n := int(dist / step)
	if n < 2 {
		n = 2
	}
	nx, ny := -dy/dist, dx/dist
	pts := make([]image.Point, 0, n+1)
	for i := 0; i <= n; i++ {
		t := float64(i) / float64(n)
		j := 0.0
		if i > 0 && i < n {
			j = rnd.Float64()*2*amp - amp
		}
		pts = append(pts, image.Point{
			X: int(math.Round(x0 + dx*t + nx*j)),
			Y: int(math.Round(y0 + dy*t + ny*j)),
		})
	}
	return pts
}

// collagePhotoPoly 是左图区多边形（文件坐标）：顶 (0,0)-(1030,0)；
// 右撕边至 (905,800)；底对角至 (0,1035)。
func collagePhotoPoly(rnd *mathrand.Rand) []image.Point {
	right := jaggedEdge(1030, 0, 905, 800, 55, 9, rnd)
	bottom := jaggedEdge(905, 800, 0, 1035, 60, 7, rnd)
	poly := []image.Point{{0, 0}, {1030, 0}}
	poly = append(poly, right[1:]...)
	poly = append(poly, bottom[1:]...)
	return poly
}

// collageOuterPoly 是奶油撕边带的外多边形：图区向外扩约 22px。
func collageOuterPoly(rnd *mathrand.Rand) []image.Point {
	right := jaggedEdge(1052, 0, 928, 812, 55, 11, rnd)
	bottom := jaggedEdge(928, 812, 0, 1058, 60, 8, rnd)
	poly := []image.Point{{0, 0}, {1052, 0}}
	poly = append(poly, right[1:]...)
	poly = append(poly, bottom[1:]...)
	return poly
}

// collageTapePoly 是胶带多边形：中心线自顶边 (311,-10) 至
// (76,289)，半宽 8px；末端 5 点锯齿（奇数点沿走向外凸 10px）。
func collageTapePoly() []image.Point {
	cx0, cy0, cx1, cy1 := 311.0, -10.0, 76.0, 289.0
	ang := math.Atan2(cy1-cy0, cx1-cx0)
	px, py := -math.Sin(ang), math.Cos(ang) // 条带法向
	dx, dy := math.Cos(ang), math.Sin(ang)  // 条带走向（指向末端）
	hw := 8.0
	var end []image.Point
	for k := 0; k < 5; k++ {
		t := float64(k) / 4
		bx := cx1 + px*hw*(1-2*t)
		by := cy1 + py*hw*(1-2*t)
		if k%2 == 1 {
			bx += dx * 10
			by += dy * 10
		}
		end = append(end, image.Point{int(math.Round(bx)), int(math.Round(by))})
	}
	poly := []image.Point{
		{int(math.Round(cx0 + px*hw)), int(math.Round(cy0 + py*hw))},
	}
	poly = append(poly, end...)
	poly = append(poly, image.Point{int(math.Round(cx0 - px*hw)), int(math.Round(cy0 - py*hw))})
	return poly
}

// thickLinePoly 返回宽 width 的线段多边形（方头，半宽沿法向）。
func thickLinePoly(x0, y0, x1, y1, width float64) []image.Point {
	dx, dy := x1-x0, y1-y0
	l := math.Hypot(dx, dy)
	nx, ny := -dy/l*width/2, dx/l*width/2
	return []image.Point{
		{int(math.Round(x0 + nx)), int(math.Round(y0 + ny))},
		{int(math.Round(x1 + nx)), int(math.Round(y1 + ny))},
		{int(math.Round(x1 - nx)), int(math.Round(y1 - ny))},
		{int(math.Round(x0 - nx)), int(math.Round(y0 - ny))},
	}
}

// collageSlashPolys 是顶左 8 条白斜线：x=157+i*33，自 (x,46)
// 至 (x+14,14)，宽 7。
func collageSlashPolys() [][]image.Point {
	polys := make([][]image.Point, 0, 8)
	for i := 0; i < 8; i++ {
		x := float64(157 + i*33)
		polys = append(polys, thickLinePoly(x, 46, x+14, 14, 7))
	}
	return polys
}

// renderCollage 复刻 render_collage_bytes：海报截到模板所需张数、
// 无海报返回 nil；poster/visual 无横图时用第一张海报顶上。
// 拼贴（collage）不走这条口径：横图可作 hero，无图可贴时返回
// nil，由 renderWith 走纯文字兜底。
func (fr *FileRenderer) renderCollage(ctx context.Context, posters []string, backdrop, template, titleText, subText string) []byte {
	if !validTemplate(template) {
		template = DefaultTemplate
	}
	if template == CollageTemplate {
		return fr.templateCollage(ctx, posters, backdrop, titleText, subText)
	}
	need := templatePosterCount
	if template == "filmstrip" {
		need = templateFilmstripCount
	}
	kept := make([]string, 0, need)
	for _, p := range posters {
		if p != "" {
			kept = append(kept, p)
		}
	}
	if len(kept) > need {
		kept = kept[:need]
	}
	if len(kept) == 0 {
		return nil
	}
	if template != "filmstrip" && backdrop == "" {
		backdrop = kept[0]
	}
	canvas := image.NewRGBA(image.Rect(0, 0, CanvasW, CanvasH))
	fillAll(canvas, color.RGBA{12, 15, 24, 255})
	switch template {
	case "visual":
		fr.templateVisual(ctx, canvas, kept, backdrop, titleText, subText)
	case "poster":
		fr.templatePoster(ctx, canvas, kept, backdrop, titleText, subText)
	default:
		fr.templateFilmstrip(ctx, canvas, kept, titleText, subText)
	}
	return fr.encodeCover(canvas)
}

// encodeCover 把画布编码为 WebP（quality=86/method=5，与旧口径
// 一致）；编码失败记日志并返回 nil。
func (fr *FileRenderer) encodeCover(canvas *image.RGBA) []byte {
	var buf bytes.Buffer
	if err := webp.Encode(&buf, canvas, webp.Options{Quality: 86, Method: 5}); err != nil {
		fr.log.Warn("cover render webp encode failed", "error", err)
		return nil
	}
	return buf.Bytes()
}

// openSource 复刻 _open_source：本地路径直接读、远程 URL 现下载
// （15 秒超时、跟随跳转、HTTP >=400 视为失败）；打不开返回 nil。
// 本地文件走进程内解码缓存（键含大小＋mtime，文件变了自动失效）。
func (fr *FileRenderer) openSource(ctx context.Context, src string) image.Image {
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return nil
		}
		resp, err := fr.client.Do(req)
		if err != nil {
			return nil
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return nil
		}
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil
		}
		img, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return nil
		}
		return img
	}
	var cacheKey string
	if fi, err := os.Stat(src); err == nil && fi.Mode().IsRegular() {
		cacheKey = src + "|" + strconv.FormatInt(fi.Size(), 10) +
			"|" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)
		if img := fr.cache.get(cacheKey); img != nil {
			return img
		}
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	if cacheKey != "" {
		fr.cache.put(cacheKey, img)
	}
	return img
}

// prepareCard 并发准备一张海报卡片：取图＋cover-fit（纯计算，不
// 碰画布，可并发）；打不开返回 nil（调用方照常推进排布位置，与
// Python 一致）。
func (fr *FileRenderer) prepareCard(ctx context.Context, src string, box image.Rectangle) *image.RGBA {
	srcImg := fr.openSource(ctx, src)
	if srcImg == nil {
		return nil
	}
	return coverFit(toOpaque(srcImg), box.Dx(), box.Dy(), 0.5)
}

// placeCard 把准备好的卡片合成到画布：投影＋本体＋细边框（须在
// 画布上按模板顺序串行执行，保证合成次序与 Python 一致）。
func (fr *FileRenderer) placeCard(canvas *image.RGBA, card *image.RGBA, box image.Rectangle, borderAlpha int) {
	if card == nil {
		return
	}
	dropShadow(canvas, box)
	paste(canvas, card, box.Min.X, box.Min.Y)
	strokeRoundedRect(canvas, box, 10, 2, borderAlpha)
}

// templateVisual 复刻 _template_visual：宽底图压暗铺满＋三张海报
// 右侧错落＋左下角大标题。底图与卡片的取图/缩放并发准备（任务数
// ≤1+海报数，天生有界），合成仍按 Python 的次序串行执行。
func (fr *FileRenderer) templateVisual(ctx context.Context, canvas *image.RGBA, posters []string, backdrop, titleText, subText string) {
	pw, ph, gap := 300, 450, 36
	count := len(posters)
	total := count*pw + (count-1)*gap
	x0 := CanvasW - total - 90
	baseTop := 150
	boxes := make([]image.Rectangle, count)
	for i := range posters {
		top := baseTop
		if !(count == 1 || i == count/2) {
			top += 46
		}
		x := x0 + i*(pw+gap)
		boxes[i] = image.Rect(x, top, x+pw, top+ph)
	}

	var bg *image.RGBA
	cards := make([]*image.RGBA, count)
	var g errgroup.Group
	g.Go(func() error {
		var bgImg image.Image
		if backdrop != "" {
			bgImg = fr.openSource(ctx, backdrop)
		}
		if bgImg == nil {
			bgImg = fr.openSource(ctx, posters[0])
		}
		if bgImg != nil {
			fitted := coverFit(toOpaque(bgImg), CanvasW, CanvasH, 0.42)
			blendSolid(fitted, color.RGBA{8, 10, 16, 255}, 0.38)
			applyVignette(fitted, 0.5)
			bg = fitted
		}
		return nil
	})
	for i, src := range posters {
		i, src := i, src
		g.Go(func() error {
			cards[i] = fr.prepareCard(ctx, src, boxes[i])
			return nil
		})
	}
	_ = g.Wait()

	if bg == nil {
		fillAll(canvas, colInk)
	} else {
		paste(canvas, bg, 0, 0)
	}
	bottomShade(canvas, 0.5, 215)
	for i, box := range boxes {
		fr.placeCard(canvas, cards[i], box, 40)
	}

	var titleFace, subFace font.Face
	if titleText != "" {
		titleFace = fr.fonts.face(118, true)
	}
	if subText != "" {
		subFace = fr.fonts.face(40, false)
	}
	if titleFace == nil && subFace == nil {
		return
	}
	pad := 90
	if titleFace != nil {
		drawLineH(canvas, pad, pad+120, CanvasH-300, colAccent, 6)
		drawText(canvas, titleText, titleFace, float64(pad), float64(CanvasH-285), colTitleFill)
	}
	if subFace != nil {
		drawSpacedText(canvas, subText, subFace, float64(pad+4), float64(CanvasH-130),
			color.RGBA{214, 220, 232, 255}, 8)
	}
}

// templatePoster 复刻 _template_poster：左侧深色面板排印＋右侧宽图
// 满幅＋三张小海报面板内居中。底图与卡片并发准备、串行合成。
func (fr *FileRenderer) templatePoster(ctx context.Context, canvas *image.RGBA, posters []string, backdrop, titleText, subText string) {
	rightW := 1180
	panelW := CanvasW - rightW + 60 // 800，含 60px 衔接带
	pw, ph, gap := 180, 270, 26
	count := len(posters)
	total := count*pw + max(0, count-1)*gap
	x0 := (panelW - total) / 2
	boxes := make([]image.Rectangle, count)
	for i := range posters {
		x := x0 + i*(pw+gap)
		boxes[i] = image.Rect(x, 620, x+pw, 620+ph)
	}

	var bg *image.RGBA
	cards := make([]*image.RGBA, count)
	var g errgroup.Group
	g.Go(func() error {
		var bgImg image.Image
		if backdrop != "" {
			bgImg = fr.openSource(ctx, backdrop)
		}
		if bgImg == nil && len(posters) > 0 {
			bgImg = fr.openSource(ctx, posters[0])
		}
		if bgImg != nil {
			fitted := coverFit(toOpaque(bgImg), rightW, CanvasH, 0.45)
			applyVignette(fitted, 0.35)
			bg = fitted
		}
		return nil
	})
	for i, src := range posters {
		i, src := i, src
		g.Go(func() error {
			cards[i] = fr.prepareCard(ctx, src, boxes[i])
			return nil
		})
	}
	_ = g.Wait()

	if bg != nil {
		paste(canvas, bg, CanvasW-rightW, 0)
	}
	fillRect(canvas, 0, 0, panelW, CanvasH, colInk)
	fadeEdge(canvas, CanvasW-rightW-160)
	for i, box := range boxes {
		fr.placeCard(canvas, cards[i], box, 36)
	}

	pad := 70
	if kickFace := fr.fonts.face(34, true); kickFace != nil {
		drawSpacedText(canvas, BrandKicker, kickFace, float64(pad), 120, colAccent, 10)
	}
	var titleFace font.Face
	if titleText != "" {
		titleFace = fr.fonts.face(132, true)
	}
	if titleFace != nil {
		drawText(canvas, titleText, titleFace, float64(pad), 190, colTitleFill)
		drawLineH(canvas, pad, pad+200, 380, color.RGBA{255, 255, 255, 60}, 2)
	}
	if subText != "" {
		if subFace := fr.fonts.face(38, false); subFace != nil {
			drawSpacedText(canvas, subText, subFace, float64(pad), 410, colSubFill, 8)
		}
	}
}

// templateFilmstrip 复刻 _template_filmstrip：深灰底＋顶部微光＋
// 海报等距陈列＋居中标题。
func (fr *FileRenderer) templateFilmstrip(ctx context.Context, canvas *image.RGBA, posters []string, titleText, subText string) {
	fillAll(canvas, color.RGBA{19, 22, 30, 255})
	topGlow(canvas)

	pw, ph, gap := 300, 450, 44
	count := len(posters)
	total := count*pw + (count-1)*gap
	x0 := (CanvasW - total) / 2
	boxes := make([]image.Rectangle, count)
	for i := range posters {
		x := x0 + i*(pw+gap)
		boxes[i] = image.Rect(x, 170, x+pw, 170+ph)
	}
	cards := make([]*image.RGBA, count)
	var g errgroup.Group
	for i, src := range posters {
		i, src := i, src
		g.Go(func() error {
			cards[i] = fr.prepareCard(ctx, src, boxes[i])
			return nil
		})
	}
	_ = g.Wait()
	for i, box := range boxes {
		fr.placeCard(canvas, cards[i], box, 30)
	}

	var titleFace, subFace font.Face
	if titleText != "" {
		titleFace = fr.fonts.face(92, true)
	}
	if subText != "" {
		subFace = fr.fonts.face(36, false)
	}
	if titleFace == nil && subFace == nil {
		return
	}
	if titleFace != nil {
		tw := measureText(titleFace, titleText)
		drawText(canvas, titleText, titleFace, (float64(CanvasW)-tw)/2, 700,
			color.RGBA{245, 246, 248, 255})
	}
	if subFace != nil {
		sw := 0.0
		for _, ch := range subText {
			sw += measureText(subFace, string(ch)) + 10
		}
		drawSpacedText(canvas, subText, subFace, (float64(CanvasW)-sw)/2, 830,
			color.RGBA{150, 158, 172, 255}, 10)
		cx := float64(CanvasW) / 2
		drawLineH(canvas, int(cx-sw/2-90), int(cx-sw/2-30), 848, colAccent, 3)
		drawLineH(canvas, int(cx+sw/2+30), int(cx+sw/2+90), 848, colAccent, 3)
	}
}

// ---- 落盘与旧图清理 ----

func randHex8() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 失败极罕见；退化到时间戳（文件名唯一性仍够用）
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(b[:])
}

// writeCoverFile 复刻 _write_generated_cover 的落盘部分：版本化文件
// 名 library-covers/<guid>.<8 位随机十六进制>.webp，tmp＋fsync＋
// rename 原子发布。返回相对路径（写回 DB 用）。
func writeCoverFile(imageDir, guid string, data []byte) (string, error) {
	rel := "library-covers/" + guid + "." + randHex8() + ".webp"
	target, err := filepath.Abs(filepath.Join(imageDir, rel))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	tmp := fmt.Sprintf("%s.%d.%s.rendering", target, os.Getpid(), randHex8())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return rel, nil
}

// safeLibraryCoverRel 校验生成封面的相对路径（形如
// library-covers/<guid>.<ver>.webp）：必须是 library-covers/ 下的
// 纯相对路径，不含 NUL、反斜杠、.. 或多余分隔符，防目录穿越。
// 命中返回规范化后的平台路径，否则 ("", false)。
func safeLibraryCoverRel(rel string) (string, bool) {
	if rel == "" || strings.ContainsRune(rel, 0) || strings.Contains(rel, ":") {
		return "", false
	}
	slashed := strings.ReplaceAll(rel, `\`, "/")
	if strings.HasPrefix(slashed, "/") {
		return "", false
	}
	clean := path.Clean(slashed)
	if clean != slashed || !strings.HasPrefix(clean, "library-covers/") {
		return "", false
	}
	if clean == "library-covers" || strings.Contains(clean, "..") {
		return "", false
	}
	return filepath.FromSlash(clean), true
}

// localPathForCleanup 定位旧封面文件：
//   - 生成封面的相对路径 library-covers/<guid>.<ver>.webp（审计 M-4：
//     每日轮换写出新版本后，旧版本按相对路径用 filepath.Join(imageDir,
//     rel) 定位并真删；旧实现把它当 URL 哈希成不存在的路径，导致旧
//     封面永久堆积占盘）。路径经 safeLibraryCoverRel 校验并在
//     imageDir 内复核，防穿越。
//   - 其余入参（历史外部 URL 等）保持 image_store.local_path 的
//     内容寻址口径（sha1 前 24 位＋扩展名，两位分片）。
func localPathForCleanup(imageDir, s string) string {
	noQuery := strings.SplitN(s, "?", 2)[0]
	if rel, ok := safeLibraryCoverRel(noQuery); ok {
		if absDir, err := filepath.Abs(imageDir); err == nil {
			p := filepath.Join(absDir, rel)
			if within, rerr := filepath.Rel(absDir, p); rerr == nil &&
				within != ".." && !strings.HasPrefix(within, ".."+string(filepath.Separator)) &&
				!filepath.IsAbs(within) {
				return p
			}
		}
		return ""
	}
	ext := strings.ToLower(filepath.Ext(noQuery))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif":
	default:
		ext = ".jpg"
	}
	digest := sha1.Sum([]byte(s))
	d := hex.EncodeToString(digest[:])[:24]
	return filepath.Join(imageDir, d[:2], d+ext)
}

// cleanupOldCover 复刻 _cleanup_old_cover_by_path：算出旧图路径、
// 文件在才删，删失败只忽略（Python 只记 debug 日志）。
func cleanupOldCover(imageDir, old string) {
	if old == "" {
		return
	}
	p := localPathForCleanup(imageDir, old)
	if p == "" {
		return
	}
	if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
		_ = os.Remove(p)
	}
}
