package readapi

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件对齐 image_routes.py + media_routes.py 的图片下发三端点。
// 与 Python 的写副作用差异（落盘本地化、修复入队、_remember_local_image
// 写库）见规格 §16：Go 只读面一律跳过，只走只读命中。

func sha1hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// imgResp 是一次图片下发的完整响应（供条件请求统一处理）。
type imgResp struct {
	status       int
	contentType  string
	etag         string
	lastModified string
	cacheControl string
	vary         string
	acceptRanges bool
	body         []byte
	filePath     string
}

// 图片缓存头。
//   - 公开媒体（匿名访客本就能通过 anonImageGate 取到的公开库条目图）
//     用 public，允许 Cloudflare 等共享缓存按 URL 缓存（2026-12-29
//     图片加载慢治本：此前一律 private，CF 恒 DYNAMIC 全部回源香港）；
//   - 受限库图片 / 必须登录才能取的人物图、厂牌 Logo 仍用 private，
//     只进浏览器私有缓存，绝不进共享缓存（URL 里可能带 api_key 凭据，
//     私有库海报不能被 CDN 串给别人）。
const (
	imgCacheControlPublic  = "public, max-age=86400, s-maxage=604800, stale-while-revalidate=86400"
	imgCacheControlPrivate = "private, max-age=86400"
)

// imgPolicy 是单次图片响应的缓存策略：cacheControl 决定能否进共享
// 缓存；vary 仅在请求没带非空 format 参数时为 "Accept"——此时输出
// 随 Accept 在 webp/jpg 间协商，必须声明 Vary: Accept 防 CDN 串格式；
// 显式带了 format（webp/jpg 等）时输出与 Accept 无关，不发 Vary，
// 让 CDN 可以放心缓存。
type imgPolicy struct {
	cacheControl string
	vary         string
}

// imagePolicy 组装缓存策略：public=公开媒体可共享缓存，formatPinned=
// 请求显式带非空 format 参数（输出格式已钉死）。
func imagePolicy(public, formatPinned bool) imgPolicy {
	cc := imgCacheControlPrivate
	if public {
		cc = imgCacheControlPublic
	}
	vary := ""
	if !formatPinned {
		vary = "Accept"
	}
	return imgPolicy{cacheControl: cc, vary: vary}
}

func notModified(r *http.Request, resp *imgResp) bool {
	if resp.etag != "" {
		if inm := r.Header.Get("If-None-Match"); inm != "" {
			for _, tag := range strings.Split(inm, ",") {
				tag = strings.TrimSpace(tag)
				if tag == "*" || tag == resp.etag || tag == "W/"+resp.etag {
					return true
				}
			}
		}
	}
	if ims := r.Header.Get("If-Modified-Since"); ims != "" && resp.lastModified != "" {
		lm, err1 := http.ParseTime(resp.lastModified)
		since, err2 := http.ParseTime(ims)
		if err1 == nil && err2 == nil && !lm.After(since) {
			return true
		}
	}
	return false
}

// emitImage 统一写出图片响应（with_conditional_get + 文件 Range）。
func (s *Server) emitImage(w http.ResponseWriter, r *http.Request, resp *imgResp) {
	h := w.Header()
	if resp.status == 200 && resp.etag != "" &&
		r.Method == http.MethodGet && notModified(r, resp) {
		// 304：透传五个头中存在的（对齐 with_conditional_get）。
		if resp.etag != "" {
			h.Set("ETag", resp.etag)
		}
		if resp.lastModified != "" {
			h.Set("Last-Modified", resp.lastModified)
		}
		if resp.cacheControl != "" {
			h.Set("Cache-Control", resp.cacheControl)
		}
		if resp.acceptRanges {
			h.Set("Accept-Ranges", "bytes")
		}
		if resp.contentType != "" {
			h.Set("Content-Type", resp.contentType)
		}
		if resp.vary != "" {
			h.Set("Vary", resp.vary)
		}
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if resp.contentType != "" {
		h.Set("Content-Type", resp.contentType)
	}
	if resp.etag != "" {
		h.Set("ETag", resp.etag)
	}
	if resp.lastModified != "" {
		h.Set("Last-Modified", resp.lastModified)
	}
	if resp.cacheControl != "" {
		h.Set("Cache-Control", resp.cacheControl)
	}
	if resp.vary != "" {
		h.Set("Vary", resp.vary)
	}
	if resp.filePath != "" {
		st, err := os.Stat(resp.filePath)
		if err != nil || !st.Mode().IsRegular() {
			writeDetail(w, 404, "Image not found")
			return
		}
		if resp.acceptRanges {
			h.Set("Accept-Ranges", "bytes")
		}
		f, err := os.Open(resp.filePath)
		if err != nil {
			writeDetail(w, 404, "Image not found")
			return
		}
		defer f.Close()
		// http.ServeContent 提供与 Starlette FileResponse 等价的
		// Range 行为（不可预先 WriteHeader，否则 206 被压成 200）。
		// HEAD 已在 routeHandler 方法闸回 405（DV-85），不达此处。
		http.ServeContent(w, r, "", st.ModTime(), f)
		return
	}
	h.Set("Content-Length", strconv.Itoa(len(resp.body)))
	w.WriteHeader(resp.status)
	_, _ = w.Write(resp.body)
}

// fileValidators 对齐 streaming._file_validators。
func fileValidators(st os.FileInfo) (etag, lastModified string) {
	etag = fmt.Sprintf("\"%d-%d\"", st.ModTime().Unix(), st.Size())
	lastModified = st.ModTime().UTC().Format(http.TimeFormat)
	return etag, lastModified
}

// serveImage 对齐 streaming.serve_image（FileResponse 路径）。
func (s *Server) serveImage(path string, pol imgPolicy) (*imgResp, *httpError) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, errNotFound("Image not found")
	}
	mediaType := "application/octet-stream"
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		mediaType = "image/jpeg"
	case ".png":
		mediaType = "image/png"
	case ".webp":
		mediaType = "image/webp"
	}
	etag, lm := fileValidators(st)
	return &imgResp{
		status: 200, contentType: mediaType, etag: etag, lastModified: lm,
		cacheControl: pol.cacheControl, vary: pol.vary, acceptRanges: true,
		filePath: path,
	}, nil
}

// serveThumbnail 对齐 image_store.serve_thumbnail（内存缓存 + 校验头）。
func (s *Server) serveThumbnail(path string, pol imgPolicy) (*imgResp, *httpError) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, errNotFound("Image not found")
	}
	name := filepath.Base(path)
	mediaType := "image/jpeg"
	if strings.HasSuffix(strings.ToLower(name), ".webp") {
		mediaType = "image/webp"
	}
	etag, lm := fileValidators(st)
	if data := s.thumbCache.get(name); data != nil {
		return &imgResp{
			status: 200, contentType: mediaType, etag: etag, lastModified: lm,
			cacheControl: pol.cacheControl, vary: pol.vary, body: data,
		}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errNotFound("Image not found")
	}
	s.thumbCache.put(name, data)
	return &imgResp{
		status: 200, contentType: mediaType, etag: etag, lastModified: lm,
		cacheControl: pol.cacheControl, vary: pol.vary, body: data,
	}, nil
}

// serveSized 对齐 _serve_sized。
func (s *Server) serveSized(src string, ew, eh *int, format string, pol imgPolicy) (*imgResp, *httpError) {
	sized := src
	if ew != nil || eh != nil {
		if st, err := os.Stat(src); err == nil && st.Mode().IsRegular() {
			if v := s.resizedVariant(src, ew, eh, format); v != "" {
				sized = v
			}
		}
	}
	if isThumbVariant(sized) {
		return s.serveThumbnail(sized, pol)
	}
	// 对齐 _serve_sized：变体名不是内容摘要名（is_thumb_variant 为
	// 假）时回退发原图 src，而不是变体文件本身。
	return s.serveImage(src, pol)
}

// ---- 图片源链（api._image_chain / _first_image） ----

func (dc *dtoCtx) imageSrcs(it *Item, kind string) []string {
	var remote, local string
	if kind == "Primary" {
		remote, local = strVal(it.PrimaryImageURL), strVal(it.PosterPath)
	} else {
		remote, local = strVal(it.BackdropImageURL), strVal(it.BackdropPath)
	}
	if local != "" && dc.s.isCachedPath(local) {
		if st, err := os.Stat(local); err == nil && st.Mode().IsRegular() {
			return []string{local, remote}
		}
	}
	return []string{remote, local}
}

// imageChain 对齐 _image_chain（含 L2 人工覆盖层）。
func (s *Server) imageChain(dc *dtoCtx, it *Item, kind string) []string {
	var chain []string
	if envx.Int(s.cfg.Get("ITEM_ARTWORK_OVERRIDE_ENABLED", ""), 0, 0, 1) > 0 &&
		(kind == "Primary" || kind == "Backdrop") {
		if url := s.store.artworkOverride(dc.ctx, it.ID, kind); url != "" {
			chain = append(chain, url)
		}
	}
	chain = append(chain, dc.imageSrcs(it, kind)...)
	if it.ItemType == "episode" || it.ItemType == "season" {
		var parents []*Item
		if it.ParentID != nil {
			if p := dc.relation(it.ParentID); p != nil && dc.visibleInSession(p) {
				parents = append(parents, p)
			}
		}
		if it.SeriesID != nil {
			dup := false
			for _, p := range parents {
				if p.ID == *it.SeriesID {
					dup = true
					break
				}
			}
			if !dup {
				if sr := dc.relation(it.SeriesID); sr != nil {
					parents = append(parents, sr)
				}
			}
		}
		for _, p := range parents {
			chain = append(chain, dc.imageSrcs(p, kind)...)
		}
	}
	seen := map[string]bool{}
	out := chain[:0]
	for _, src := range chain {
		if src == "" || seen[src] {
			continue
		}
		seen[src] = true
		out = append(out, src)
	}
	return out
}

// firstImage 对齐 _first_image。
func (s *Server) firstImage(dc *dtoCtx, it *Item, kind string) string {
	for _, src := range s.imageChain(dc, it, kind) {
		if src != "" {
			return src
		}
	}
	return ""
}

// ---- 匿名图片门（media_routes._anon_image_gate） ----

func (s *Server) anonImageGate(ctx context.Context, r *http.Request, item *Item, libraryID *int64, imageType string) *httpError {
	if item != nil {
		libraryID = item.LibraryID
	}
	typ := imageType
	if !(typ == "Primary" || typ == "Backdrop" || typ == "Logo") {
		return &httpError{Status: 401, Detail: "Invalid access token"}
	}
	if !s.libraryPubliclyVisible(ctx, libraryID) {
		return &httpError{Status: 401, Detail: "Invalid access token"}
	}
	key := "image-anon:" + s.clientIP(r)
	if ok, _ := s.anonLimiter.Check(key, 600, 60); !ok {
		return &httpError{Status: 429, Detail: "Too many requests"}
	}
	return nil
}

// ---- 人物图（_serve_person_image） ----

// servePersonImage 下发人物图。人物图路由要求登录（get_emby_user），
// 不属于匿名可取的公开媒体，pol.cacheControl 恒为 private。
func (s *Server) servePersonImage(ctx context.Context, name string, ew, eh *int, format string, pol imgPolicy) (*imgResp, *httpError) {
	image, err := s.store.personImageByName(ctx, name)
	if err != nil || image == "" || !(strings.HasPrefix(image, "http://") || strings.HasPrefix(image, "https://")) {
		return nil, errNotFound("Image not found")
	}
	if local := s.landedPath(&image); local != "" {
		if st, err := os.Stat(local); err == nil && st.Mode().IsRegular() {
			return s.serveSized(local, ew, eh, format, pol)
		}
	}
	// Go 只读偏差与条目图同口径（规格 §16）：人物图没有任何落盘
	// 管线（refreshperson 只写 DB 地址、janitor 巡检只管条目海报），
	// 存量落盘命中只有个位数百分比——未落盘时直接代理远程原图，
	// 不许整排 404（2026-12-04 详情页演职头像全破图实证）。代理
	// 失败或远程 >=400 才回 404。
	body, contentType, status, perr := s.proxyRemoteImage(ctx, image)
	if perr != nil || status >= 400 {
		return nil, errNotFound("Image not found")
	}
	if shrunk, ok := s.shrinkImageBytes(body, ew, format); ok {
		body = shrunk
		if format == "webp" {
			contentType = "image/webp"
		} else {
			contentType = "image/jpeg"
		}
	}
	return &imgResp{
		status: 200, contentType: contentType,
		cacheControl: pol.cacheControl, vary: pol.vary, body: body,
	}, nil
}

// ---- 条目图 impl（media_routes._item_image_impl） ----

// 公开库图片尺寸封顶口径（2026-12-30 档位收口 + 匿名/登录统一）：
//   - Primary（竖版海报）：≤640（2026-12-30 包 C 从 600 提到 640，阶梯里本来
//     就有 640 档）。列表/搜索/详情卡片展示宽度 ≤320 CSS px（2x 屏 600 档正好
//     覆盖 300px 卡宽）；首页 Hero 无 backdrop 时用竖图兜底铺全幅，以及 3x 大屏
//     详情海报（220 CSS px ×3 = 660），600 都差一口气 → 640 档改善观感，字节只
//     多 ~7%。
//   - Backdrop（横版背景）：≤1280。与 EMBY_THUMB_WIDTHS 阶梯最大档一致
//     （前端 1600 请求本就被 snapWidth 压到 1280），宽屏 hero 足够。
//   - 其它类型（Thumb/Art/Logo）保持既有口径：不给缺省宽度，只做阶梯吸附。
//
// 公开库图片响应带 public, max-age=86400 进 Cloudflare 共享缓存；以前只对
// 匿名请求封顶，同一 URL 谁先预热就缓存谁的尺寸（匿名 600 / 登录原图 800+），
// 造成串档。现在公开库无论匿名还是登录都走同一封顶 + 同一阶梯，同一 URL
// 必定得到同一份字节。受限库图片是 private 不进共享缓存，保持既有逻辑。
const (
	publicPrimaryImageMaxWidth  = 640
	publicBackdropImageMaxWidth = 1280
)

// publicImageWidth 返回公开库图片的统一宽度：缺省给封顶档（Primary 640 /
// Backdrop 1280），显式请求超封顶压回封顶值，吸附到 EMBY_THUMB_WIDTHS
// 阶梯（同 resizedVariant 的 snapWidth 口径），snap 之后再 min(cap) 一次兜底
// ——若自定义阶梯缺封顶档（如没配 600/640），snap 会往上取更大档，兜底把
// 它压回封顶值，保证匿名与登录同 URL 同尺寸且绝不超过封顶。
func (s *Server) publicImageWidth(imageType string, ew *int) *int {
	capWidth := 0
	switch imageType {
	case "Primary":
		capWidth = publicPrimaryImageMaxWidth
	case "Backdrop":
		capWidth = publicBackdropImageMaxWidth
	}
	if ew == nil {
		if capWidth == 0 {
			return nil
		}
		v := capWidth
		return &v
	}
	v := *ew
	if capWidth > 0 && v > capWidth {
		v = capWidth
	}
	snapped := s.snapWidth(&v)
	if capWidth > 0 && snapped != nil && *snapped > capWidth {
		c := capWidth
		return &c
	}
	return snapped
}

func (s *Server) itemImageImpl(r *http.Request, params map[string]string, user *User) (*imgResp, *httpError) {
	ctx := r.Context()
	itemID := params["id"]
	imageType := params["type"]
	ew := s.pickDim(qget(r, "maxWidth"), qget(r, "w"))
	eh := s.pickDim(qget(r, "maxHeight"), qget(r, "h"))
	formatParam := qget(r, "format")
	imgFmt := "jpg"
	if wantsWebp(formatParam, r.Header.Get("Accept")) {
		imgFmt = "webp"
	}
	// format 非空时 wantsWebp 只看 format 字面、不再看 Accept，输出
	// 格式已钉死；只有没传 format 时响应才随 Accept 变化（需要 Vary）。
	formatPinned := formatParam != ""
	anon := user == nil
	dc := s.newDtoCtx(ctx, user)

	// —— 库封面分支（仅 Primary） ——
	var derivedItem *Item
	if imageType == "Primary" {
		if lib, _ := s.store.libraryByGUID(ctx, itemID); lib != nil {
			if anon {
				lid := lib.ID
				if herr := s.anonImageGate(ctx, r, nil, &lid, "Primary"); herr != nil {
					return nil, herr
				}
			} else {
				allowed := s.effectiveIDsSafe(ctx, user)
				if allowed != nil && !allowed[lib.ID] {
					return nil, &httpError{Status: 403, Detail: "Library not accessible"}
				}
			}
			// 公开库封面对任何匿名访客都本可取到（anonImageGate 口径），
			// 可进共享缓存；受限库保持 private。公开库封面的尺寸封顶口径
			// 同样匿名/登录一致（见 publicImageWidth）。
			libPublic := s.libraryPubliclyVisible(ctx, &lib.ID)
			libPol := imagePolicy(libPublic, formatPinned)
			libEw := ew
			if libPublic {
				libEw = s.publicImageWidth("Primary", ew)
			}
			if lib.CoverPath != nil && *lib.CoverPath != "" {
				coverAbs := *lib.CoverPath
				if !filepath.IsAbs(coverAbs) {
					coverAbs = filepath.Join(s.imageDir(), coverAbs)
				}
				coverAbs = filepath.Clean(coverAbs)
				if st, err := os.Stat(coverAbs); err == nil && st.Mode().IsRegular() {
					return s.serveSized(coverAbs, libEw, eh, imgFmt, libPol)
				}
				return nil, errNotFound("Image not found")
			}
			if lib.IsVirtual {
				derived := s.derivedLibraryCover(ctx, lib, false)
				if (derived.source == "borrow" || derived.source == "fallback") && derived.itemID != nil {
					derivedItem, _ = s.store.itemByID(ctx, *derived.itemID)
					if derivedItem == nil {
						return nil, errNotFound("Item not found")
					}
				} else if derived.source == "svg" {
					return svgResp(libPol.cacheControl), nil
				}
			}
			if lib.Kind == "dynamic" {
				derived := s.derivedLibraryCover(ctx, lib, true)
				if derived.source == "borrow" && derived.itemID != nil {
					derivedItem, _ = s.store.itemByID(ctx, *derived.itemID)
					if derivedItem == nil {
						return nil, errNotFound("Item not found")
					}
				} else if derived.source == "svg" {
					return svgResp(libPol.cacheControl), nil
				}
			}
		}
	}

	// —— 条目解析 ——
	item := derivedItem
	if item == nil {
		item, _ = s.store.itemByGUID(ctx, itemID, true)
	}
	if item == nil {
		if imageType == "Primary" && isAllDigits(itemID) {
			if pid, err := strconv.ParseInt(itemID, 10, 64); err == nil {
				if person := dc.personByID(pid); person != nil {
					if anon {
						return nil, &httpError{Status: 401, Detail: "Invalid access token"}
					}
					return s.servePersonImage(ctx, strVal(person.Name), ew, eh, imgFmt,
						imagePolicy(false, formatPinned))
				}
			}
		}
		if vs := s.virtualSeasonSeries(ctx, itemID); vs != nil {
			item = vs
		}
	}
	// —— 合成 facet 项（Studio/Network）厂牌 logo：按 guid 取
	// TMDB logo 直代理出图（与条目图远程分支同口径）；无 logo
	// 时 404，不回落借图封面（PR-3：没有 logo 的留空，不做
	// fallback）。匿名请求 fail-closed（logo 不挂任何库，无
	// 匿名门可放行）；logo 原样下发、不缩图（PNG 透明通道
	// 缩成 JPEG 会丢 alpha，卡片行要的就是透明底 logo）。
	if item == nil && imageType == "Logo" {
		url := s.facetLogoURL(ctx, itemID)
		if url == "" {
			return nil, errNotFound("Image not found")
		}
		if anon {
			if herr := s.anonImageGate(ctx, r, nil, nil, "Logo"); herr != nil {
				return nil, herr
			}
		}
		body, contentType, status, perr := s.proxyRemoteImage(r.Context(), url)
		if perr != nil || status >= 400 {
			return nil, errNotFound("Image not found")
		}
		// 厂牌 Logo 匿名 fail-closed（必须登录），不进共享缓存。
		logoPol := imagePolicy(false, formatPinned)
		return &imgResp{
			status: 200, contentType: contentType,
			cacheControl: logoPol.cacheControl, vary: logoPol.vary, body: body,
		}, nil
	}
	// —— 合成 facet 项（Genre/Studio）派生封面：借图条目落回
	// 通用条目路径，下方可见性与出图口径与真实条目一致；无可用
	// 成员时维持 404（见 facetcover.go）。
	if item == nil && (imageType == "Primary" || imageType == "Backdrop") {
		if coverItem := s.facetCoverItem(ctx, itemID, imageType); coverItem != nil {
			item = coverItem
		}
	}
	if item == nil {
		return nil, errNotFound("Image not found")
	}

	// —— 可见性 ——
	if !anon {
		allowed := s.effectiveIDsSafe(ctx, user)
		if !itemVisible(allowed, item) {
			return nil, &httpError{Status: 403, Detail: "Library not accessible"}
		}
	} else {
		if herr := s.anonImageGate(ctx, r, item, nil, imageType); herr != nil {
			return nil, herr
		}
	}

	switch imageType {
	case "Primary", "Backdrop", "Art", "Thumb", "Logo":
	default:
		return nil, errNotFound("Image not found")
	}
	// 公开库条目图 = 匿名访客本就能经 anonImageGate 取到的公开媒体 →
	// 允许共享缓存；受限库条目图保持 private（URL 含 api_key，不能
	// 让 CDN 缓存后串给别人）。
	public := s.libraryPubliclyVisible(ctx, item.LibraryID)
	pol := imagePolicy(public, formatPinned)
	if public {
		// 公开库图片进 CF 共享缓存，同一 URL 的尺寸必须与请求者登录态无关：
		// 统一套用 publicImageWidth 封顶 + 阶梯吸附（匿名/登录一致）。
		ew = s.publicImageWidth(imageType, ew)
	}
	kind := "Backdrop"
	if imageType == "Primary" {
		kind = "Primary"
	}
	src := s.firstImage(dc, item, kind)
	if src == "" {
		return nil, errNotFound("Image not found")
	}
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		if local := s.landedPath(&src); local != "" {
			if st, err := os.Stat(local); err == nil && st.Mode().IsRegular() {
				return s.serveSized(local, ew, eh, imgFmt, pol)
			}
		}
		// Go 只读偏差：不落盘本地化，直接代理（见规格 §16）。
		body, contentType, status, perr := s.proxyRemoteImage(r.Context(), src)
		if perr != nil || status >= 400 {
			return nil, errNotFound("Image not found")
		}
		if public {
			// 公开库远程图同样按统一封顶缩图（匿名/登录一致，避免同一 URL
			// 一份是原图一份是缩略图写进 CF）；受限库仅登录可见不进共享缓存，
			// 保持既有原图代理口径。
			if shrunk, ok := s.shrinkImageBytes(body, ew, imgFmt); ok {
				body = shrunk
				if imgFmt == "webp" {
					contentType = "image/webp"
				} else {
					contentType = "image/jpeg"
				}
			}
		}
		return &imgResp{
			status: 200, contentType: contentType,
			cacheControl: pol.cacheControl, vary: pol.vary, body: body,
		}, nil
	}
	// 本地源。
	if st, err := os.Stat(src); err != nil || !st.Mode().IsRegular() {
		return nil, errNotFound("Image not found")
	}
	return s.serveSized(src, ew, eh, imgFmt, pol)
}

// svgResp 返回虚拟/动态库的 SVG 占位封面：固定字节、不随 Accept
// 或 format 变化，因此不带 Vary。
func svgResp(cacheControl string) *imgResp {
	return &imgResp{
		status: 200, contentType: "image/svg+xml",
		cacheControl: cacheControl, body: svgPlaceholderBytes,
	}
}

// virtualSeasonSeries 对齐 _virtual_season_series 回退。
func (s *Server) virtualSeasonSeries(ctx context.Context, guid string) *Item {
	dbID, _, ok := parseVirtualSeasonID(guid)
	if !ok {
		return nil
	}
	it, _ := s.store.itemByID(ctx, dbID)
	if it == nil || it.ItemType != "series" {
		return nil
	}
	return it
}

// ---- 路由 handler ----

func (s *Server) handleItemImage(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user, herr := s.optionalUser(r.Context(), r)
	staleCookie := false
	if herr != nil {
		if !imageCookieOnly(r) {
			w.Header().Set("Cache-Control", "no-store")
			s.fail(w, r, herr)
			return
		}
		// 2026-12-30 治本：唯一凭据是图片 HttpOnly Cookie 但过期/被吊销。
		// 公开库图片仍按匿名取（不让陈旧 Cookie 把全站公开海报打成 401）；
		// 同时下发清除失效 Cookie。受限库图片在下面保留 401（不收敛 404）。
		staleCookie = true
		webauth.ClearImageCookie(w, r)
		user = nil
	}
	resp, herr := s.itemImageImpl(r, params, user)
	if herr != nil {
		// 无凭据时外层收敛 404（F5-C），429 除外；过期 Cookie 请求受限图
		// 保留 401（安全红线：401 no-store，不缓存）。
		if user == nil && herr.Status != 429 && !(staleCookie && herr.Status == 401) {
			herr = errNotFound("Image not found")
		}
		// 错误响应不缓存（全站 SecurityHeaders 中间件也会 setdefault no-store，
		// 这里显式写一份，直调 handler 的单测也得到同一口径）。
		w.Header().Set("Cache-Control", "no-store")
		s.fail(w, r, herr)
		return
	}
	if staleCookie {
		// 本响应带 Set-Cookie 清陈旧 Cookie，不让共享缓存（CF）把带 Set-Cookie
		// 的这次响应存下来；下一次无 Cookie 的匿名请求即可正常进 public 缓存。
		resp.cacheControl = imgCacheControlPrivate
	}
	s.emitImage(w, r, resp)
}

func (s *Server) handlePersonImage(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user, herr := s.requireUser(r.Context(), r)
	if herr != nil {
		if imageCookieOnly(r) {
			// 失效 Cookie 顺手下发清除，下次请求不再带陈旧凭据。
			webauth.ClearImageCookie(w, r)
		}
		w.Header().Set("Cache-Control", "no-store")
		s.fail(w, r, herr)
		return
	}
	_ = user
	ew := s.pickDim(qget(r, "maxWidth"), qget(r, "w"))
	eh := s.pickDim(qget(r, "maxHeight"), qget(r, "h"))
	formatParam := qget(r, "format")
	imgFmt := "jpg"
	if wantsWebp(formatParam, r.Header.Get("Accept")) {
		imgFmt = "webp"
	}
	resp, herr := s.servePersonImage(r.Context(), params["name"], ew, eh, imgFmt,
		imagePolicy(false, formatParam != ""))
	if herr != nil {
		w.Header().Set("Cache-Control", "no-store")
		s.fail(w, r, herr)
		return
	}
	s.emitImage(w, r, resp)
}
