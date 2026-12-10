package readapi

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 空白海报卡复现：生产库原样行（2026-12-11 亲验）。
//
//   - 85744 李茂扮太子 lib14 tmdb 903125 有海报 /data/images/94/9465b60f87ba4ec6d174a411.jpg
//   - 85746 李茂扮太子 lib14 tmdb 921995 无海报，merged_into 85744（tmdb 与目标不同）
//   - 133318 A Look Inside lib14 tmdb 1232131，无海报、无 URL（TMDB 该条目本身 poster_path 为 null）
//   - 260241 巫启贤重回演唱会 lib12 tmdb 693657 无海报，merged_into 260242
//   - 260242 巫启贤重回演唱会 lib12 tmdb 693657 2014 年，有海报 /data/images/c1/c1f017901bb1d766a62179e6.jpg
//   - 300976 巫启贤重回演唱会 lib9 tmdb 693657 无海报，merged_into 260242（与目标不在同一库）
//   - 300977 巫启贤重回演唱会 lib9 tmdb 693657 2014 年，无海报，merged_into 300976
//
// 根因（待修前）：普通列表分支只对 episode 排除 merged 行
// （(i.item_type <> 'episode' OR i.merged_into_id IS NULL)），
// movie/series 的 merged 行靠去重键折叠；键含 library_id 与 tmdb，
// 与目标键不同的 merged 行自成一组、作为独立空白卡漏出来。
// 生产量级：34 行 merged movie/series 与目标键不同，其中 30 行无海报。
func blankPosterFixture(t *testing.T, pool *pgxpool.Pool, imgDir string) {
	t.Helper()
	ctx := context.Background()
	libs := `INSERT INTO emby_libraries
		(id, guid, name, is_enabled, is_virtual, kind, sort_order, merge_same, enable_merge)
		VALUES (14, '1b5a48bdda014637a7df83dfa94be7df', '影库', true, false, '', 1, true, false),
		       (12, '8b8e8f465ffa4c3f86e5f9064a34aa69', '演唱会', true, false, '', 2, true, false),
		       (9, 'fdc876acdc384c7c98d7e8a7a593b58e', '华语电影', true, false, '', 3, true, false)`
	if _, err := pool.Exec(ctx, libs); err != nil {
		t.Fatalf("libs: %v", err)
	}
	type row struct {
		id     int64
		guid   string
		lib    int64
		name   string
		sort   string
		year   *int64
		poster string
		url    string
		tmdb   string
		merged *int64
	}
	rows := []row{
		{id: 85744, guid: "58dad122981bd18c536e1a8e8be2c551", lib: 14, name: "李茂扮太子", sort: "lmbtz", year: ip(2022), poster: filepath.Join(imgDir, "94", "9465b60f87ba4ec6d174a411.jpg"), url: "https://image.tmdb.org/t/p/w500/cSYbwtw1nDiGiThWLYOXJNlvbWU.jpg", tmdb: "903125"},
		{id: 85746, guid: "7f54244949c81ba7b570c647a3e4f447", lib: 14, name: "李茂扮太子", sort: "lmbtz", year: ip(2022), tmdb: "921995", merged: ip(85744)},
		{id: 133318, guid: "c26e9dea07478c305fee1438424b5632", lib: 14, name: "A Look Inside", sort: "a look inside", tmdb: "1232131"},
		{id: 260241, guid: "4f9fb6da9b6c604aa5ec74e397879f90", lib: 12, name: "巫启贤重回演唱会", sort: "wqxzhych", tmdb: "693657", merged: ip(260242)},
		{id: 260242, guid: "ddf4770c1d1c119927498a2822fad387", lib: 12, name: "巫启贤重回演唱会", sort: "wqxzhych", year: ip(2014), poster: filepath.Join(imgDir, "c1", "c1f017901bb1d766a62179e6.jpg"), url: "https://image.tmdb.org/t/p/w500/6Y1Q2O2b7Q6X9Q2Q2Q2Q2Q2Q2Q2Q.jpg", tmdb: "693657"},
		{id: 300976, guid: "95d0228084880ca8ae0cd33e97978937", lib: 9, name: "巫启贤重回演唱会", sort: "wqxzhych", tmdb: "693657", merged: ip(260242)},
		{id: 300977, guid: "c819161cd2e06f5152860dbaeb3231a5", lib: 9, name: "巫启贤重回演唱会", sort: "wqxzhych", year: ip(2014), tmdb: "693657", merged: ip(300976)},
	}
	for _, r := range rows {
		if _, err := pool.Exec(ctx, `
			INSERT INTO emby_items
			(id, guid, library_id, item_type, name, sort_name, production_year,
			 poster_path, primary_image_url, tmdb_id, has_identity, merged_into_id,
			 date_added, file_path)
			VALUES ($1, $2, $3, 'movie', $4, $5, $6, $7, $8, $9, true, $10, now(),
				'/mnt/x/' || $4 || '.mkv')`,
			r.id, r.guid, r.lib, r.name, r.sort, r.year, nullIfEmpty(r.poster), nullIfEmpty(r.url), r.tmdb, r.merged); err != nil {
			t.Fatalf("row %d: %v", r.id, err)
		}
	}
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// blankPosterSetup 建库、写两张真实小 JPEG 海报、起 server。
func blankPosterSetup(t *testing.T) (*Server, *pgxpool.Pool) {
	t.Helper()
	t.Setenv("MB_TEST_DATABASE_URL", "postgres://postgres@127.0.0.1:55433/blank_poster_verify?sslmode=disable")
	imgDir := t.TempDir()
	for _, rel := range []string{
		filepath.Join("94", "9465b60f87ba4ec6d174a411.jpg"),
		filepath.Join("c1", "c1f017901bb1d766a62179e6.jpg"),
	} {
		p := filepath.Join(imgDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		img := image.NewRGBA(image.Rect(0, 0, 120, 180))
		for y := 0; y < 180; y++ {
			for x := 0; x < 120; x++ {
				img.Set(x, y, color.RGBA{R: 200, G: 30, B: 60, A: 255})
			}
		}
		if err := jpeg.Encode(f, img, &jpeg.Options{Quality: 85}); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	t.Setenv("EMBY_IMAGE_DIR", imgDir)
	pool := projTestPool(t)
	blankPosterFixture(t, pool, imgDir)
	return projServer(t, pool, "", ""), pool
}

// blankPosterList 跑客户端原样列表请求，返回按 guid 索引的 DTO。
func blankPosterList(t *testing.T, s *Server, libGUID string) map[string]M {
	t.Helper()
	url := fmt.Sprintf("/Items?ParentId=%s&Recursive=true&IncludeItemTypes=Movie&SortBy=ProductionYear,PremiereDate,SortName&SortOrder=Descending&Limit=30", libGUID)
	req := httptest.NewRequest("GET", url, nil)
	res, herr := s.queryItems(context.Background(), req, &User{ID: 1, IsStaff: true})
	if herr != nil {
		t.Fatalf("queryItems lib %s: %v", libGUID, herr)
	}
	items, _ := res["Items"].([]any)
	out := make(map[string]M, len(items))
	for _, it := range items {
		dto, _ := it.(M)
		if id, _ := dto["Id"].(string); id != "" {
			out[id] = dto
		}
	}
	return out
}

func blankPosterHasPrimary(dto M) bool {
	tags, _ := dto["ImageTags"].(M)
	if tags == nil {
		return false
	}
	_, ok := tags["Primary"]
	return ok
}

func TestBlankPosterMergedRowsLeak(t *testing.T) {
	s, _ := blankPosterSetup(t)

	// 影库行：85744 应带海报；85746（merged、tmdb 与目标不同）修前漏出来成空白卡。
	lib14 := blankPosterList(t, s, "1b5a48bdda014637a7df83dfa94be7df")
	if dto, ok := lib14["58dad122981bd18c536e1a8e8be2c551"]; !ok {
		t.Fatalf("影库行缺 85744 李茂扮太子（有海报目标行）")
	} else if !blankPosterHasPrimary(dto) {
		t.Errorf("85744 李茂扮太子应带 Primary ImageTags，实际无")
	}
	if _, ok := lib14["7f54244949c81ba7b570c647a3e4f447"]; ok {
		t.Errorf("影库行仍含 85746（merged_into 85744 的副本行）：应由目标行代表，不应单独成卡")
	}
	// 133318 真无海报数据（TMDB 本身无海报）：修后仍在列、无 tag，属已知数据缺口，不由本单修。
	if dto, ok := lib14["c26e9dea07478c305fee1438424b5632"]; !ok {
		t.Errorf("影库行缺 133318 A Look Inside（无海报数据行应仍在列、待数据处置）")
	} else if blankPosterHasPrimary(dto) {
		t.Errorf("133318 A Look Inside 不应凭空带 Primary ImageTags")
	}

	// 华语电影行：300976/300977 均已合并（目标在演唱会库），修前 300976 漏出来成空白卡。
	lib9 := blankPosterList(t, s, "fdc876acdc384c7c98d7e8a7a593b58e")
	for _, guid := range []string{"95d0228084880ca8ae0cd33e97978937", "c819161cd2e06f5152860dbaeb3231a5"} {
		if _, ok := lib9[guid]; ok {
			t.Errorf("华语电影行仍含 merged 行 %s：应由演唱会库的目标行代表", guid)
		}
	}

	// 演唱会行（对照）：260242 带海报、260241 已折叠，修前修后都应如此。
	lib12 := blankPosterList(t, s, "8b8e8f465ffa4c3f86e5f9064a34aa69")
	if dto, ok := lib12["ddf4770c1d1c119927498a2822fad387"]; !ok {
		t.Fatalf("演唱会行缺 260242 巫启贤重回演唱会（有海报目标行）")
	} else if !blankPosterHasPrimary(dto) {
		t.Errorf("260242 巫启贤重回演唱会应带 Primary ImageTags，实际无")
	}
	if _, ok := lib12["4f9fb6da9b6c604aa5ec74e397879f90"]; ok {
		t.Errorf("演唱会行仍含 260241（merged_into 260242 的副本行）")
	}
}

// TestBlankPosterImageEndpoint 守卫：图片下发链本身是好的——
// 有海报的两行应 200 下发字节；133318 无海报数据应 404（数据缺口，不由本单修）。
func TestBlankPosterImageEndpoint(t *testing.T) {
	s, _ := blankPosterSetup(t)
	user := &User{ID: 1, IsStaff: true}
	for _, tc := range []struct {
		guid string
		want int
	}{
		{"58dad122981bd18c536e1a8e8be2c551", 200},
		{"ddf4770c1d1c119927498a2822fad387", 200},
		{"c26e9dea07478c305fee1438424b5632", 404},
	} {
		req := httptest.NewRequest("GET", "/emby/Items/"+tc.guid+"/Images/Primary?maxWidth=456&quality=90", nil)
		resp, herr := s.itemImageImpl(req, map[string]string{"id": tc.guid, "type": "Primary"}, user)
		if tc.want == 200 {
			if herr != nil {
				t.Errorf("图片 %s：期望 200，实际错误 %v", tc.guid, herr)
				continue
			}
			// 下发可能是内存 body，也可能是 filePath 落盘直发。
			ok := resp != nil && resp.status == 200 && (len(resp.body) > 0 || resp.filePath != "")
			if ok && resp.filePath != "" {
				if fi, err := os.Stat(resp.filePath); err != nil || fi.Size() == 0 {
					ok = false
				}
			}
			if !ok {
				t.Errorf("图片 %s：期望 200 且有字节，实际 %+v", tc.guid, resp)
			}
			continue
		}
		if herr == nil && resp != nil && resp.status == 200 {
			t.Errorf("图片 %s：期望 404（无海报数据），实际 200", tc.guid)
		}
	}
}
