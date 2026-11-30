package enrich

import (
	"context"
	"encoding/xml"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// NFOData 是 parse_nfo 的解析结果（nfo.py 口径）。
type NFOData struct {
	Kind          string
	Title         string
	OriginalTitle string
	Plot          string
	Tagline       string
	Rating        *float64
	Year          *int
	Genres        []string
	Studios       []string
	Mpaa          string
	TmdbID        string
	ImdbID        string
	TvdbID        string
	Poster        string
	Fanart        string
	Actors        []tmdb.CastRow
	Stream        map[string]any
	Season        string
	Episode       string
}

// ---- 极简 XML DOM（ElementTree 的 find/findall/text 语义） ----

type xmlNode struct {
	name     string
	attrs    map[string]string
	children []*xmlNode
	text     string
}

func parseXMLDoc(text string) *xmlNode {
	dec := xml.NewDecoder(strings.NewReader(text))
	var stack []*xmlNode
	var root *xmlNode
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &xmlNode{name: strings.ToLower(t.Name.Local), attrs: map[string]string{}}
			for _, a := range t.Attr {
				n.attrs[strings.ToLower(a.Name.Local)] = a.Value
			}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, n)
			} else if root == nil {
				root = n
			}
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text += string(t)
			}
		}
	}
	return root
}

func (n *xmlNode) find(tag string) *xmlNode {
	if n == nil {
		return nil
	}
	for _, c := range n.children {
		if c.name == tag {
			return c
		}
	}
	return nil
}

func (n *xmlNode) findAll(tag string) []*xmlNode {
	if n == nil {
		return nil
	}
	var out []*xmlNode
	for _, c := range n.children {
		if c.name == tag {
			out = append(out, c)
		}
	}
	return out
}

func nodeText(n *xmlNode) string {
	if n == nil {
		return ""
	}
	return strings.TrimSpace(n.text)
}

func childText(n *xmlNode, tag string) string { return nodeText(n.find(tag)) }

func childTexts(n *xmlNode, tag string) []string {
	var out []string
	for _, c := range n.findAll(tag) {
		if t := nodeText(c); t != "" {
			out = append(out, t)
		}
	}
	return out
}

var nfoRoots = map[string]bool{
	"movie": true, "tvshow": true, "episodedetails": true, "season": true,
}

var yearRe = regexp.MustCompile(`\d{4}`)

// ParseNFO 解析 NFO 文本（parse_nfo）；失败或无可用字段返回 nil。
func ParseNFO(text string) *NFOData {
	if text == "" {
		return nil
	}
	text = strings.TrimSpace(strings.TrimPrefix(text, "\uFEFF"))
	if !strings.HasPrefix(text, "<") {
		return nil
	}
	root := parseXMLDoc(text)
	if root == nil || !nfoRoots[root.name] {
		return nil
	}
	d := &NFOData{Kind: root.name}
	d.Title = childText(root, "title")
	d.OriginalTitle = childText(root, "originaltitle")
	d.Plot = childText(root, "plot")
	if d.Plot == "" {
		d.Plot = childText(root, "outline")
	}
	d.Tagline = childText(root, "tagline")
	d.Rating = pickNFORating(root)
	d.Year = pickNFOYear(root)
	d.Genres = childTexts(root, "genre")
	d.Studios = childTexts(root, "studio")
	d.Mpaa = childText(root, "mpaa")
	d.TmdbID = pickNFOID(root, "tmdb")
	d.ImdbID = pickNFOID(root, "imdb")
	d.TvdbID = pickNFOID(root, "tvdb")
	d.Poster = pickNFOThumb(root)
	d.Fanart = pickNFOFanart(root)
	d.Actors = parseNFOActors(root)
	d.Stream = parseNFOStreamdetails(root)
	if root.name == "episodedetails" {
		d.Season = childText(root, "season")
		d.Episode = childText(root, "episode")
	}
	if d.Title == "" && d.Plot == "" && d.TmdbID == "" && d.ImdbID == "" {
		return nil
	}
	return d
}

func pickNFORating(root *xmlNode) *float64 {
	round1 := func(v float64) *float64 {
		r := math.Round(v*10) / 10
		return &r
	}
	if ratings := root.find("ratings"); ratings != nil {
		var fallback *float64
		for _, r := range ratings.findAll("rating") {
			name := strings.ToLower(r.attrs["name"])
			def := strings.ToLower(r.attrs["default"]) == "true"
			v, err := strconv.ParseFloat(childText(r, "value"), 64)
			if err != nil {
				continue
			}
			if name == "tmdb" || def {
				return round1(v)
			}
			if fallback == nil {
				fallback = round1(v)
			}
		}
		if fallback != nil {
			return fallback
		}
	}
	if v, err := strconv.ParseFloat(childText(root, "rating"), 64); err == nil {
		return round1(v)
	}
	return nil
}

func pickNFOID(root *xmlNode, idType string) string {
	tags := map[string][]string{
		"tmdb": {"tmdbid"},
		"imdb": {"imdb_id", "imdbid"},
		"tvdb": {"tvdbid"},
	}
	for _, tag := range tags[idType] {
		if v := childText(root, tag); v != "" {
			return v
		}
	}
	for _, u := range root.findAll("uniqueid") {
		if strings.ToLower(u.attrs["type"]) == idType {
			if v := nodeText(u); v != "" {
				return v
			}
		}
	}
	return ""
}

func pickNFOYear(root *xmlNode) *int {
	maxYear := time.Now().Year() + 2
	for _, tag := range []string{"year", "premiered", "aired", "releasedate"} {
		m := yearRe.FindString(childText(root, tag))
		if m == "" {
			continue
		}
		y, err := strconv.Atoi(m)
		if err == nil && y >= 1900 && y <= maxYear {
			return &y
		}
	}
	return nil
}

func parseNFOStreamdetails(root *xmlNode) map[string]any {
	out := map[string]any{}
	fi := root.find("fileinfo")
	if fi == nil {
		return out
	}
	sd := fi.find("streamdetails")
	if sd == nil {
		return out
	}
	if video := sd.find("video"); video != nil {
		codec := childText(video, "codec")
		if codec == "" {
			codec = childText(video, "micodec")
		}
		if codec != "" {
			out["video_codec"] = codec
		}
		if w, err := strconv.Atoi(childText(video, "width")); err == nil && w > 0 {
			out["video_width"] = w
		}
		if h, err := strconv.Atoi(childText(video, "height")); err == nil && h > 0 {
			out["video_height"] = h
		}
		if dur, err := strconv.Atoi(childText(video, "durationinseconds")); err == nil && dur > 0 {
			out["video_duration"] = dur
		}
	}
	if audio := sd.find("audio"); audio != nil {
		codec := childText(audio, "codec")
		if codec == "" {
			codec = childText(audio, "micodec")
		}
		if codec != "" {
			out["audio_codec"] = codec
		}
		if ch, err := strconv.Atoi(childText(audio, "channels")); err == nil && ch > 0 {
			out["audio_channels"] = ch
		}
	}
	return out
}

func pickNFOThumb(root *xmlNode) string {
	for _, t := range root.findAll("thumb") {
		aspect := strings.ToLower(t.attrs["aspect"])
		if aspect == "" {
			aspect = "poster"
		}
		if aspect != "poster" {
			continue
		}
		v := nodeText(t)
		if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
			return v
		}
	}
	return ""
}

func pickNFOFanart(root *xmlNode) string {
	fanart := root.find("fanart")
	if fanart == nil {
		return ""
	}
	for _, t := range fanart.findAll("thumb") {
		v := nodeText(t)
		if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
			return v
		}
	}
	return ""
}

func parseNFOActors(root *xmlNode) []tmdb.CastRow {
	var out []tmdb.CastRow
	seen := map[string]bool{}
	for _, el := range root.findAll("actor") {
		name := childText(el, "name")
		if name == "" || seen[name] {
			continue
		}
		ptype := childText(el, "type")
		if ptype != "" && strings.ToLower(ptype) != "actor" {
			continue
		}
		seen[name] = true
		thumb := childText(el, "thumb")
		if !strings.HasPrefix(thumb, "http://") && !strings.HasPrefix(thumb, "https://") {
			thumb = ""
		}
		out = append(out, tmdb.CastRow{
			Name: name, Role: childText(el, "role"), Image: thumb,
			SortOrder: len(out),
		})
	}
	return out
}

// nfoCandidates 按 Kodi 约定给候选文件名（_nfo_candidates）。
func nfoCandidates(kind, name string) []string {
	stem := stripExt(name)
	switch kind {
	case "movie":
		return []string{stem + ".nfo", name + ".nfo", "movie.nfo"}
	case "series":
		return []string{"tvshow.nfo"}
	default: // episode
		return []string{name + ".nfo", stem + ".nfo"}
	}
}

// FindNFO 发现并解析条目 NFO（_nfo_work → _find_nfos 的 enrich 用法，
// 只取 nfo_data）。仅本机文件/本地挂载可读；远程与 byos 返回 nil。
// 组内按路径缓存解析结果（含阴性）。
func FindNFO(ctx *ScanContext, sf *ScanFile, kind string) *NFOData {
	if sf == nil || sf.LocalDir == "" || kind == "" || kind == "season" {
		return nil
	}
	names, err := sf.dirNames(ctx)
	if err != nil {
		return nil
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	for _, cand := range nfoCandidates(kind, sf.Name) {
		if !set[cand] {
			continue
		}
		key := "nfo:" + filepath.Join(sf.LocalDir, cand)
		ctx.mu.Lock()
		if cached, ok := ctx.nfos[key]; ok {
			ctx.mu.Unlock()
			if cached != nil {
				return cached
			}
			continue
		}
		ctx.mu.Unlock()
		text, rerr := sf.readTextAt(sf.LocalDir, cand)
		var data *NFOData
		if rerr == nil {
			data = ParseNFO(text)
		}
		ctx.mu.Lock()
		ctx.nfos[key] = data
		ctx.mu.Unlock()
		if data != nil {
			return data
		}
	}
	return nil
}

// mergeAliases 对应 nfo._merge_aliases：已有别名 + 新名去重合并，
// 逗号拼接、上限 2000 字符。
func mergeAliases(it *Item, names ...string) {
	var existing []string
	for _, a := range strings.Split(it.Str("aliases"), ",") {
		if a != "" {
			existing = append(existing, a)
		}
	}
	merged := append([]string{}, existing...)
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		found := false
		for _, e := range existing {
			if e == n {
				found = true
				break
			}
		}
		if !found {
			merged = append(merged, n)
		}
	}
	if len(merged) == 0 {
		return
	}
	seen := map[string]bool{}
	var dedup []string
	for _, m := range merged {
		if !seen[m] {
			seen[m] = true
			dedup = append(dedup, m)
		}
	}
	joined := strings.Join(dedup, ",")
	if len(joined) > 2000 {
		joined = joined[:2000]
	}
	it.Set("aliases", joined)
}

// ApplyNFO 把 NFO 元数据落到条目上（apply_nfo）。锁定条目整段不写；
// kind 为 episode/season 时只写简介/评分/流信息（+演员不落）。
func ApplyNFO(ctx context.Context, q Querier, logName string, it *Item, data *NFOData, kind string, skipOverview bool, e *Env) {
	if data == nil || it.Bool("metadata_locked") {
		return
	}
	if kind == "movie" || kind == "series" {
		if data.Title != "" {
			it.SetName(data.Title)
			it.Set("sort_name", MakeSortName(data.Title))
		}
		if data.OriginalTitle != "" {
			it.Set("original_title", data.OriginalTitle)
		}
		mergeAliases(it, data.Title, data.OriginalTitle)
		if data.Year != nil && it.Year() == nil {
			it.SetYear(*data.Year)
		}
		if data.Mpaa != "" {
			it.Set("official_rating", data.Mpaa)
		}
		if len(data.Genres) > 0 {
			it.SetGenres(strings.Join(data.Genres, ","))
		}
		if len(data.Studios) > 0 {
			it.Set("studios", strings.Join(data.Studios, ","))
		}
		unbound := it.Bool("manual_unbound")
		if data.TmdbID != "" && !unbound {
			it.SetTmdbID(data.TmdbID)
		}
		if data.ImdbID != "" && !unbound {
			it.SetImdbID(data.ImdbID)
		}
		if data.Poster != "" && it.PosterPath() == "" && it.PrimaryImageURL() == "" {
			it.SetPrimaryImageURL(data.Poster)
		}
		if data.Fanart != "" && it.Str("backdrop_path") == "" && it.Str("backdrop_image_url") == "" {
			it.Set("backdrop_image_url", data.Fanart)
		}
		now := time.Now()
		it.Set("last_scraped_at", now)
		it.SetMetadataSource("nfo")
	}
	sd := data.Stream
	if v, ok := sd["video_codec"].(string); ok && v != "" {
		it.Set("video_codec", v)
	}
	if v, ok := sd["video_width"].(int); ok {
		it.Set("width", int64(v))
	}
	if v, ok := sd["video_height"].(int); ok {
		it.Set("height", int64(v))
	}
	if v, ok := sd["video_duration"].(int); ok {
		it.Set("duration_ticks", int64(v)*10_000_000)
	}
	if v, ok := sd["audio_codec"].(string); ok && v != "" {
		it.Set("audio_codec", v)
	}
	if data.Plot != "" && !(skipOverview && kind == "episode") {
		it.SetOverview(data.Plot)
	}
	if data.Rating != nil {
		it.SetRating(*data.Rating)
	}
	if kind == "movie" || kind == "series" {
		if len(data.Actors) > 0 {
			ApplyPeopleRows(ctx, q, e.Log, it.ID(), data.Actors, true)
		}
	}
}
