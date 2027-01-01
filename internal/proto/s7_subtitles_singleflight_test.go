package proto

// 内嵌字幕抽取单飞并发计数回归：同条目同轨并发只起一个
// ffmpeg，等待者共享同一结果/同一错误；首个请求方 ctx 取消
// 不连累等待者（WithoutCancel）；失败后下一请求可重试。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// writeFakeFFmpeg 写一个计数型假 ffmpeg：每次运行往 countPath
// 追加一行、睡 0.3 秒（撑开并发窗口），成功时把 WEBVTT 写到
// 最后一个参数（抽取的 .part 临时文件），失败时退出码 1。
func writeFakeFFmpeg(t *testing.T, dir, countPath string, fail bool) string {
	t.Helper()
	body := "#!/bin/sh\n" +
		"echo run >> " + countPath + "\n" +
		"sleep 0.3\n"
	if fail {
		body += "exit 1\n"
	} else {
		body += "for last; do :; done\n" +
			"printf 'WEBVTT\\n\\n00:00:01.000 --> 00:00:02.000\\nhello\\n' > \"$last\"\n"
	}
	path := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func countRuns(t *testing.T, countPath string) int {
	t.Helper()
	raw, err := os.ReadFile(countPath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	return strings.Count(string(raw), "run\n")
}

func concurrentExtract(s *Server, ctxs []context.Context, mediaPath, guid string, streamIndex int64) ([]string, []*s7HTTPError) {
	n := len(ctxs)
	paths := make([]string, n)
	herrs := make([]*s7HTTPError, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			paths[i], herrs[i] = s.extractEmbedded(ctxs[i], mediaPath, guid, streamIndex, 0)
		}(i)
	}
	close(start)
	wg.Wait()
	return paths, herrs
}

func TestExtractEmbeddedSingleFlight(t *testing.T) {
	dir := t.TempDir()
	countPath := filepath.Join(dir, "count")
	t.Setenv("EMBY_SUBTITLE_DIR", filepath.Join(dir, "subs"))
	t.Setenv("EMBY_FFMPEG_PATH", writeFakeFFmpeg(t, dir, countPath, false))
	media := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(media, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	// 首个请求方 ctx 预先取消：抽取走 WithoutCancel 后台任务，
	// 不连累同轨等待者，缓存照常落盘。
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	ctxs := make([]context.Context, 8)
	ctxs[0] = cancelled
	for i := 1; i < len(ctxs); i++ {
		ctxs[i] = context.Background()
	}
	paths, herrs := concurrentExtract(s, ctxs, media, "guid-singleflight", 3)
	for i := range paths {
		if herrs[i] != nil {
			t.Fatalf("caller %d: %v", i, herrs[i])
		}
		if paths[i] != paths[0] || paths[i] == "" {
			t.Fatalf("caller %d: path=%q want %q", i, paths[i], paths[0])
		}
	}
	if got := countRuns(t, countPath); got != 1 {
		t.Fatalf("同集同轨并发应只起 1 个 ffmpeg，实际 %d 个", got)
	}
	// 缓存命中后不再抽取。
	if _, herr := s.extractEmbedded(context.Background(), media, "guid-singleflight", 3, 0); herr != nil {
		t.Fatal(herr)
	}
	if got := countRuns(t, countPath); got != 1 {
		t.Fatalf("缓存命中不许再抽，ffmpeg 累计 %d 个", got)
	}
}

func TestExtractEmbeddedSingleFlightSharedErrorAndRetry(t *testing.T) {
	dir := t.TempDir()
	countPath := filepath.Join(dir, "count")
	t.Setenv("EMBY_SUBTITLE_DIR", filepath.Join(dir, "subs"))
	t.Setenv("EMBY_FFMPEG_PATH", writeFakeFFmpeg(t, dir, countPath, true))
	media := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(media, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	ctxs := make([]context.Context, 6)
	for i := range ctxs {
		ctxs[i] = context.Background()
	}
	_, herrs := concurrentExtract(s, ctxs, media, "guid-singleflight-fail", 2)
	for i, herr := range herrs {
		if herr == nil || herr.Status != 404 {
			t.Fatalf("caller %d: 应共享抽取失败 404，实际 %v", i, herr)
		}
	}
	if got := countRuns(t, countPath); got != 1 {
		t.Fatalf("失败时等待者不许各起一个 ffmpeg：应 1 个，实际 %d 个", got)
	}
	// 失败不缓存：下一请求重新抽取（再失败一次，计数变 2）。
	if _, herr := s.extractEmbedded(context.Background(), media, "guid-singleflight-fail", 2, 0); herr == nil {
		t.Fatal("重试应再次失败")
	}
	if got := countRuns(t, countPath); got != 2 {
		t.Fatalf("失败后应允许重试抽取，ffmpeg 累计应 2 个，实际 %d 个", got)
	}
}
