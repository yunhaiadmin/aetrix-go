package biz

// S5a F4：库封面自动生成（api/library_cover.py）：preview / render /
// regenerate。渲染走第 4 步 coverrotation 引擎（像素口径见规格 §21.3，
// 非逐字一致）；落盘/落库/失败保旧的语义逐条对齐 Python。
// 写审计走 emby 写审计中间件（/api/admin/emby 前缀）。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/coverrotation"
)

// coverTemplates 是管理端可写的封面版式：只剩友站式撕纸拼贴
// collage（旧 poster/visual/filmstrip 已于 2027-01-01 一致化删除；
// 旧名传入按 collage 兼容，见 normalizeCoverTemplate）。
var coverTemplates = []string{coverrotation.CollageTemplate}

// normalizeCoverTemplate 把封面版式名归一：collage 与旧三样式名
// （poster/visual/filmstrip，旧客户端/存量数据）都归一为 collage；
// 空与未知值返回 ("", false)，由调用方决定报错还是原样保留。
func normalizeCoverTemplate(v string) (string, bool) {
	switch strings.TrimSpace(v) {
	case coverrotation.CollageTemplate, "poster", "visual", "filmstrip":
		return coverrotation.CollageTemplate, true
	}
	return "", false
}

var (
	coverRunMu      sync.Mutex
	coverRunningSet = map[int64]bool{}
)

type coverLibRow struct {
	id             int64
	guid           string
	name           string
	collectionType *string
	kind           *string
	coverPath      *string
	coverTemplate  *string
	coverTitle     *string
	coverSubtitle  *string
	coverSource    *string
}

func (s *Server) loadCoverLib(ctx context.Context, libID int64) (*coverLibRow, error) {
	var l coverLibRow
	err := s.pool.QueryRow(ctx, `
		SELECT id, guid, name, collection_type, kind, cover_path,
		       cover_template, cover_title, cover_subtitle, cover_source
		FROM emby_libraries WHERE id=$1`, libID).Scan(
		&l.id, &l.guid, &l.name, &l.collectionType, &l.kind, &l.coverPath,
		&l.coverTemplate, &l.coverTitle, &l.coverSubtitle, &l.coverSource)
	if err != nil {
		return nil, err
	}
	return &l, nil
}

func (l *coverLibRow) toRotationLib() coverrotation.Library {
	return coverrotation.Library{
		ID: l.id, GUID: l.guid, Name: l.name,
		CollectionType: l.collectionType, Kind: l.kind,
		CoverPath: l.coverPath, CoverTemplate: l.coverTemplate,
		CoverTitle: l.coverTitle, CoverSubtitle: l.coverSubtitle,
		CoverSource: l.coverSource,
	}
}

func validateCoverTemplate(raw *string) (string, *httpError) {
	v := ""
	if raw != nil {
		v = *raw
	}
	if tpl, ok := normalizeCoverTemplate(v); ok {
		return tpl, nil
	}
	return "", &httpError{Status: http.StatusBadRequest, Detail: "封面版式已统一为撕纸拼贴（collage），请启用自动生成后再试"}
}

// payloadStr 取 dict 里的字符串字段（非字符串按 Python 的
// (payload.get(k) or "") 近似：仅字符串与空值有意义）。
func payloadStr(body *PyObj, key string) string {
	v, ok := body.Get(key)
	if !ok || v == nil {
		return ""
	}
	if s, isStr := v.(string); isStr {
		return s
	}
	return ""
}

func (s *Server) renderCoverBytes(ctx context.Context, lib *coverLibRow,
	template, title, subtitle string) ([]byte, error) {
	renderer := coverrotation.NewFileRenderer(coverrotation.Config{})
	store := coverrotation.NewPgStore(s.pool)
	return renderer.RenderCoverCustom(ctx, store, lib.toRotationLib(),
		template, title, subtitle)
}

func randHex8() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// writeGeneratedCover 对齐 _write_generated_cover：版本化文件名先落盘，
// DB 由调用方提交；返回 (新相对路径, 待清理旧相对路径)。
func writeGeneratedCover(lib *coverLibRow, data []byte) (string, *string, error) {
	relative := filepath.Join("library-covers",
		lib.guid+"."+randHex8()+".webp")
	target, err := filepath.Abs(filepath.Join(imageDirBiz(), relative))
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", nil, err
	}
	temporary := target + "." + itoa(os.Getpid()) + "." + randHex8() + ".rendering"
	f, err := os.OpenFile(temporary, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", nil, err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(temporary)
		return "", nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(temporary)
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		os.Remove(temporary)
		return "", nil, err
	}
	if err := os.Rename(temporary, target); err != nil {
		os.Remove(temporary)
		return "", nil, err
	}
	var old *string
	if lib.coverPath != nil && *lib.coverPath != "" && *lib.coverPath != relative {
		old = lib.coverPath
	}
	return relative, old, nil
}

// cleanupOldCover 真删旧封面文件：与 census 的 removeLibraryCoverFile
// 同口径（libraryCoverFile 在图片目录内定位既存文件）。旧实现经
// enrich.LocalPath 内容寻址哈希定位，相对封面路径几乎永不命中真实
// 文件，旧图只堆不删（2027-01-01 一致化修复）。
func cleanupOldCover(old *string) {
	removeLibraryCoverFile(old)
}

func (s *Server) coverLibOr404(w http.ResponseWriter, r *http.Request, params map[string]string) (*coverLibRow, int64, bool) {
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return nil, 0, false
	}
	lib, err := s.loadCoverLib(r.Context(), libID)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "媒体库不存在")
		return nil, 0, false
	}
	return lib, libID, true
}

func (s *Server) hCoverPreview(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	lib, _, ok := s.coverLibOr404(w, r, params)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	var templateRaw *string
	if v, present := body.Get("template"); present {
		if s2, isStr := v.(string); isStr {
			templateRaw = &s2
		}
	}
	template, herr := validateCoverTemplate(templateRaw)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	title := truncateRunesBiz(payloadStr(body, "title"), 100)
	subtitle := truncateRunesBiz(payloadStr(body, "subtitle"), 100)
	data, err := s.renderCoverBytes(r.Context(), lib, template, title, subtitle)
	if err != nil {
		// 渲染器自身的失败（如字体不可用）要把真实原因带给管理员，
		// 不许再和「无海报」混成一句误导文案。
		writeCodedError(w, http.StatusInternalServerError, "cover_preview_render_cover_bytes_failed", "生成失败："+err.Error())
		return
	}
	if len(data) == 0 {
		writeDetail(w, 422, "生成失败：这个库还没有可用海报（等刮削补完再试）")
		return
	}
	cl := len(data)
	if cl > 8*1024*1024 {
		cl = 8 * 1024 * 1024
	}
	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", itoa(cl))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) hCoverRender(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	lib, libID, ok := s.coverLibOr404(w, r, params)
	if !ok {
		return
	}
	coverRunMu.Lock()
	if coverRunningSet[libID] {
		coverRunMu.Unlock()
		writeDetail(w, http.StatusConflict, "该媒体库封面正在后台生成中，请稍后再试")
		return
	}
	coverRunningSet[libID] = true
	coverRunMu.Unlock()
	defer func() {
		coverRunMu.Lock()
		delete(coverRunningSet, libID)
		coverRunMu.Unlock()
	}()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	var templateRaw *string
	if v, present := body.Get("template"); present {
		if s2, isStr := v.(string); isStr {
			templateRaw = &s2
		}
	}
	template, herr := validateCoverTemplate(templateRaw)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	titleRaw := payloadStr(body, "title")
	subtitleRaw := payloadStr(body, "subtitle")
	title := truncateRunesBiz(titleRaw, 100)
	subtitle := truncateRunesBiz(subtitleRaw, 100)
	ctx := r.Context()
	data, err := s.renderCoverBytes(ctx, lib, template, title, subtitle)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "cover_render_render_cover_bytes_failed", "生成失败："+err.Error())
		return
	}
	if len(data) == 0 {
		writeDetail(w, 422, "生成失败：这个库还没有可用海报（等刮削补完再试）")
		return
	}
	relative, old, err := writeGeneratedCover(lib, data)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	var titleVal, subtitleVal *string
	if title != "" {
		titleVal = &title
	}
	if subtitle != "" {
		subtitleVal = &subtitle
	}
	if err := s.persistManualCoverRender(ctx, libID, relative, template, titleVal, subtitleVal); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	cleanupOldCover(old)
	out := newPyObj()
	out.Set("success", true)
	out.Set("cover_url", "/api/admin/emby/libraries/"+itoa64(libID)+"/cover")
	out.Set("content_type", "image/webp")
	out.Set("template", template)
	out.Set("title", titleRaw)
	out.Set("subtitle", subtitleRaw)
	out.Set("library_name", lib.name)
	ct := ""
	if lib.collectionType != nil {
		ct = *lib.collectionType
	}
	out.Set("media_type", coverrotation.HumanMediaType(ct))
	writeJSON(w, http.StatusOK, out)
}

// persistManualCoverRender 是 hCoverRender（管理端手动重绘）的落库语句：
// 写回新封面路径/版式（恒 collage，validateCoverTemplate 已归一）/
// 标题文字，并把 cover_hero_fingerprint 置 NULL。
// 该列（#518）记录上次轮换成功出图时的 hero 输入指纹；手动重绘不再
// 对应轮换的输入快照，若不清掉，下一轮轮换可能误判指纹一致而跳过
// 重绘（或按旧指纹错误跳过），故手动落库一律清空。
func (s *Server) persistManualCoverRender(ctx context.Context, libID int64, relative, template string, titleVal, subtitleVal *string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE emby_libraries
		SET cover_path=$2, cover_source='generated', cover_template=$3,
		    cover_title=$4, cover_subtitle=$5, updated_at=now(),
		    cover_hero_fingerprint = NULL
		WHERE id=$1`, libID, relative, template, titleVal, subtitleVal)
	return err
}

// persistManualCoverRegenerate 是 hCoverRegenerate（按已启用自动
// 生成重新生成）的落库语句：写回新封面路径、把 cover_template 归一
// 为 collage（存量旧样式名借此收口），并置空 cover_hero_fingerprint
// （同 persistManualCoverRender）。
func (s *Server) persistManualCoverRegenerate(ctx context.Context, libID int64, relative string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE emby_libraries
		SET cover_path=$2, cover_source='generated', cover_template=$3,
		    updated_at=now(), cover_hero_fingerprint = NULL
		WHERE id=$1`, libID, relative, coverrotation.CollageTemplate)
	return err
}

func (s *Server) hCoverRegenerate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	lib, libID, ok := s.coverLibOr404(w, r, params)
	if !ok {
		return
	}
	if lib.coverTemplate == nil || *lib.coverTemplate == "" {
		writeDetail(w, http.StatusBadRequest, "该媒体库还没有启用封面自动生成，先启用并保存")
		return
	}
	title := lib.name
	if lib.coverTitle != nil && *lib.coverTitle != "" {
		title = *lib.coverTitle
	}
	subtitle := ""
	if lib.coverSubtitle != nil {
		subtitle = *lib.coverSubtitle
	}
	ctx := r.Context()
	data, err := s.renderCoverBytes(ctx, lib, *lib.coverTemplate, title, subtitle)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "cover_regenerate_render_cover_bytes_failed", "生成失败："+err.Error())
		return
	}
	if len(data) == 0 {
		writeDetail(w, 422, "生成失败：这个库还没有可用海报（等刮削补完再试）")
		return
	}
	relative, old, err := writeGeneratedCover(lib, data)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := s.persistManualCoverRegenerate(ctx, libID, relative); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	cleanupOldCover(old)
	out := newPyObj()
	out.Set("success", true)
	out.Set("cover_url", "/api/admin/emby/libraries/"+itoa64(libID)+"/cover")
	out.Set("content_type", "image/webp")
	writeJSON(w, http.StatusOK, out)
}
