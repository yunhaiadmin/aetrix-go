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
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gen2brain/webp"
	_ "golang.org/x/image/bmp" // 解码广度对齐 Pillow
	"golang.org/x/image/font"
	_ "golang.org/x/image/tiff" // 解码广度对齐 Pillow
	"golang.org/x/sync/errgroup"

	_ "image/gif"  // 注册 GIF 解码
	_ "image/jpeg" // 注册 JPEG 解码
	_ "image/png"  // 注册 PNG 解码
)

// 本文件复刻 Python library_cover_render.py 的渲染语义（选图在
// pgstore.go；这里是拼图与出图）：1920×1080 画布、三种模板
// （poster/visual/filmstrip）、标题变量替换、WebP quality=86/
// method=5 输出。渲染像素不要求与 PIL 逐字一致（Go 图像栈重写，
// 判据见规格 §21.3），但尺寸、版式几何、元素齐全性逐项对齐。
// 一处刻意偏离 Python：模板要排字而字体不可用时响亮报错
// （ErrFontUnavailable），不再静默省略文字出无字图；只有标题与
// 副标题都为空的显式无字渲染才允许无字体出图。

const (
	CanvasW = 1920
	CanvasH = 1080
)

// Templates 是合法模板名（与 Python TEMPLATES 同值）。
var Templates = []string{"poster", "visual", "filmstrip"}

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
// 不重复解码）；字体 Face 由 fontLoader 缓存。
type FileRenderer struct {
	cfg    Config
	fonts  *fontLoader
	client *http.Client
	now    func() time.Time
	log    *slog.Logger
	cache  *srcCache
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

// RenderCover 复刻 render_cover_bytes＋regenerate_cover_for_library
// 的标题口径：模板非法回退 poster；标题 = cover_title 非空优先、
// 否则库名；副标题 = cover_subtitle（可空）。拼不出图返回 nil。
func (fr *FileRenderer) RenderCover(ctx context.Context, store Store, lib Library) ([]byte, error) {
	template := strVal(lib.CoverTemplate)
	if !validTemplate(template) {
		template = DefaultTemplate
	}
	title := strVal(lib.CoverTitle)
	if title == "" {
		title = lib.Name
	}
	return fr.renderWith(ctx, store, lib, template, title, strVal(lib.CoverSubtitle))
}

// RenderCoverCustom 复刻 render_cover_bytes：模板/标题/副标题由调用
// 方给定（标题不回退库名，空标题即无字渲染）；拼不出图返回 nil；
// 标题/副标题非空而字体不可用时返回 ErrFontUnavailable。
func (fr *FileRenderer) RenderCoverCustom(ctx context.Context, store Store,
	lib Library, template, title, subtitle string) ([]byte, error) {
	if !validTemplate(template) {
		template = DefaultTemplate
	}
	return fr.renderWith(ctx, store, lib, template, title, subtitle)
}

func (fr *FileRenderer) renderWith(ctx context.Context, store Store,
	lib Library, template, title, subtitle string) ([]byte, error) {
	need := templatePosterCount
	if template == "filmstrip" {
		need = templateFilmstripCount
	}
	posters, err := store.PickPosters(ctx, lib, need)
	if err != nil {
		return nil, err
	}
	var backdrop string
	if len(posters) > 0 && template != "filmstrip" {
		backdrop, err = store.PickBackdrop(ctx, lib)
		if err != nil {
			return nil, err
		}
		if backdrop == "" {
			backdrop = posters[0]
		}
	}
	year := fr.now().Year()
	titleText := RenderText(title, lib.Name, strVal(lib.CollectionType), year)
	subText := RenderText(subtitle, lib.Name, strVal(lib.CollectionType), year)
	if err := fr.requireFonts(titleText, subText); err != nil {
		return nil, err
	}
	return fr.renderCollage(ctx, posters, backdrop, template, titleText, subText), nil
}

// ErrFontUnavailable 模板需要排字但 NotoSansSC 字体加载失败。
// 2026-12-04 起生产字体文件随阶段目录重建丢失，渲染器按旧口径
// 静默省略全部文字、三天生成了三代无字封面才被用户发现——从此
// 缺字体必须让生成失败并把原因带出去（轮换计 failed、管理端
// 接口回错误详情），不许再产出无字图冒充成功。
var ErrFontUnavailable = errors.New("封面字体不可用")

// requireFonts 标题/副标题非空时对应粗细的字体必须可用；两者都
// 为空是显式无字渲染，不要求字体。
func (fr *FileRenderer) requireFonts(titleText, subText string) error {
	if titleText != "" && !fr.fonts.available(true) {
		return fmt.Errorf("%w：粗体 NotoSansSC-Bold.ttf 未能加载（查找目录：%s）",
			ErrFontUnavailable, strings.Join(fr.fonts.dirs, "、"))
	}
	if subText != "" && !fr.fonts.available(false) {
		return fmt.Errorf("%w：常规体 NotoSansSC-Regular.ttf 未能加载（查找目录：%s）",
			ErrFontUnavailable, strings.Join(fr.fonts.dirs, "、"))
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

// renderCollage 复刻 render_collage_bytes：海报截到模板所需张数、
// 无海报返回 nil；poster/visual 无横图时用第一张海报顶上。
func (fr *FileRenderer) renderCollage(ctx context.Context, posters []string, backdrop, template, titleText, subText string) []byte {
	if !validTemplate(template) {
		template = DefaultTemplate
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

// localPathForCleanup 复刻 image_store.local_path：把入参当 URL 做
// 内容寻址（sha1 前 24 位＋扩展名，两位分片）。注意：旧封面的相对
// 路径（library-covers/<guid>.<ver>.webp）喂进来会被哈希成一个
// 并不存在的路径——Python 的 _cleanup_old_cover_by_path 因此对
// 生成封面实际删不到文件（旧文件保留）。本函数逐字复刻该口径，
// 保证两边的文件集合终态一致；这是现行行为而非新决定，若将来要
// 真删旧图，须 Python/Go 两边一起改口径。
func localPathForCleanup(imageDir, s string) string {
	noQuery := strings.SplitN(s, "?", 2)[0]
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
	if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
		_ = os.Remove(p)
	}
}
