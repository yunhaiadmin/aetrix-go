package metasources

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/altmeta"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResp(body string) *http.Response {
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// fakeNet 按 host 路由的假网络：tvmaze。
func fakeNet(t *testing.T) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Host, "tvmaze") {
			return jsonResp(`[{"show":{"id":99,"name":"Chainsaw Man","summary":"<p>EN overview</p>","genres":["Anime"],"rating":{"average":8.5},"premiered":"2022-10-12","image":{"original":"http://img/maze.jpg"},"externals":{"imdb":"tt13616990"}}}]`), nil
		}
		return jsonResp(`{}`), nil
	})}
}

func snapOf(sources ...SourceConfig) *Snapshot {
	return &Snapshot{Enabled: true, PreferChinese: true, Sources: sources}
}

func TestCollectTVmazeHit(t *testing.T) {
	deps := &Deps{HTTPClient: fakeNet(t), DoubanEnabled: func(context.Context) bool { return false }}
	snap := snapOf(
		SourceConfig{ID: "tvmaze", Label: "TVmaze", Enabled: true, Lang: "en"},
		SourceConfig{ID: "omdb", Label: "OMDb", Enabled: true, RequiresKey: true, Lang: "en"},
		SourceConfig{ID: "douban", Label: "豆瓣", Enabled: true, Lang: "zh"},
	)
	res := deps.Collect(context.Background(), snap, "Chainsaw Man", ip(2022), "series", CollectOptions{})
	if res.Fields["title"] != "Chainsaw Man" {
		t.Fatalf("fields = %v", res.Fields)
	}
	if res.ExternalIDs["tvmaze"] != "99" || res.ExternalIDs["imdb"] != "tt13616990" {
		t.Fatalf("ids = %v", res.ExternalIDs)
	}
	var sawSkipKey, sawSkipDouban bool
	for _, o := range res.Outcomes {
		if o.Source == "omdb" && o.Skipped == "需要密钥但一个都没配" {
			sawSkipKey = true
		}
		if o.Source == "douban" && o.Skipped == "豆瓣开关已关闭，已跳过" {
			sawSkipDouban = true
		}
	}
	if !sawSkipKey || !sawSkipDouban {
		t.Fatalf("outcomes = %+v", res.Outcomes)
	}
}

func TestCollectMasterSwitchOff(t *testing.T) {
	deps := &Deps{HTTPClient: fakeNet(t)}
	snap := snapOf(SourceConfig{ID: "tvmaze", Enabled: true})
	snap.Enabled = false
	res := deps.Collect(context.Background(), snap, "Chainsaw Man", nil, "series", CollectOptions{})
	if len(res.Outcomes) != 0 || len(res.Fields) != 0 {
		t.Fatalf("master off must return empty, got %+v", res)
	}
}

func TestCollectRelayOriginalTitle(t *testing.T) {
	// Bangumi 假服务器：中文名命中、原名给英文名。
	bgmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"list":[{"id":7,"name":"Chainsaw Man","name_cn":"电锯人","type":2,"air_date":"2022-10-12","images":{"large":"http://img/l.jpg"}}]}`)
	}))
	defer bgmSrv.Close()
	oldBgm := altmeta.BangumiSearchURL
	altmeta.BangumiSearchURL = bgmSrv.URL + "/search/subject"
	defer func() { altmeta.BangumiSearchURL = oldBgm }()

	// TMDB 假服务器：中文名搜不到、英文原名搜得到。
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/search/") {
			if r.URL.Query().Get("query") == "Chainsaw Man" {
				fmt.Fprint(w, `{"results":[{"id":1234,"name":"Chainsaw Man","original_name":"Chainsaw Man","first_air_date":"2022-10-12","overview":"TMDB overview","poster_path":"/p.jpg"}]}`)
				return
			}
			fmt.Fprint(w, `{"results":[]}`)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer tmdbSrv.Close()
	t.Setenv("TMDB_API_BASE", tmdbSrv.URL)
	t.Setenv("TMDB_API_KEYS", "k1")
	t.Setenv("EMBY_TMDB_CACHE_DIR", t.TempDir())
	t.Setenv("EMBY_CACHE_DIR", t.TempDir())
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	deps := &Deps{TMDB: tmdb.New(cfg, nil, nil), HTTPClient: fakeNet(t),
		DoubanEnabled: func(context.Context) bool { return false }}
	snap := snapOf(
		SourceConfig{ID: "bangumi", Label: "Bangumi（番组）", Enabled: true, Lang: "zh"},
		SourceConfig{ID: "tmdb", Label: "TMDB", Enabled: true, RequiresKey: true, Lang: "en", Keys: []string{"k1"}},
	)
	res := deps.Collect(context.Background(), snap, "电锯人", ip(2022), "series", CollectOptions{})
	if res.ExternalIDs["bangumi"] != "7" {
		t.Fatalf("ids = %v outcomes=%+v", res.ExternalIDs, res.Outcomes)
	}
	if res.ExternalIDs["tmdb"] != "1234" {
		t.Fatalf("relay must land tmdb id, ids=%v outcomes=%+v", res.ExternalIDs, res.Outcomes)
	}
	var sawRelay bool
	for _, o := range res.Outcomes {
		if o.Label == "TMDB（原名接力）" && o.Hit {
			sawRelay = true
		}
	}
	if !sawRelay {
		t.Fatalf("relay outcome missing: %+v", res.Outcomes)
	}
	// 中文优先：标题仍是 bangumi 的中文名
	if res.Fields["title"] != "电锯人" {
		t.Fatalf("title = %v", res.Fields["title"])
	}
}

func TestKeyPoolRotationAndCooldown(t *testing.T) {
	ResetAllPools()
	pool := PoolFor("testsrc", []string{"a", "b", "c"})
	if got := pool.PickAny(); got != "a" {
		t.Fatalf("first pick = %q", got)
	}
	if got := pool.PickAny(); got != "b" {
		t.Fatalf("second pick = %q", got)
	}
	pool.NoteInvalid("c")
	if got := pool.PickAny(); got != "a" { // c 冷却中，轮转回 a
		t.Fatalf("pick after invalid = %q", got)
	}
	pool.NoteInvalid("a")
	pool.NoteInvalid("b")
	// 全冷却时 PickAny 仍返回一把（冷却是优化不是锁死）
	if got := pool.PickAny(); got == "" {
		t.Fatal("all cooled must still return a key")
	}
	if pool.CoolingCount() != 3 {
		t.Fatalf("cooling = %d", pool.CoolingCount())
	}
	if Mask("secretkey1234") != "****1234" || Mask("ab") != "****" {
		t.Fatal("mask mismatch")
	}
	ResetAllPools()
}
