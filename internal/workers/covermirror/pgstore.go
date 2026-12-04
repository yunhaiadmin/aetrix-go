package covermirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgStore 是 Store 的 PG 实现。
type PgStore struct {
	pool     *pgxpool.Pool
	imageDir string
	retryMax int
	httpGet  func(ctx context.Context, url string) ([]byte, string, error)
}

// NewPgStore 建 PG 存储；httpGet 为空时用内置下载器。
func NewPgStore(pool *pgxpool.Pool, imageDir string, retryMax int,
	httpGet func(ctx context.Context, url string) ([]byte, string, error)) *PgStore {
	return &PgStore{pool: pool, imageDir: imageDir, retryMax: retryMax, httpGet: httpGet}
}

func (s *PgStore) mirrorDir() string { return filepath.Join(s.imageDir, MirrorDirName) }

// isCachedPath 复刻 image_store.is_cached_path。
func (s *PgStore) isCachedPath(path string) bool {
	if path == "" || strings.HasPrefix(path, "http") {
		return false
	}
	root, err := filepath.Abs(s.imageDir)
	if err != nil {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	return strings.HasPrefix(abs, root+string(os.PathSeparator))
}

// resolveLocalPath：相对路径拼 image_dir，绝对路径直接用；文件在才回。
func (s *PgStore) resolveLocalPath(rel string) string {
	if rel == "" {
		return ""
	}
	abs := rel
	if !filepath.IsAbs(abs) {
		abs, _ = filepath.Abs(filepath.Join(s.imageDir, abs))
	}
	if fi, err := os.Stat(abs); err == nil && !fi.IsDir() {
		return abs
	}
	return ""
}

// localFileForGUID 复刻 _local_file_for_guid：先按库 guid 查 cover_path，
// 再按条目 guid 查 poster_path（须是缓存路径且文件在）。
func (s *PgStore) localFileForGUID(ctx context.Context, guid string) (string, error) {
	var coverPath *string
	err := s.pool.QueryRow(ctx,
		`SELECT cover_path FROM emby_libraries WHERE guid = $1`, guid).Scan(&coverPath)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if coverPath != nil {
		if p := s.resolveLocalPath(*coverPath); p != "" {
			return p, nil
		}
	}
	var posterPath *string
	err = s.pool.QueryRow(ctx,
		`SELECT poster_path FROM emby_items WHERE guid = $1`, guid).Scan(&posterPath)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if posterPath != nil && s.isCachedPath(*posterPath) {
		if fi, err := os.Stat(*posterPath); err == nil && !fi.IsDir() {
			return *posterPath, nil
		}
	}
	return "", nil
}

// ErrUnresolvable 是源解析失败（kind 进 last_error_kind，不抛到调用方）。
type ErrUnresolvable struct{ Kind string }

func (e *ErrUnresolvable) Error() string { return "unresolvable: " + e.Kind }

// readCapped 读文件，上限 MaxMirrorBytes+1（超了调用方判 too_large）。
func readCapped(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, &ErrUnresolvable{Kind: "local_missing"}
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, MaxMirrorBytes+1))
}

// downloadHTTP 复刻 _download_http：15 秒超时、跟随跳转、8MB 上限。
func downloadHTTP(ctx context.Context, url string) ([]byte, string, error) {
	client := NewHTTPClient()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", &ErrUnresolvable{Kind: "error"}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", &ErrUnresolvable{Kind: "error"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", &ErrUnresolvable{Kind: fmt.Sprintf("http_%d", resp.StatusCode)}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxMirrorBytes+1))
	if err != nil {
		return nil, "", &ErrUnresolvable{Kind: "error"}
	}
	if len(data) > MaxMirrorBytes {
		return nil, "", &ErrUnresolvable{Kind: "too_large"}
	}
	ctype := strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	return data, ctype, nil
}

// resolveSourceBytes 复刻 resolve_source_bytes：hint 文件 → Images 路由
// guid 解析 → http(s) 远端下载；其它一律 unresolvable。
func (s *PgStore) resolveSourceBytes(ctx context.Context, row Row) ([]byte, string, string, error) {
	url := row.SourceURL
	hint := ""
	if row.LocalPathHint != nil {
		hint = strings.TrimSpace(*row.LocalPathHint)
	}
	if hint != "" {
		if _, err := os.Stat(hint); err != nil {
			return nil, "", "", &ErrUnresolvable{Kind: "local_missing"}
		}
		if SourceHash(url, hint) != row.SourceHash {
			return nil, "", "", &ErrUnresolvable{Kind: "source_changed"}
		}
		data, err := readCapped(hint)
		if err != nil {
			return nil, "", "", err
		}
		if len(data) > MaxMirrorBytes {
			return nil, "", "", &ErrUnresolvable{Kind: "too_large"}
		}
		ext := ExtFor(data, "", hint)
		if ext == "" {
			return nil, "", "", &ErrUnresolvable{Kind: "unknown_type"}
		}
		return data, ContentTypeForExt(ext), ext, nil
	}
	if guid := ImagesRouteGUID(url); guid != "" {
		path, err := s.localFileForGUID(ctx, guid)
		if err != nil {
			return nil, "", "", &ErrUnresolvable{Kind: "error"}
		}
		if path == "" {
			return nil, "", "", &ErrUnresolvable{Kind: "local_missing"}
		}
		data, err := readCapped(path)
		if err != nil {
			return nil, "", "", err
		}
		if len(data) > MaxMirrorBytes {
			return nil, "", "", &ErrUnresolvable{Kind: "too_large"}
		}
		ext := ExtFor(data, "", path)
		if ext == "" {
			return nil, "", "", &ErrUnresolvable{Kind: "unknown_type"}
		}
		return data, ContentTypeForExt(ext), ext, nil
	}
	lowered := strings.ToLower(url)
	if strings.HasPrefix(lowered, "https://") || strings.HasPrefix(lowered, "http://") {
		getter := s.httpGet
		if getter == nil {
			getter = downloadHTTP
		}
		data, ctype, err := getter(ctx, url)
		if err != nil {
			return nil, "", "", err
		}
		if len(data) > MaxMirrorBytes {
			return nil, "", "", &ErrUnresolvable{Kind: "too_large"}
		}
		ext := ExtFor(data, ctype, "")
		if ext == "" {
			return nil, "", "", &ErrUnresolvable{Kind: "unknown_type"}
		}
		if ctype == "" {
			ctype = ContentTypeForExt(ext)
		}
		return data, ctype, ext, nil
	}
	return nil, "", "", &ErrUnresolvable{Kind: "unresolvable"}
}

// markFailed 复刻 _mark_failed：计数 +1；达上限进 dead，否则 failed +
// 下次时间。
func (s *PgStore) markFailed(ctx context.Context, row Row, kind string) error {
	attempts := row.Attempts + 1
	if attempts >= s.retryMax {
		_, err := s.pool.Exec(ctx, `
			UPDATE emby_cover_mirrors
			SET attempts = $2, last_error_kind = $3, status = 'dead',
			    next_attempt_at = NULL, updated_at = NOW()
			WHERE source_hash = $1`, row.SourceHash, attempts, kind)
		return err
	}
	next := time.Now().Add(time.Duration(BackoffSec(attempts)) * time.Second)
	_, err := s.pool.Exec(ctx, `
		UPDATE emby_cover_mirrors
		SET attempts = $2, last_error_kind = $3, status = 'failed',
		    next_attempt_at = $4, updated_at = NOW()
		WHERE source_hash = $1`, row.SourceHash, attempts, kind, next)
	return err
}

func (s *PgStore) ClaimDueRows(ctx context.Context, limit int) ([]Row, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT source_hash, source_url, source, backend, status, mirror_rel,
		       content_type, local_path_hint, attempts, last_error_kind,
		       next_attempt_at, created_at
		FROM emby_cover_mirrors
		WHERE status = 'pending'
		   OR (status = 'failed' AND next_attempt_at IS NOT NULL
		       AND next_attempt_at <= NOW())
		ORDER BY created_at ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []Row
	for rows.Next() {
		var r Row
		// created_at 可空（审计二轮 R1）：指针中转扫，NULL 落
		// 零值，不许一行坏数据让整批认领失败。
		var createdAt *time.Time
		if err := rows.Scan(&r.SourceHash, &r.SourceURL, &r.Source, &r.Backend,
			&r.Status, &r.MirrorRel, &r.ContentType, &r.LocalPathHint,
			&r.Attempts, &r.LastErrorKind, &r.NextAttemptAt, &createdAt); err != nil {
			return nil, err
		}
		if createdAt != nil {
			r.CreatedAt = *createdAt
		}
		candidates = append(candidates, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var claimed []Row
	for _, cand := range candidates {
		tag, err := s.pool.Exec(ctx, `
			UPDATE emby_cover_mirrors SET status = 'running', updated_at = NOW()
			WHERE source_hash = $1 AND status = $2`, cand.SourceHash, cand.Status)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 1 {
			claimed = append(claimed, cand)
		}
	}
	return claimed, nil
}

func (s *PgStore) ProcessRow(ctx context.Context, row Row) (string, error) {
	// 行在认领后被删 → skipped（与 Python 并发路径同口径）。
	var exists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM emby_cover_mirrors WHERE source_hash = $1)`,
		row.SourceHash).Scan(&exists); err != nil {
		return "", err
	}
	if !exists {
		return "skipped", nil
	}
	data, ctype, ext, err := s.resolveSourceBytes(ctx, row)
	if err != nil {
		var unres *ErrUnresolvable
		kind := "error"
		if errors.As(err, &unres) {
			kind = unres.Kind
		}
		if merr := s.markFailed(ctx, row, kind); merr != nil {
			return "", merr
		}
		return "failed", nil
	}
	rel := row.SourceHash + ext
	target := filepath.Join(s.mirrorDir(), rel)
	if err := os.MkdirAll(s.mirrorDir(), 0o755); err != nil {
		if merr := s.markFailed(ctx, row, "write_error"); merr != nil {
			return "", merr
		}
		return "failed", nil
	}
	tmp := fmt.Sprintf("%s.%d.downloading", target, os.Getpid())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		if merr := s.markFailed(ctx, row, "write_error"); merr != nil {
			return "", merr
		}
		return "failed", nil
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		if merr := s.markFailed(ctx, row, "write_error"); merr != nil {
			return "", merr
		}
		return "failed", nil
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		if merr := s.markFailed(ctx, row, "write_error"); merr != nil {
			return "", merr
		}
		return "failed", nil
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		if merr := s.markFailed(ctx, row, "write_error"); merr != nil {
			return "", merr
		}
		return "failed", nil
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		if merr := s.markFailed(ctx, row, "write_error"); merr != nil {
			return "", merr
		}
		return "failed", nil
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE emby_cover_mirrors
		SET status = 'success', mirror_rel = $2, content_type = $3,
		    attempts = 0, next_attempt_at = NULL, last_error_kind = NULL,
		    updated_at = NOW()
		WHERE source_hash = $1`, row.SourceHash, rel, ctype)
	if err != nil {
		return "", err
	}
	return "success", nil
}
