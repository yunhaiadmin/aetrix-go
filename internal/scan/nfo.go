package scan

// nfo.go —— NFO 解析与落库（nfo.py 的 parse_nfo / apply_nfo 移植）。
//
// 口径：锁定条目一律不写（apply 入口守卫）；manual_unbound 条目只落
// 文字/流信息、身份列不写；movie/series 才写 last_scraped_at 与
// metadata_source="nfo"；演员走 _apply_nfo_cast 的「只补不覆盖」边界。

import (
	"context"
	"encoding/xml"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// NfoData 对应 parse_nfo 的产出 dict。
type NfoData struct {
	Kind          string // movie / tvshow / episodedetails / season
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
	Actors        []NfoActor
	Stream        NfoStreamDetails
	Season        string
	Episode       string
}

// NfoActor NFO 演员一项。
type NfoActor struct {
	Name  string
	Role  string
	Image string
}

// NfoStreamDetails NFO streamdetails。
type NfoStreamDetails struct {
	VideoCodec    string
	VideoWidth    int
	VideoHeight   int
	VideoDuration int // 秒
	AudioCodec    string
	AudioChannels int
}

type nfoXML struct {
	XMLName       xml.Name `xml:"-"`
	Title         string   `xml:"title"`
	OriginalTitle string   `xml:"originaltitle"`
	Plot          string   `xml:"plot"`
	Outline       string   `xml:"outline"`
	Tagline       string   `xml:"tagline"`
	Rating        string   `xml:"rating"`
	Ratings       struct {
		Items []struct {
			Name    string `xml:"name,attr"`
			Default string `xml:"default,attr"`
			Value   string `xml:"value"`
		} `xml:"rating"`
	} `xml:"ratings"`
	Year        string   `xml:"year"`
	Premiered   string   `xml:"premiered"`
	Aired       string   `xml:"aired"`
	ReleaseDate string   `xml:"releasedate"`
	Genres      []string `xml:"genre"`
	Studios     []string `xml:"studio"`
	Mpaa        string   `xml:"mpaa"`
	TmdbID      string   `xml:"tmdbid"`
	ImdbID      string   `xml:"imdb_id"`
	ImdbID2     string   `xml:"imdbid"`
	TvdbID      string   `xml:"tvdbid"`
	UniqueIDs   []struct {
		Type  string `xml:"type,attr"`
		Value string `xml:",chardata"`
	} `xml:"uniqueid"`
	Thumbs []struct {
		Aspect string `xml:"aspect,attr"`
		Value  string `xml:",chardata"`
	} `xml:"thumb"`
	Fanart struct {
		Thumbs []string `xml:"thumb"`
	} `xml:"fanart"`
	Actors []struct {
		Name  string `xml:"name"`
		Role  string `xml:"role"`
		Type  string `xml:"type"`
		Thumb string `xml:"thumb"`
	} `xml:"actor"`
	FileInfo struct {
		StreamDetails struct {
			Video struct {
				Codec    string `xml:"codec"`
				MiCodec  string `xml:"micodec"`
				Width    string `xml:"width"`
				Height   string `xml:"height"`
				Duration string `xml:"durationinseconds"`
			} `xml:"video"`
			Audio struct {
				Codec    string `xml:"codec"`
				MiCodec  string `xml:"micodec"`
				Channels string `xml:"channels"`
			} `xml:"audio"`
		} `xml:"streamdetails"`
	} `xml:"fileinfo"`
	Season  string `xml:"season"`
	Episode string `xml:"episode"`
}

var nfoRoots = map[string]bool{"movie": true, "tvshow": true, "episodedetails": true, "season": true}

var yearRe = regexp.MustCompile(`(\d{4})`)

// ParseNFO 解析 NFO 文本；失败或无可用字段返回 nil。
func ParseNFO(text string) *NfoData {
	if text == "" {
		return nil
	}
	text = strings.TrimSpace(strings.TrimPrefix(text, "\uFEFF"))
	if !strings.HasPrefix(text, "<") {
		return nil
	}
	// 先取根标签名判定 kind。
	dec := xml.NewDecoder(strings.NewReader(text))
	var rootName string
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil
		}
		if se, ok := tok.(xml.StartElement); ok {
			rootName = strings.ToLower(se.Name.Local)
			break
		}
	}
	if !nfoRoots[rootName] {
		return nil
	}
	var doc nfoXML
	if err := xml.Unmarshal([]byte(text), &doc); err != nil {
		return nil
	}
	d := &NfoData{Kind: rootName}
	d.Title = strings.TrimSpace(doc.Title)
	d.OriginalTitle = strings.TrimSpace(doc.OriginalTitle)
	d.Plot = strings.TrimSpace(doc.Plot)
	if d.Plot == "" {
		d.Plot = strings.TrimSpace(doc.Outline)
	}
	d.Tagline = strings.TrimSpace(doc.Tagline)
	d.Rating = pickNfoRating(&doc)
	d.Year = pickNfoYear(&doc)
	for _, g := range doc.Genres {
		if s := strings.TrimSpace(g); s != "" {
			d.Genres = append(d.Genres, s)
		}
	}
	for _, s := range doc.Studios {
		if v := strings.TrimSpace(s); v != "" {
			d.Studios = append(d.Studios, v)
		}
	}
	d.Mpaa = strings.TrimSpace(doc.Mpaa)
	d.TmdbID = pickNfoID(&doc, "tmdb")
	d.ImdbID = pickNfoID(&doc, "imdb")
	d.TvdbID = pickNfoID(&doc, "tvdb")
	d.Poster = pickNfoThumb(&doc)
	d.Fanart = pickNfoFanart(&doc)
	d.Actors = parseNfoActors(&doc)
	sd := doc.FileInfo.StreamDetails
	d.Stream.VideoCodec = firstNonEmpty(sd.Video.Codec, sd.Video.MiCodec)
	d.Stream.VideoWidth = atoiSafe(sd.Video.Width)
	d.Stream.VideoHeight = atoiSafe(sd.Video.Height)
	d.Stream.VideoDuration = atoiSafe(sd.Video.Duration)
	d.Stream.AudioCodec = firstNonEmpty(sd.Audio.Codec, sd.Audio.MiCodec)
	d.Stream.AudioChannels = atoiSafe(sd.Audio.Channels)
	if rootName == "episodedetails" {
		d.Season = strings.TrimSpace(doc.Season)
		d.Episode = strings.TrimSpace(doc.Episode)
	}
	if d.Title == "" && d.Plot == "" && d.TmdbID == "" && d.ImdbID == "" {
		return nil
	}
	return d
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

func atoiSafe(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func pickNfoRating(doc *nfoXML) *float64 {
	round1 := func(v float64) *float64 {
		r := float64(int(v*10+0.5)) / 10
		return &r
	}
	var fallback *float64
	for _, r := range doc.Ratings.Items {
		v, err := strconv.ParseFloat(strings.TrimSpace(r.Value), 64)
		if err != nil {
			continue
		}
		if strings.ToLower(r.Name) == "tmdb" || strings.ToLower(r.Default) == "true" {
			return round1(v)
		}
		if fallback == nil {
			fallback = &v
		}
	}
	if fallback != nil {
		return round1(*fallback)
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(doc.Rating), 64); err == nil {
		return round1(v)
	}
	return nil
}

func pickNfoID(doc *nfoXML, idType string) string {
	var direct string
	switch idType {
	case "tmdb":
		direct = strings.TrimSpace(doc.TmdbID)
	case "imdb":
		direct = firstNonEmpty(doc.ImdbID, doc.ImdbID2)
	case "tvdb":
		direct = strings.TrimSpace(doc.TvdbID)
	}
	if direct != "" {
		return direct
	}
	for _, u := range doc.UniqueIDs {
		if strings.ToLower(u.Type) == idType && strings.TrimSpace(u.Value) != "" {
			return strings.TrimSpace(u.Value)
		}
	}
	return ""
}

func pickNfoYear(doc *nfoXML) *int {
	nowYear := time.Now().Year()
	for _, raw := range []string{doc.Year, doc.Premiered, doc.Aired, doc.ReleaseDate} {
		m := yearRe.FindStringSubmatch(raw)
		if m == nil {
			continue
		}
		y, _ := strconv.Atoi(m[1])
		if y >= 1900 && y <= nowYear+2 {
			return &y
		}
	}
	return nil
}

func pickNfoThumb(doc *nfoXML) string {
	for _, t := range doc.Thumbs {
		aspect := strings.ToLower(t.Aspect)
		if aspect == "" {
			aspect = "poster"
		}
		if aspect != "poster" {
			continue
		}
		v := strings.TrimSpace(t.Value)
		if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
			return v
		}
	}
	return ""
}

func pickNfoFanart(doc *nfoXML) string {
	for _, v := range doc.Fanart.Thumbs {
		v = strings.TrimSpace(v)
		if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
			return v
		}
	}
	return ""
}

func parseNfoActors(doc *nfoXML) []NfoActor {
	var out []NfoActor
	seen := map[string]bool{}
	for _, a := range doc.Actors {
		name := strings.TrimSpace(a.Name)
		if name == "" || seen[name] {
			continue
		}
		if t := strings.TrimSpace(a.Type); t != "" && strings.ToLower(t) != "actor" {
			continue
		}
		seen[name] = true
		thumb := strings.TrimSpace(a.Thumb)
		if !strings.HasPrefix(thumb, "http://") && !strings.HasPrefix(thumb, "https://") {
			thumb = ""
		}
		out = append(out, NfoActor{Name: name, Role: strings.TrimSpace(a.Role), Image: thumb})
	}
	return out
}

// HasContent _nfo_has_content：title/plot/tmdb/imdb 任一非空。
func (d *NfoData) HasContent() bool {
	return d != nil && (d.Title != "" || d.Plot != "" || d.TmdbID != "" || d.ImdbID != "")
}

// NfoCandidates 按 Kodi 约定给出 NFO 候选文件名（_nfo_candidates）。
func NfoCandidates(kind, name string) []string {
	stem := name
	if i := strings.LastIndex(name, "."); i > 0 {
		stem = name[:i]
	}
	switch kind {
	case "movie":
		return []string{stem + ".nfo", name + ".nfo", "movie.nfo"}
	case "series":
		return []string{"tvshow.nfo"}
	default: // episode
		return []string{name + ".nfo", stem + ".nfo"}
	}
}

// ApplyNFO 把 NFO 元数据落到条目上（apply_nfo 移植）。
// kind: movie/series/episode/season。db 非 nil 且 kind∈{movie,series}
// 时落演员（走 ApplyNFOCast）。
func ApplyNFO(item *Item, data *NfoData, kind string) {
	if item == nil || data == nil {
		return
	}
	if boolVal(item.MetadataLocked) {
		return
	}
	if kind == "movie" || kind == "series" {
		if data.Title != "" {
			item.Name = data.Title
			item.SortName = strPtr(MakeSortName(LoadConfig(), data.Title))
		}
		if data.OriginalTitle != "" {
			item.OriginalTitle = strPtr(data.OriginalTitle)
		}
		mergeAliases(item, data.Title, data.OriginalTitle)
		if data.Year != nil && item.ProductionYear == nil {
			item.ProductionYear = data.Year
		}
		if data.Mpaa != "" {
			item.OfficialRating = strPtr(data.Mpaa)
		}
		if len(data.Genres) > 0 {
			item.Genres = strPtr(strings.Join(data.Genres, ","))
		}
		if len(data.Studios) > 0 {
			item.Studios = strPtr(strings.Join(data.Studios, ","))
		}
		if !boolVal(item.ManualUnbound) {
			if data.TmdbID != "" {
				item.TmdbID = strPtr(data.TmdbID)
			}
			if data.ImdbID != "" {
				item.ImdbID = strPtr(data.ImdbID)
			}
		}
		if data.Poster != "" && strOr(item.PosterPath) == "" && strOr(item.PrimaryImageURL) == "" {
			item.PrimaryImageURL = strPtr(data.Poster)
		}
		if data.Fanart != "" && strOr(item.BackdropPath) == "" && strOr(item.BackdropImageURL) == "" {
			item.BackdropImageURL = strPtr(data.Fanart)
		}
		now := time.Now()
		item.LastScrapedAt = &now
		item.MetadataSource = strPtr("nfo")
	}
	sd := data.Stream
	if sd.VideoCodec != "" {
		item.VideoCodec = strPtr(sd.VideoCodec)
	}
	if sd.VideoWidth > 0 {
		item.Width = intPtrV(sd.VideoWidth)
	}
	if sd.VideoHeight > 0 {
		item.Height = intPtrV(sd.VideoHeight)
	}
	if sd.VideoDuration > 0 {
		item.DurationTicks = int64PtrV(int64(sd.VideoDuration) * 10_000_000)
	}
	if sd.AudioCodec != "" {
		item.AudioCodec = strPtr(sd.AudioCodec)
	}
	if data.Plot != "" {
		item.Overview = strPtr(data.Plot)
	}
	if data.Rating != nil {
		item.CommunityRating = data.Rating
	}
}

func mergeAliases(item *Item, names ...string) {
	var existing []string
	if item.Aliases != nil {
		for _, a := range strings.Split(*item.Aliases, ",") {
			if a != "" {
				existing = append(existing, a)
			}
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
	var uniq []string
	for _, m := range merged {
		if !seen[m] {
			seen[m] = true
			uniq = append(uniq, m)
		}
	}
	joined := strings.Join(uniq, ",")
	if len(joined) > 2000 {
		joined = joined[:2000]
	}
	item.Aliases = &joined
}

// LoadPeople 取条目现有演员行（_apply_nfo_cast 用）。
func (s *Store) LoadPeople(ctx context.Context, q pgxQuerier, itemID int64) ([]PersonRow, []int64, error) {
	rows, err := q.Query(ctx, `SELECT id, name, COALESCE(role,''), COALESCE(image,'')
		FROM emby_people WHERE item_id=$1 ORDER BY sort_order, id`, itemID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var people []PersonRow
	var ids []int64
	for rows.Next() {
		var id int64
		var p PersonRow
		var role, image string
		if err := rows.Scan(&id, &p.Name, &role, &image); err != nil {
			return nil, nil, err
		}
		p.Role = &role
		p.Image = &image
		people = append(people, p)
		ids = append(ids, id)
	}
	return people, ids, rows.Err()
}

// FillPerson 补已有演员行的空 role/空头像（_apply_nfo_cast 的补空支）。
func (s *Store) FillPerson(ctx context.Context, q pgxQuerier, personID int64, role, image *string) error {
	_, err := q.Exec(ctx, `UPDATE emby_people SET role=COALESCE(NULLIF(role,''), $2),
		image=COALESCE(NULLIF(image,''), $3) WHERE id=$1`, personID, role, image)
	return err
}

// InsertPeople 追加演员行（_apply_nfo_cast 的新增支）。
func (s *Store) InsertPeople(ctx context.Context, q pgxQuerier, itemID int64, people []PersonRow) error {
	for _, p := range people {
		_, err := q.Exec(ctx, `INSERT INTO emby_people (item_id, name, role, image, sort_order, person_tmdb_id)
			VALUES ($1,$2,$3,$4,$5,$6)`, itemID, p.Name, strOr(p.Role), strOr(p.Image), p.SortOrder, strOr(p.PersonTmdbID))
		if err != nil {
			return err
		}
	}
	return nil
}

// ApplyNFOCast NFO 演员落库（_apply_nfo_cast）：已有行只补空、新条目整表新增。
func ApplyNFOCast(ctx context.Context, st *Store, q pgxQuerier, item *Item, actors []NfoActor) {
	if len(actors) == 0 || item == nil || item.ID == 0 {
		return
	}
	existing, ids, err := st.LoadPeople(ctx, q, item.ID)
	if err != nil {
		return
	}
	trunc := func(s string, n int) string {
		r := []rune(s)
		if len(r) > n {
			return string(r[:n])
		}
		return s
	}
	if len(existing) > 0 {
		byName := map[string]NfoActor{}
		for _, a := range actors {
			byName[a.Name] = a
		}
		for i, p := range existing {
			a, ok := byName[p.Name]
			if !ok {
				continue
			}
			var role, image *string
			if a.Role != "" && strOr(p.Role) == "" {
				r := trunc(a.Role, 200)
				role = &r
			}
			if a.Image != "" && strOr(p.Image) == "" {
				im := trunc(a.Image, 1024)
				image = &im
			}
			if role != nil || image != nil {
				_ = st.FillPerson(ctx, q, ids[i], role, image)
			}
		}
		return
	}
	rows := make([]PersonRow, 0, len(actors))
	for idx, a := range actors {
		rows = append(rows, PersonRow{
			Name:      trunc(a.Name, 200),
			Role:      strPtr(trunc(a.Role, 200)),
			Image:     strPtr(trunc(a.Image, 1024)),
			SortOrder: idx,
		})
	}
	_ = st.InsertPeople(ctx, q, item.ID, rows)
}
