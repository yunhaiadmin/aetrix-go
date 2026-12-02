package scan

// io.go —— IO 阶段：本地图/外挂字幕发现、NFO 发现、TMDB 预取
// （scanner.py 的 _side_info / _find_nfos / _tmdb_work 与
// subtitle_match.py 的匹配口径移植）。

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// ImageExts IMAGE_EXTS（本地图候选扩展名）。
var ImageExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".bmp": true,
}

// findLocalImagesIn find_local_images_in。
func findLocalImagesIn(entries []MountEntry, dirPath, baseName string) (*string, *string) {
	var poster, fanart *string
	baseLow := strings.ToLower(baseName)
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		low := strings.ToLower(e.Name)
		ext := path.Ext(low)
		if !ImageExts[ext] {
			continue
		}
		stem := strings.TrimSuffix(low, ext)
		if stem == "poster" || stem == "cover" || stem == "folder" || stem == baseLow {
			if poster == nil {
				p := path.Join(dirPath, e.Name)
				poster = &p
			}
		}
		if stem == "fanart" || stem == "backdrop" || stem == "background" {
			if fanart == nil {
				f := path.Join(dirPath, e.Name)
				fanart = &f
			}
		}
	}
	return poster, fanart
}

// ---------------- 外挂字幕匹配（subtitle_match.py） ----------------

var SubtitleExts = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".vtt": true, ".sub": true,
}

var subLangTags = [][2]string{
	{"zh-cn", "chi"}, {"zh-tw", "chi"}, {"zh-hans", "chi"}, {"zh-hant", "chi"},
	{"chs", "chi"}, {"cht", "chi"}, {"chi", "chi"}, {"zho", "chi"}, {"zh", "chi"},
	{"sc", "chi"}, {"tc", "chi"}, {"简", "chi"}, {"繁", "chi"},
	{"中英", "chi"}, {"双语", "chi"}, {"中字", "chi"}, {"中文", "chi"},
	{"eng", "eng"}, {"english", "eng"}, {"en", "eng"}, {"英文", "eng"},
	{"jpn", "jpn"}, {"japanese", "jpn"}, {"jp", "jpn"}, {"日", "jpn"},
	{"kor", "kor"}, {"ko", "kor"}, {"韩", "kor"},
}

var releaseTagRe = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|uhd|hdr10\+?|hdr|dolby|dv|web-?dl|webrip|web|bluray|blu-ray|bdrip|brrip|remux|hdtv|dvdrip|x264|x265|h264|h265|hevc|avc|aac|ac3|eac3|dts|dts-hd|flac|truehd|atmos|repack|proper|multi|internal|complete|10bit|8bit)\b`)

// RE2 无环视：epMark 拆主分支 + EP 分支两条正则，EP 分支的
// (?!\d) 用代码后检；resolution 的前后界用消费型字符类近似
// （resolutionOf 只取首个命中，分隔符被消费不影响结果）。
var epMarkMainRe = regexp.MustCompile(`([sS]\d{1,2}\s?[\s._-]*[eE]\d{1,3}|\d{1,2}x\d{1,3}|第\s*\d{1,3}\s*[集话話])`)
var epMarkEPRe = regexp.MustCompile(`\b[eE][pP]\.?\s?\d{1,3}`)
var resolutionRe = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(2160p|1080p|720p|480p|4k|uhd)(?:[^A-Za-z0-9]|$)`)

// epMarkIndex 复刻 epMarkRe 的首个命中位置（交替序：主分支优先于
// EP 分支；EP 分支命中后一位是数字时不算，继续往后找）。
func epMarkIndex(text string) []int {
	main := epMarkMainRe.FindStringIndex(text)
	var ep []int
	searchFrom := 0
	for {
		loc := epMarkEPRe.FindStringIndex(text[searchFrom:])
		if loc == nil {
			break
		}
		cand := []int{searchFrom + loc[0], searchFrom + loc[1]}
		if cand[1] < len(text) && text[cand[1]] >= '0' && text[cand[1]] <= '9' {
			searchFrom = cand[0] + 1
			continue
		}
		ep = cand
		break
	}
	if main == nil {
		return ep
	}
	if ep == nil || main[0] <= ep[0] {
		return main
	}
	return ep
}

var sepRe = regexp.MustCompile(`[\.\-_\[\]()【】]+`)
var spaceRe = regexp.MustCompile(`\s+`)

func subtitleCore(text string) string {
	core := releaseTagRe.ReplaceAllString(text, " ")
	core = sepRe.ReplaceAllString(core, " ")
	return strings.ToLower(spaceRe.ReplaceAllString(strings.TrimSpace(core), " "))
}

func resolutionOf(text string) string {
	m := resolutionRe.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	v := strings.ToLower(m[1])
	if v == "4k" || v == "uhd" {
		return "2160p"
	}
	return v
}

func episodeKeyOf(text string) string {
	loc := epMarkIndex(text)
	if loc == nil {
		return ""
	}
	return strings.ToLower(regexp.MustCompile(`[\s._-]+`).ReplaceAllString(text[loc[0]:loc[1]], ""))
}

func isASCII(s string) bool {
	for _, r := range s {
		if r > 127 {
			return false
		}
	}
	return true
}

// SubtitleLanguage subtitle_language：文件名 → Emby 三字码。
func SubtitleLanguage(name string) string {
	low := strings.ToLower(name)
	for _, pair := range subLangTags {
		tag, lang := pair[0], pair[1]
		if tag == "" {
			continue
		}
		if isASCII(tag) {
			// Python 用 (?<![a-z0-9])tag(?![a-z0-9]) 环视正则；RE2 无
			// 环视，改代码边界检查（语义等价：命中位置两侧不得是
			// [a-z0-9]）。
			if matchTagBounded(low, tag) {
				return lang
			}
		} else if strings.Contains(name, tag) {
			return lang
		}
	}
	if hasCJK(name) {
		return "chi"
	}
	return "eng"
}

// matchTagBounded 在 s 中找 tag 的一处出现，使其左右边界都不是
// [a-z0-9]（串首/串尾视为边界）。
func matchTagBounded(s, tag string) bool {
	for i := 0; i+len(tag) <= len(s); {
		j := strings.Index(s[i:], tag)
		if j < 0 {
			return false
		}
		start := i + j
		end := start + len(tag)
		leftOK := start == 0 || !isLowerAlnum(s[start-1])
		rightOK := end == len(s) || !isLowerAlnum(s[end])
		if leftOK && rightOK {
			return true
		}
		i = start + 1
	}
	return false
}

func isLowerAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func hasCJK(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

// MatchSubtitleNames match_subtitle_names。
func MatchSubtitleNames(baseName string, names []string) []string {
	baseName = path.Base(baseName)
	stem := strings.TrimSuffix(baseName, path.Ext(baseName))
	videoCore := subtitleCore(stem)
	videoRes := resolutionOf(stem)
	epKey := episodeKeyOf(stem)
	epHead := ""
	if epKey != "" {
		if loc := epMarkIndex(stem); loc != nil {
			epHead = subtitleCore(stem[:loc[0]])
		}
	}
	sameMedia := func(name string) bool {
		if name == baseName || strings.HasPrefix(name, baseName+".") {
			return true
		}
		if subRes := resolutionOf(name); subRes != "" && videoRes != "" && subRes != videoRes {
			return false
		}
		subCore := subtitleCore(name)
		if subCore == "" || videoCore == "" {
			return false
		}
		if subCore == videoCore {
			return true
		}
		short, long := subCore, videoCore
		if len(long) < len(short) {
			short, long = long, short
		}
		if short != "" && strings.HasPrefix(long, short) {
			return true
		}
		if epKey != "" && episodeKeyOf(name) == epKey {
			head := ""
			if loc := epMarkIndex(name); loc != nil {
				head = subtitleCore(name[:loc[0]])
			}
			if epHead == "" || head == "" || strings.HasPrefix(head, epHead) || strings.HasPrefix(epHead, head) {
				return true
			}
		}
		return false
	}
	var found []string
	videoExtRe := regexp.MustCompile(`(?i)\.(mkv|mp4|avi|mov|ts|m2ts|m4v|wmv|flv|webm)$`)
	for _, f := range names {
		ext := strings.ToLower(path.Ext(f))
		if !SubtitleExts[ext] {
			continue
		}
		probe := strings.TrimSuffix(f, path.Ext(f))
		for i := 0; i < 2; i++ {
			probe = videoExtRe.ReplaceAllString(probe, "")
		}
		if sameMedia(probe) {
			found = append(found, f)
		}
	}
	return found
}

// findExternalSubtitlesIn find_external_subtitles_in。
func findExternalSubtitlesIn(names []string, filePath string) []SubRef {
	d := path.Dir(filePath)
	var out []SubRef
	for _, f := range MatchSubtitleNames(path.Base(filePath), names) {
		stem := strings.TrimSuffix(f, path.Ext(f))
		out = append(out, SubRef{Lang: SubtitleLanguage(stem), Path: path.Join(d, f)})
	}
	return out
}

// findExternalSubtitlesRemote find_external_subtitles_remote。
func findExternalSubtitlesRemote(baseName string, entries []MountEntry, mountID *int64, dirRel string, pathPrefix string) []SubRef {
	var names []string
	for _, e := range entries {
		if !e.IsDir {
			names = append(names, e.Name)
		}
	}
	baseDir := "/" + strings.Trim(dirRel, "/")
	var out []SubRef
	for _, f := range MatchSubtitleNames(baseName, names) {
		subRel := strings.TrimSuffix(baseDir, "/") + "/" + f
		var p string
		if pathPrefix != "" {
			p = strings.TrimSuffix(pathPrefix, "/") + subRel
		} else if mountID != nil {
			p = MountPathStr(*mountID, subRel)
		} else {
			continue
		}
		stem := strings.TrimSuffix(f, path.Ext(f))
		out = append(out, SubRef{Lang: SubtitleLanguage(stem), Path: p})
	}
	return out
}

// sideInfo _side_info。
func (c *ScanContext) sideInfo(sf *ScanFile) (*string, *string, []SubRef) {
	if sf.LocalDir != "" {
		entries, err := c.localNames(sf.LocalDir)
		if err != nil {
			return nil, nil, nil
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name)
		}
		stem := strings.TrimSuffix(sf.Name, path.Ext(sf.Name))
		poster, fanart := findLocalImagesIn(entries, sf.LocalDir, stem)
		return poster, fanart, findExternalSubtitlesIn(names, sf.Path)
	}
	if sf.MountID != nil {
		entries := c.mountNames(sf)
		return nil, nil, findExternalSubtitlesRemote(sf.Name, entries, sf.MountID, sf.DirRel, "")
	}
	if bid := byosBindingID(sf.Path); bid != nil && sf.prov != nil {
		entries := c.mountNames(sf)
		return nil, nil, findExternalSubtitlesRemote(sf.Name, entries, nil, sf.DirRel, fmt.Sprintf("byos://%d", *bid))
	}
	return nil, nil, nil
}

var byosNSRe = regexp.MustCompile(`^byos://(\d+)/`)

func byosBindingID(p string) *int64 {
	m := byosNSRe.FindStringSubmatch(p)
	if m == nil {
		return nil
	}
	v, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return nil
	}
	return &v
}

// scanNamespace _scan_namespace：("byos", id) / ("shared",) / ("byos-malformed", path)。
func scanNamespace(p string) string {
	if strings.HasPrefix(p, "byos://") {
		if id := byosBindingID(p); id != nil {
			return fmt.Sprintf("byos:%d", *id)
		}
		return "byos-malformed:" + p
	}
	return "shared"
}

// ---------------- NFO 发现 ----------------

// nfoWork _nfo_work（异常当没有）。
func (c *ScanContext) nfoWork(sf *ScanFile, kind string) *NfoWork {
	w, err := c.findNfos(sf, kind)
	if err != nil {
		return &NfoWork{}
	}
	return w
}

// findNfos _find_nfos。
func (c *ScanContext) findNfos(sf *ScanFile, kind string) (*NfoWork, error) {
	isLocal := sf.LocalDir != ""
	isByos := byosBindingID(sf.Path) != nil
	if !isLocal && !((sf.MountID != nil || isByos) && sf.prov != nil) {
		return &NfoWork{}, nil
	}
	dirpath := sf.DirRel
	if isLocal {
		dirpath = sf.LocalDir
	}
	if dirpath == "" {
		dirpath = "/"
	}
	readNfo := func(d, fname string) *NfoData {
		if isLocal {
			localPath := path.Join(d, fname)
			return c.readNfoCached(sf, localPath, "", nfoLocalFingerprint(localPath))
		}
		var entry *MountEntry
		for _, e := range c.mountDirEntries(sf, d) {
			if e.Name == fname {
				ent := e
				entry = &ent
				break
			}
		}
		return c.readNfoCached(sf, "", path.Join(d, fname), nfoFingerprintFromEntry(entry))
	}
	var names map[string]bool
	if isLocal {
		entries, err := c.localNames(dirpath)
		if err != nil {
			return &NfoWork{}, nil
		}
		names = map[string]bool{}
		for _, e := range entries {
			names[e.Name] = true
		}
	} else {
		names = map[string]bool{}
		for _, e := range c.mountDirEntries(sf, dirpath) {
			names[e.Name] = true
		}
	}
	w := &NfoWork{}
	if kind == "movie" || kind == "episode" {
		for _, cand := range NfoCandidates(kind, sf.Name) {
			if names[cand] {
				w.Data = readNfo(dirpath, cand)
				if w.Data != nil {
					break
				}
			}
		}
	} else if kind == "series" && names["tvshow.nfo"] {
		w.Data = readNfo(dirpath, "tvshow.nfo")
	}
	if kind == "episode" {
		if names["season.nfo"] {
			w.Season = readNfo(dirpath, "season.nfo")
		}
		if seriesDir := c.locateSeriesDir(sf, dirpath); seriesDir != "" {
			w.Series = readNfo(seriesDir, "tvshow.nfo")
		}
	}
	return w, nil
}

// locateSeriesDir _locate_series_dir。
func (c *ScanContext) locateSeriesDir(sf *ScanFile, dirpath string) string {
	contains := func(d string) bool {
		if sf.LocalDir != "" {
			entries, err := c.localNames(d)
			if err != nil {
				return false
			}
			for _, e := range entries {
				if e.Name == "tvshow.nfo" {
					return true
				}
			}
			return false
		}
		for _, e := range c.mountDirEntries(sf, d) {
			if e.Name == "tvshow.nfo" {
				return true
			}
		}
		return false
	}
	if contains(dirpath) {
		return dirpath
	}
	parent := path.Dir(strings.TrimSuffix(dirpath, "/"))
	if parent != "" && parent != dirpath && contains(parent) {
		return parent
	}
	return ""
}

// nfoLocalFingerprint 本机 NFO 指纹 "<size>|<mtime_ns>"。
func nfoLocalFingerprint(localPath string) string {
	prov := &LocalProvider{Root: "/"}
	entries, err := prov.ListDir(context.Background(), path.Dir(localPath))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.Name == path.Base(localPath) {
			return fmt.Sprintf("%d|%d", e.Size, int64(e.ModTS*1e9))
		}
	}
	return ""
}

// nfoFingerprintFromEntry 列举条目 → NFO 指纹 "<size>|<ModTime 微秒>"。
func nfoFingerprintFromEntry(e *MountEntry) string {
	if e == nil {
		return ""
	}
	if e.Size <= 0 && e.ModTS <= 0 {
		return ""
	}
	if e.ModTS > 0 {
		return fmt.Sprintf("%d|%d", e.Size, int64(e.ModTS*1e6+0.5))
	}
	return fmt.Sprintf("%d|", e.Size)
}

// readNfoCached _read_nfo_cached（ctx 缓存 + 落库指纹缓存）。
func (c *ScanContext) readNfoCached(sf *ScanFile, localPath, mountRel, fingerprint string) *NfoData {
	var key string
	if localPath != "" {
		key = "local:" + localPath
	} else if bid := byosBindingID(sf.Path); bid != nil {
		key = fmt.Sprintf("byos:%d:%s", *bid, mountRel)
	} else if sf.MountID != nil {
		key = fmt.Sprintf("mount:%d:%s", *sf.MountID, mountRel)
	} else {
		key = "mount:<nil>:" + mountRel
	}
	if v, ok := c.NfoCache[key]; ok {
		return v
	}
	if c.NfoMiss[key] {
		return nil
	}
	if fingerprint != "" {
		if hit, cached := c.nfoPersistentGet(key, fingerprint); hit {
			if cached != nil {
				c.NfoCache[key] = cached
			} else {
				c.NfoMiss[key] = true
			}
			return cached
		}
	}
	var text string
	var err error
	if localPath != "" {
		text, err = (&LocalProvider{Root: "/"}).ReadText(localPath)
	} else if sf.prov != nil {
		text, err = sf.prov.ReadText(mountRel)
	}
	var data *NfoData
	if err == nil {
		data = ParseNFO(text)
	}
	if data != nil {
		c.NfoCache[key] = data
	} else {
		c.NfoMiss[key] = true
	}
	if fingerprint != "" {
		c.nfoPersistentPut(key, fingerprint, data)
	}
	return data
}

// nfoPersistentGet 查落库 NFO 指纹缓存。
func (c *ScanContext) nfoPersistentGet(key, fingerprint string) (bool, *NfoData) {
	var fp, payload *string
	err := c.Pool.QueryRow(c.Ctx, `SELECT fingerprint, data_json FROM emby_nfo_caches WHERE cache_key=$1`, key).Scan(&fp, &payload)
	if err != nil || fp == nil || *fp != fingerprint {
		return false, nil
	}
	if payload == nil || *payload == "" {
		return true, nil
	}
	d, err := nfoDataFromJSON(*payload)
	if err != nil {
		return false, nil
	}
	return true, d
}

// nfoCacheExecer 是 putNfoCache 需要的最小执行面（*pgxpool.Pool
// 天然满足）。
type nfoCacheExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// putNfoCache 落一笔 NFO 指纹缓存并回写 updated_at（MB-12：Python
// NfoCache.updated_at 带 onupdate=datetime.now，每次 upsert 都刷新；
// 旧实现漏写且 `_, _ =` 吞错）。错误上抛由调用方记日志——缓存是
// 旁路、失败不拖垮扫描，但必须留痕。
func putNfoCache(ctx context.Context, exec nfoCacheExecer, key, fingerprint string, payload *string, now time.Time) error {
	_, err := exec.Exec(ctx, `INSERT INTO emby_nfo_caches (cache_key, fingerprint, data_json, updated_at)
		VALUES ($1,$2,$3,$4) ON CONFLICT (cache_key) DO UPDATE SET fingerprint=EXCLUDED.fingerprint, data_json=EXCLUDED.data_json, updated_at=EXCLUDED.updated_at`,
		key, fingerprint, payload, now)
	return err
}

// nfoPersistentPut 落库 NFO 指纹缓存。
func (c *ScanContext) nfoPersistentPut(key, fingerprint string, data *NfoData) {
	var payload *string
	if data != nil {
		if b, err := nfoDataToJSON(data); err == nil {
			s := string(b)
			payload = &s
		}
	}
	if err := putNfoCache(c.Ctx, c.Pool, key, fingerprint, payload, time.Now()); err != nil {
		slog.Warn("NFO 缓存落库失败（下轮重扫会重建）", "key", key, "err", err)
	}
}

// nfoDataToJSON 把 NfoData 序列化成 Python parse_nfo dict 的 JSON 形状
// （与 Python 落库缓存互通）。
func nfoDataToJSON(d *NfoData) ([]byte, error) {
	m := map[string]any{
		"nfo_kind": d.Kind, "title": d.Title, "originaltitle": d.OriginalTitle,
		"plot": d.Plot, "tagline": d.Tagline, "rating": d.Rating, "year": d.Year,
		"genres": d.Genres, "studios": d.Studios, "mpaa": d.Mpaa,
		"tmdb_id": d.TmdbID, "imdb_id": d.ImdbID, "tvdb_id": d.TvdbID,
		"poster": d.Poster, "fanart": d.Fanart,
	}
	var actors []any
	for _, a := range d.Actors {
		actors = append(actors, map[string]any{"name": a.Name, "role": a.Role, "image": a.Image})
	}
	m["actors"] = actors
	sd := map[string]any{}
	if d.Stream.VideoCodec != "" {
		sd["video_codec"] = d.Stream.VideoCodec
	}
	if d.Stream.VideoWidth > 0 {
		sd["video_width"] = d.Stream.VideoWidth
	}
	if d.Stream.VideoHeight > 0 {
		sd["video_height"] = d.Stream.VideoHeight
	}
	if d.Stream.VideoDuration > 0 {
		sd["video_duration"] = d.Stream.VideoDuration
	}
	if d.Stream.AudioCodec != "" {
		sd["audio_codec"] = d.Stream.AudioCodec
	}
	if d.Stream.AudioChannels > 0 {
		sd["audio_channels"] = d.Stream.AudioChannels
	}
	m["streamdetails"] = sd
	if d.Kind == "episodedetails" {
		m["season"] = d.Season
		m["episode"] = d.Episode
	}
	return json.Marshal(m)
}

// nfoDataFromJSON 反序列化 Python 形状的 NFO dict JSON。
func nfoDataFromJSON(s string) (*NfoData, error) {
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, err
	}
	d := &NfoData{
		Kind: mStr(m, "nfo_kind"), Title: mStr(m, "title"),
		OriginalTitle: mStr(m, "originaltitle"), Plot: mStr(m, "plot"),
		Tagline: mStr(m, "tagline"), Mpaa: mStr(m, "mpaa"),
		TmdbID: mStr(m, "tmdb_id"), ImdbID: mStr(m, "imdb_id"), TvdbID: mStr(m, "tvdb_id"),
		Poster: mStr(m, "poster"), Fanart: mStr(m, "fanart"),
		Season: mStr(m, "season"), Episode: mStr(m, "episode"),
	}
	if f, ok := mFloat(m, "rating"); ok {
		d.Rating = &f
	}
	if f, ok := mFloat(m, "year"); ok {
		y := int(f)
		d.Year = &y
	}
	for _, key := range []string{"genres", "studios"} {
		if arr, ok := m[key].([]any); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok {
					if key == "genres" {
						d.Genres = append(d.Genres, s)
					} else {
						d.Studios = append(d.Studios, s)
					}
				}
			}
		}
	}
	if arr, ok := m["actors"].([]any); ok {
		for _, v := range arr {
			if am, ok := v.(map[string]any); ok {
				d.Actors = append(d.Actors, NfoActor{Name: mStr(am, "name"), Role: mStr(am, "role"), Image: mStr(am, "image")})
			}
		}
	}
	if sd, ok := m["streamdetails"].(map[string]any); ok {
		d.Stream.VideoCodec = mStr(sd, "video_codec")
		if f, ok := mFloat(sd, "video_width"); ok {
			d.Stream.VideoWidth = int(f)
		}
		if f, ok := mFloat(sd, "video_height"); ok {
			d.Stream.VideoHeight = int(f)
		}
		if f, ok := mFloat(sd, "video_duration"); ok {
			d.Stream.VideoDuration = int(f)
		}
		d.Stream.AudioCodec = mStr(sd, "audio_codec")
		if f, ok := mFloat(sd, "audio_channels"); ok {
			d.Stream.AudioChannels = int(f)
		}
	}
	if d.Title == "" && d.Plot == "" && d.TmdbID == "" && d.ImdbID == "" {
		return nil, nil
	}
	return d, nil
}

// ---------------- TMDB 预取 ----------------

// TmdbRunner 是扫描用的 TMDB 客户端包装（tmdb_client 的扫描面）。
type TmdbRunner struct {
	Client *tmdb.Client
}

// Configured TMDB 是否已配置。
func (r *TmdbRunner) Configured() bool {
	return r != nil && r.Client != nil && r.Client.Configured(context.Background())
}

// ImageBase 图片 CDN 基础地址。
func (r *TmdbRunner) ImageBase() string {
	if r == nil || r.Client == nil {
		return "https://image.tmdb.org/t/p"
	}
	return r.Client.ImageBase(context.Background())
}

// Work _tmdb_work：搜索 →（命中且 want_details）详情；无命中且有
// existing_id 且 want_details 时按 id 取详情。
func (r *TmdbRunner) Work(ctx context.Context, needSearch bool, name string, year *int, kind string, existingID string, wantDetails bool, lang string) (map[string]any, map[string]any) {
	if r == nil || r.Client == nil {
		return nil, nil
	}
	var hit map[string]any
	var err error
	if needSearch {
		opts := tmdb.SearchOptions{}
		if lang != "" {
			opts.Lang = lang
		}
		hit, err = r.Client.Search(ctx, name, year, kind, opts)
		if err != nil {
			hit = nil
		}
	}
	var details map[string]any
	if hit != nil {
		if wantDetails {
			details, _ = r.Client.Details(ctx, mID(hit), kind, lang)
		}
	} else if existingID != "" && wantDetails {
		details, _ = r.Client.Details(ctx, existingID, kind, lang)
	}
	return hit, details
}

// LibraryLang 库级元数据语言覆盖（tmdb.library_metadata_language_override）。
func (s *Store) LibraryLang(ctx context.Context, q pgxQuerier, libID int64) string {
	var lang *string
	err := q.QueryRow(ctx, `SELECT metadata_language FROM emby_libraries WHERE id=$1`, libID).Scan(&lang)
	if err != nil || lang == nil {
		return ""
	}
	return strings.TrimSpace(*lang)
}

// runTmdbDecisions TMDB 预取决策段（_prepare_and_prefetch 后段移植）。
func (c *ScanContext) runTmdbDecisions(tasks []*Pending) {
	if c.TMDB == nil || !c.TMDB.Configured() {
		return
	}
	lang := c.Store.LibraryLang(c.Ctx, c.Pool, c.LibID)
	type job struct {
		run func()
	}
	var jobs []func()
	for _, p := range tasks {
		p := p
		if p.Skipped || p.FastSkipped || p.Layered {
			continue
		}
		if p.ItemType == "series" || p.ItemType == "movie" {
			var nfo *NfoData
			if p.Nfo != nil {
				nfo = p.Nfo.Data
			}
			needsRepair := p.Item != nil && p.Item.RepairRequestedAt != nil
			var needSearch bool
			var existingID string
			var wantDetails bool
			if nfo != nil && nfo.TmdbID != "" {
				needSearch = false
				existingID = nfo.TmdbID
				wantDetails = needsRepair || (p.Item != nil && strOr(p.Item.PosterPath) == "" && strOr(p.Item.PrimaryImageURL) == "") ||
					(p.Item != nil && (strOr(p.Item.ImdbID) == "" || strOr(p.Item.Aliases) == "")) || p.Item == nil
			} else {
				isNew := p.Item == nil
				needSearch = isNew || needsRepair || (p.Item != nil && ShouldScrape(p.Item, c.Snap.ScrapePolicy, c.Now))
				if p.Item != nil {
					existingID = strOr(p.Item.TmdbID)
				}
				wantDetails = isNew || needsRepair ||
					(existingID != "" && (strOr(p.Item.ImdbID) == "" || strOr(p.Item.Aliases) == "")) ||
					(p.Item != nil && ShouldScrape(p.Item, c.Snap.ScrapePolicy, c.Now) && (strOr(p.Item.ImdbID) == "" || strOr(p.Item.Aliases) == ""))
			}
			if needSearch || wantDetails {
				jobs = append(jobs, func() {
					hit, details := c.TMDB.Work(c.Ctx, needSearch, p.Parsed.Name, p.Parsed.Year, p.ItemType, existingID, wantDetails, lang)
					p.TmdbHit = hit
					p.TmdbDetails = details
				})
			}
			continue
		}
		if p.ItemType == "episode" {
			// series 详情补图支（series_nfo 有 tmdb_id 时）。
			if p.Nfo != nil && p.Nfo.Series != nil && p.Nfo.Series.TmdbID != "" {
				if _, done := c.NfoSeriesImaged[p.SeriesGUID]; !done {
					c.NfoSeriesImaged[p.SeriesGUID] = true
					if srow := c.SeriesItems[p.SeriesGUID]; srow == nil || (strOr(srow.PosterPath) == "" && strOr(srow.PrimaryImageURL) == "") {
						sid := p.Nfo.Series.TmdbID
						jobs = append(jobs, func() {
							_, details := c.TMDB.Work(c.Ctx, false, "", nil, "series", sid, true, lang)
							if details != nil {
								c.NfoSeriesDetails[p.SeriesGUID] = details
							}
						})
					}
				}
				continue
			}
			// 隐式 series 搜索支。
			if _, searched := c.SeriesTmdbSearched[p.SeriesGUID]; !searched {
				srow := c.SeriesItems[p.SeriesGUID]
				if srow == nil || (strOr(srow.TmdbID) == "" && srow.LastScrapedAt == nil) {
					c.SeriesTmdbSearched[p.SeriesGUID] = true
					jobs = append(jobs, func() {
						hit, details := c.TMDB.Work(c.Ctx, true, p.Parsed.Name, p.Parsed.Year, "series", "", true, lang)
						if hit != nil || details != nil {
							c.SeriesTmdbResults[p.SeriesGUID] = tmdbResult{Hit: hit, Details: details}
						}
					})
				}
			}
		}
	}
	if len(jobs) == 0 {
		return
	}
	// 条目间并行（errgroup 有界），单个失败不影响整批。
	sem := make(chan struct{}, c.Cfg.Workers)
	done := make(chan struct{}, len(jobs))
	for _, j := range jobs {
		j := j
		go func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			defer func() { _ = recover() }()
			j()
			done <- struct{}{}
		}()
	}
	for range jobs {
		<-done
	}
}
