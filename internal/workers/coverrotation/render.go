package coverrotation

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gen2brain/webp"
	_ "golang.org/x/image/bmp" // 解码广度对齐 Pillow
	"golang.org/x/image/font"
	_ "golang.org/x/image/tiff" // 解码广度对齐 Pillow

	_ "image/gif"  // 注册 GIF 解码
	_ "image/jpeg" // 注册 JPEG 解码
	_ "image/png"  // 注册 PNG 解码
)

// 本文件复刻 Python library_cover_render.py 的渲染语义（选图在
// pgstore.go；这里是拼图与出图）：1920×1080 画布、三种模板
// （poster/visual/filmstrip）、标题变量替换、字体缺失省略文字、
// WebP quality=86/method=5 输出。渲染像素不要求与 PIL 逐字一致
// （Go 图像栈重写，判据见规格 §21.3），但尺寸、版式几何、元素
// 齐全性逐项对齐。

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
// 编码 WebP。
type FileRenderer struct {
	cfg    Config
	fonts  *fontLoader
	client *http.Client
	now    func() time.Time
	log    *slog.Logger
}

// NewFileRenderer 建默认渲染器。
func NewFileRenderer(cfg Config) *FileRenderer {
	return &FileRenderer{
		cfg:    cfg,
		fonts:  newFontLoader(cfg),
		client: &http.Client{Timeout: 15 * time.Second},
		now:    time.Now,
		log:    slog.Default().With("runner", "cover_daily_rotation"),
	}
}

// RenderCover 复刻 render_cover_bytes＋regenerate_cover_for_library
// 的标题口径：模板非法回退 poster；标题 = cover_title 非空优先、
// 否则库名；副标题 = cover_subtitle（可空）。拼不出图返回 nil。
func (fr *FileRenderer) RenderCover(ctx context.Context, store Store, lib Library) ([]byte, error) {
	template := strVal(lib.CoverTemplate)
	if !validTemplate(template) {
		template = DefaultTemplate
	}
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
	title := strVal(lib.CoverTitle)
	if title == "" {
		title = lib.Name
	}
	year := fr.now().Year()
	titleText := RenderText(title, lib.Name, strVal(lib.CollectionType), year)
	subText := RenderText(strVal(lib.CoverSubtitle), lib.Name, strVal(lib.CollectionType), year)
	return fr.renderCollage(ctx, posters, backdrop, template, titleText, subText), nil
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
func (fr *FileRenderer) openSource(ctx context.Context, src string) image.Image {
	var data []byte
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
		data, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil
		}
	} else {
		var err error
		data, err = os.ReadFile(src)
		if err != nil {
			return nil
		}
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	return img
}

// posterCard 复刻 _poster_card：投影＋本体＋细边框；打不开返回 false
// （调用方的排布位置照常推进，与 Python 一致）。
func (fr *FileRenderer) posterCard(ctx context.Context, canvas *image.RGBA, src string, box image.Rectangle, borderAlpha int) bool {
	srcImg := fr.openSource(ctx, src)
	if srcImg == nil {
		return false
	}
	card := coverFit(toOpaque(srcImg), box.Dx(), box.Dy(), 0.5)
	dropShadow(canvas, box)
	paste(canvas, card, box.Min.X, box.Min.Y)
	strokeRoundedRect(canvas, box, 10, 2, borderAlpha)
	return true
}

// templateVisual 复刻 _template_visual：宽底图压暗铺满＋三张海报
// 右侧错落＋左下角大标题。
func (fr *FileRenderer) templateVisual(ctx context.Context, canvas *image.RGBA, posters []string, backdrop, titleText, subText string) {
	var bgImg image.Image
	if backdrop != "" {
		bgImg = fr.openSource(ctx, backdrop)
	}
	if bgImg == nil {
		bgImg = fr.openSource(ctx, posters[0])
	}
	if bgImg == nil {
		fillAll(canvas, colInk)
	} else {
		bg := coverFit(toOpaque(bgImg), CanvasW, CanvasH, 0.42)
		blendSolid(bg, color.RGBA{8, 10, 16, 255}, 0.38)
		applyVignette(bg, 0.5)
		paste(canvas, bg, 0, 0)
	}
	bottomShade(canvas, 0.5, 215)

	pw, ph, gap := 300, 450, 36
	count := len(posters)
	total := count*pw + (count-1)*gap
	x := CanvasW - total - 90
	baseTop := 150
	for i, src := range posters {
		top := baseTop
		if !(count == 1 || i == count/2) {
			top += 46
		}
		fr.posterCard(ctx, canvas, src, image.Rect(x, top, x+pw, top+ph), 40)
		x += pw + gap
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
// 满幅＋三张小海报面板内居中。
func (fr *FileRenderer) templatePoster(ctx context.Context, canvas *image.RGBA, posters []string, backdrop, titleText, subText string) {
	rightW := 1180
	panelW := CanvasW - rightW + 60 // 800，含 60px 衔接带
	var bgImg image.Image
	if backdrop != "" {
		bgImg = fr.openSource(ctx, backdrop)
	}
	if bgImg == nil && len(posters) > 0 {
		bgImg = fr.openSource(ctx, posters[0])
	}
	if bgImg != nil {
		bg := coverFit(toOpaque(bgImg), rightW, CanvasH, 0.45)
		applyVignette(bg, 0.35)
		paste(canvas, bg, CanvasW-rightW, 0)
	}
	fillRect(canvas, 0, 0, panelW, CanvasH, colInk)
	fadeEdge(canvas, CanvasW-rightW-160)

	pw, ph, gap := 180, 270, 26
	count := len(posters)
	total := count*pw + max(0, count-1)*gap
	x0 := (panelW - total) / 2
	for i, src := range posters {
		x := x0 + i*(pw+gap)
		fr.posterCard(ctx, canvas, src, image.Rect(x, 620, x+pw, 620+ph), 36)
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
	x := (CanvasW - total) / 2
	for _, src := range posters {
		fr.posterCard(ctx, canvas, src, image.Rect(x, 170, x+pw, 170+ph), 30)
		x += pw + gap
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
