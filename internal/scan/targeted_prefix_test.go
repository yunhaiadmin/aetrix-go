package scan

// targeted_prefix_test.go —— 定向扫描（targeted）挂载来源根丢来源
// 前缀的回归（2026-12-02 生产实证）：
//
//   - 生产 emby_scan_runs 大量 partial，error 形如
//     「mount://1/MoviePilot/剧集/动漫: 挂载列举失败:
//     精灵梦叶罗丽 (2013)/Season 6: rclone rc /operations/list
//     返回 404 directory not found」，失败请求的 remote 是相对
//     来源根的路径（丢了 MoviePilot/剧集/动漫/ 前缀），fs 是裸
//     挂载 MP:。
//   - 根因：targetedLocalRoots 对挂载来源把 LimitPrefixes（存储
//     路径空间）减去来源前缀后得到「相对来源根」的 rel，enumMount
//     却把它当「相对挂载根」的 walk 根直接喂 ListDir——主 walk
//     用的是 SubPath（挂载根相对），两边口径不一致。
//   - 中招面：定向轮（变更/到期复查入队，limit_prefixes 指向新
//     剧/新季目录）× 子目录来源；整源全量 walk 不受影响。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// 定向根展开：挂载子目录来源必须拼回 SubPath（挂载根相对）。
func TestTargetedRootsMountKeepsSubpathPrefix(t *testing.T) {
	src := Source{Kind: "mount", MountID: 1, SubPath: "/MoviePilot/剧集/动漫"}
	snap := &Snapshot{Targeted: true, LimitPrefixes: []string{
		"mount://1/MoviePilot/剧集/动漫/精灵梦叶罗丽 (2013)/Season 6",
	}}
	roots := targetedLocalRoots(src, snap)
	want := []string{"MoviePilot/剧集/动漫/精灵梦叶罗丽 (2013)/Season 6"}
	if fmt.Sprint(roots) != fmt.Sprint(want) {
		t.Fatalf("定向根丢来源前缀: got %v want %v", roots, want)
	}
}

// 定向前缀恰好等于来源根（整源定向）→ 根就是 SubPath 本身，
// 不是空串（空串会变成走整个挂载根）。
func TestTargetedRootsMountWholeSource(t *testing.T) {
	src := Source{Kind: "mount", MountID: 1, SubPath: "/MoviePilot/剧集/动漫"}
	snap := &Snapshot{Targeted: true, LimitPrefixes: []string{
		"mount://1/MoviePilot/剧集/动漫",
	}}
	roots := targetedLocalRoots(src, snap)
	want := []string{"MoviePilot/剧集/动漫"}
	if fmt.Sprint(roots) != fmt.Sprint(want) {
		t.Fatalf("整源定向根应为 SubPath: got %v want %v", roots, want)
	}
}

// 挂载根来源（SubPath=/）的定向根保持挂载根相对不变。
func TestTargetedRootsMountRootSource(t *testing.T) {
	src := Source{Kind: "mount", MountID: 2, SubPath: "/"}
	snap := &Snapshot{Targeted: true, LimitPrefixes: []string{
		"mount://2/剧集/日韩剧/某剧 (2026)/Season 1",
	}}
	roots := targetedLocalRoots(src, snap)
	want := []string{"剧集/日韩剧/某剧 (2026)/Season 1"}
	if fmt.Sprint(roots) != fmt.Sprint(want) {
		t.Fatalf("根来源定向根不应变: got %v want %v", roots, want)
	}
}

// 本机来源的定向根口径不变（LocalPath 拼 rel）。
func TestTargetedRootsLocalUnchanged(t *testing.T) {
	src := Source{Kind: "local", LocalPath: "/data/动漫"}
	snap := &Snapshot{Targeted: true, LimitPrefixes: []string{
		"/data/动漫/某剧 (2026)/Season 1",
	}}
	roots := targetedLocalRoots(src, snap)
	want := []string{"/data/动漫/某剧 (2026)/Season 1"}
	if fmt.Sprint(roots) != fmt.Sprint(want) {
		t.Fatalf("本机定向根不应变: got %v want %v", roots, want)
	}
}

// recordingRCD 记录每次列举的 (fs, remote)，目录树按完整 remote
// 建（与生产 rcd 口径一致：remote 必须是挂载根起算的完整路径，
// 缺前缀直接 404）。
type recordingRCD struct {
	mu      sync.Mutex
	dirs    map[string][]rcListEntry
	remotes []string
	fss     []string
}

func (f *recordingRCD) handler(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/operations/list") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	var body struct {
		FS     string `json:"fs"`
		Remote string `json:"remote"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.remotes = append(f.remotes, body.Remote)
	f.fss = append(f.fss, body.FS)
	ents, ok := f.dirs[body.Remote]
	f.mu.Unlock()
	if !ok {
		http.Error(w, `{"error":"error in ListJSON: directory not found"}`, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"list": ents})
}

func (f *recordingRCD) recorded() (fss, remotes []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.fss...), append([]string(nil), f.remotes...)
}

func newRecordingProvider(t *testing.T, f *recordingRCD, mountID int64, fs string) *RcloneProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	m := &StorageMount{
		ID: mountID, Name: "fake", MountType: "rclone",
		Path:   "rclone:" + fs,
		Config: fmt.Sprintf(`{"rc_url":%q,"fs":%q}`, srv.URL, fs),
	}
	return NewRcloneProvider(m)
}

// 端到端：定向根 → WalkMediaStream 列举。目录树只在完整路径下
// 存在，丢前缀必然 404（先红后绿的红侧形态与生产一致）。
func TestTargetedWalkMountPrefixEndToEnd(t *testing.T) {
	cases := []struct {
		name     string
		mountID  int64
		fs       string
		subPath  string
		prefix   string // LimitPrefixes 里的存储路径前缀
		tree     map[string][]rcListEntry
		wantFile string
	}{
		{
			name:    "MP 挂载(1)新季目录",
			mountID: 1, fs: "MP:",
			subPath: "/MoviePilot/剧集/动漫",
			prefix:  "mount://1/MoviePilot/剧集/动漫/精灵梦叶罗丽 (2013)/Season 6",
			tree: map[string][]rcListEntry{
				"MoviePilot/剧集/动漫/精灵梦叶罗丽 (2013)/Season 6": {
					fileEntry("S06E01.mkv", 100),
				},
			},
			wantFile: "MoviePilot/剧集/动漫/精灵梦叶罗丽 (2013)/Season 6/S06E01.mkv",
		},
		{
			name:    "paul 挂载(2)新剧目录",
			mountID: 2, fs: "paul_emby:",
			subPath: "/剧集/欧美剧",
			prefix:  "mount://2/剧集/欧美剧/大门之外 (2025)/Season 2",
			tree: map[string][]rcListEntry{
				"剧集/欧美剧/大门之外 (2025)/Season 2": {
					fileEntry("S02E01.mkv", 200),
				},
			},
			wantFile: "剧集/欧美剧/大门之外 (2025)/Season 2/S02E01.mkv",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &recordingRCD{dirs: tc.tree}
			prov := newRecordingProvider(t, f, tc.mountID, tc.fs)
			src := Source{Kind: "mount", MountID: tc.mountID, SubPath: tc.subPath, Provider: prov}
			snap := &Snapshot{Targeted: true, LimitPrefixes: []string{tc.prefix}}
			roots := targetedLocalRoots(src, snap)
			if len(roots) != 1 {
				t.Fatalf("定向根数量不符: %v", roots)
			}
			var got []MountFile
			err := prov.WalkMediaStream(context.Background(), roots[0], func(mf MountFile) error {
				got = append(got, mf)
				return nil
			})
			if err != nil {
				t.Fatalf("定向 walk 不应报错（生产 partial 同款）: %v", err)
			}
			if len(got) != 1 || got[0].Rel != tc.wantFile {
				t.Fatalf("文件产出不符: %v", got)
			}
			// 发出的每个 remote 都必须带来源 SubPath 前缀、fs 为裸挂载名。
			fss, remotes := f.recorded()
			if len(remotes) == 0 {
				t.Fatal("没有发出列举请求")
			}
			wantPrefix := strings.Trim(tc.subPath, "/") + "/"
			for i, remote := range remotes {
				if !strings.HasPrefix(remote, wantPrefix) {
					t.Fatalf("第 %d 次列举 remote 丢来源前缀: fs=%q remote=%q", i, fss[i], remote)
				}
				if fss[i] != tc.fs {
					t.Fatalf("第 %d 次列举 fs 不符: %q want %q", i, fss[i], tc.fs)
				}
			}
		})
	}
}

// 真实 404 与拼错前缀必须可区分：定向根指向已删除目录时，walk
// 仍应报错（按现有缺失口径由上层记 partial/failed），不许被吞
// 成空目录静默成功。本用例钉住「修完前缀后真 404 照样报错」。
func TestTargetedWalkRealMissingDirStillErrors(t *testing.T) {
	f := &recordingRCD{dirs: map[string][]rcListEntry{}}
	prov := newRecordingProvider(t, f, 1, "MP:")
	src := Source{Kind: "mount", MountID: 1, SubPath: "/MoviePilot/剧集/动漫", Provider: prov}
	snap := &Snapshot{Targeted: true, LimitPrefixes: []string{
		"mount://1/MoviePilot/剧集/动漫/已删除剧 (2020)/Season 1",
	}}
	roots := targetedLocalRoots(src, snap)
	if len(roots) != 1 {
		t.Fatalf("定向根数量不符: %v", roots)
	}
	err := prov.WalkMediaStream(context.Background(), roots[0], func(mf MountFile) error {
		return nil
	})
	if err == nil {
		t.Fatal("目录真实不存在应报错，不许吞成空目录")
	}
	// 报错里点名的应是带完整前缀的路径（与主 walk 同口径）。
	if !strings.Contains(err.Error(), "MoviePilot/剧集/动漫/已删除剧 (2020)/Season 1") {
		t.Fatalf("错误应点名完整路径, got: %v", err)
	}
}
