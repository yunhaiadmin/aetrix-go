package proto

// S7 · Drive 侧助手：usercontent 地址、鉴权头、挂载步行定位、
// 存在性校验（_ensure_drive_file_playable 全套缓存/重试口径）。
// 对齐 drive_auth.py / mount_drive.py / api.py 5486-6260。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/mountx"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
	"github.com/yunhaiadmin/aetrix-go/internal/relay"
)

// ---- 静态令牌源（与 cmd/relay 同口径：env AETRIX_GO_DRIVE_TOKEN） --------
// SA 池令牌源（drive_changes 等价物）属第 6 步业务核心范围；本片先以
// env 静态源占位：无令牌时 Token 回 ("", nil)，与 Python 空 SA 池时
// get_token_for_drive 回 None 的终态逐点对应（各调用点按空令牌分支
// 报各自的确定文案）。

type s7StaticTokenSource struct{ token string }

func (t *s7StaticTokenSource) Token(driveID string, rotate bool) (string, error) {
	return t.token, nil
}
func (t *s7StaticTokenSource) EmailForToken(token string) string            { return "" }
func (t *s7StaticTokenSource) NoteUnauthorized(relayURL, token string)      {}
func (t *s7StaticTokenSource) NoteCooldown(token, email string, status int) {}

// s7Tokens 返回 Server 的 Drive 令牌源（initS7Fields 注入静态源；
// 测试可替换）。
func (s *Server) s7Tokens() relay.TokenSource { return s.s7.tokens }

// getTokenForDrive 对齐 drive_changes.get_token_for_drive 的播放侧口径：
// 回 (token, authFailed)。authFailed=true 对应 Python 抛 DriveAuthError。
func (s *Server) getTokenForDrive(ctx context.Context, driveID string) (string, bool) {
	ts := s.s7Tokens()
	if ts == nil {
		return "", false
	}
	tok, err := ts.Token(driveID, false)
	if err != nil {
		return "", true
	}
	return tok, false
}

// ---- usercontent 地址（drive_auth） -----------------------------------------

func driveUsercontentDownloadURL(fileID string) string {
	if fileID == "" {
		return ""
	}
	return "https://drive.usercontent.google.com/download?id=" + fileID +
		"&export=download&confirm=t"
}

// usercontentFileID 从 usercontent 地址解析 id 参数（strm 目标识别用）。
func usercontentFileID(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("id"))
}

var driveHosts = map[string]bool{
	"drive.google.com": true, "drive.usercontent.google.com": true,
	"docs.google.com": true, "www.googleapis.com": true,
}

func isDriveURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return driveHosts[strings.ToLower(u.Hostname())]
}

// driveAuthHeaders 对齐 drive_auth.drive_auth_headers：Drive 域名且
// 拿得到 SA bearer 时回 Authorization，否则空表。affinityKey 语义在
// Go 令牌源里退化为全局源（SA 池源属第 6 步），此处只按 file_id 取源。
func (s *Server) driveAuthHeaders(ctx context.Context, rawURL, affinityKey string) map[string]string {
	if !isDriveURL(rawURL) {
		return map[string]string{}
	}
	key := affinityKey
	if key == "" {
		key = usercontentFileID(rawURL)
	}
	tok, failed := s.getTokenForDrive(ctx, key)
	if failed || tok == "" {
		return map[string]string{}
	}
	return map[string]string{"Authorization": "Bearer " + tok}
}

// ---- Drive 挂载步行定位（mount_drive._find_file 等价） -----------------------

func driveQueryEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return s
}

type driveListResult struct {
	Files []struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		MimeType string `json:"mimeType"`
	} `json:"files"`
	NextPageToken string `json:"nextPageToken"`
}

func (s *Server) driveListFiles(ctx context.Context, token, q string) (*driveListResult, error) {
	u := "https://www.googleapis.com/drive/v3/files?q=" + url.QueryEscape(q) +
		"&supportsAllDrives=true&includeItemsFromAllDrives=true" +
		"&fields=" + url.QueryEscape("files(id,name,mimeType),nextPageToken") +
		"&pageSize=100"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return nil, &mountError{Msg: fmt.Sprintf("列举 Drive 目录失败: HTTP %d", resp.StatusCode)}
	}
	var out driveListResult
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, &mountError{Msg: fmt.Sprintf("列举 Drive 目录失败: %v", err)}
	}
	return &out, nil
}

// driveLocateFileID 对齐 DriveMount._locate：从 root 逐级按名步行，
// 命中回 file id。凭据失败 → MountAuthError 定式文案。
func (s *Server) driveLocateFileID(ctx context.Context, p *driveProvider, rel string) (string, error) {
	token, failed := s.getTokenForDrive(ctx, p.driveID)
	if failed || token == "" {
		return "", &mountAuthError{Msg: "无可用 Drive 凭据：服务账号池为空，或个人盘授权已失效"}
	}
	parts := strings.FieldsFunc(strings.Trim(rel, "/"), func(r rune) bool { return r == '/' })
	if len(parts) == 0 {
		return "", &mountError{Msg: "Google 云盘上找不到文件: " + rel}
	}
	parent := p.rootID
	for _, seg := range parts[:len(parts)-1] {
		q := fmt.Sprintf("name = '%s' and '%s' in parents and mimeType = 'application/vnd.google-apps.folder' and trashed = false",
			driveQueryEscape(seg), driveQueryEscape(parent))
		res, err := s.driveListFiles(ctx, token, q)
		if err != nil {
			return "", err
		}
		if len(res.Files) == 0 {
			return "", &mountError{Msg: "Google 云盘上找不到文件: " + rel}
		}
		parent = res.Files[0].ID
	}
	name := parts[len(parts)-1]
	q := fmt.Sprintf("name = '%s' and '%s' in parents and trashed = false",
		driveQueryEscape(name), driveQueryEscape(parent))
	res, err := s.driveListFiles(ctx, token, q)
	if err != nil {
		return "", err
	}
	for _, f := range res.Files {
		if f.MimeType != mountx.DriveFolderMIME {
			if f.ID == "" {
				return "", &mountError{Msg: "该文件没有 Drive id，无法解析: " + rel}
			}
			return f.ID, nil
		}
	}
	return "", &mountError{Msg: "Google 云盘上找不到文件: " + rel}
}

// ---- 存在性校验（api.py 5486-6260） ------------------------------------------

const (
	existsInvalPrefix  = "aetrix:drive_exists:inv:"
	existsOKPrefix     = "aetrix:drive_exists:ok:"
	existsRetryPrefix  = "aetrix:drive_exists:retry:"
	existsForcedPrefix = "aetrix:drive_exists:forced:"
)

type existsKey struct{ driveID, fileID string }

type s7ExistsState struct {
	mu     sync.Mutex
	cache  map[existsKey]time.Time // 正缓存（monotonic 到期）
	retry  map[string]time.Time    // (identity\x1ffile\x1ftoken) → 首次时刻
	forced map[string]time.Time    // fileID → 上次强制复验时刻
	neg    map[existsKey]existsNegEntry
}

// existsNegEntry 是存在性探测的负缓存行：保存上次探测错误与
// 到期时刻，期内同键直接回同一错误、不再打 files.get。
type existsNegEntry struct {
	err     error
	expires time.Time
}

// 负缓存时长：gone（404，确定性不存在）60 秒——文件恢复/补
// 共享后最多 60 秒自动恢复，forceRecheck 可立即绕过；
// unavailable（401/5xx/网络/无凭据，瞬时）10 秒——只挡故障
// 期间的重试风暴，不把一次抖动写成长时间误判。
const (
	existsGoneNegTTL        = 60 * time.Second
	existsUnavailableNegTTL = 10 * time.Second
)

func newS7ExistsState() *s7ExistsState {
	return &s7ExistsState{
		cache:  map[existsKey]time.Time{},
		retry:  map[string]time.Time{},
		forced: map[string]time.Time{},
		neg:    map[existsKey]existsNegEntry{},
	}
}

// existsNegHit 读负缓存：命中且未过期回保存的错误。
func (s *Server) existsNegHit(driveID, fileID string) (error, bool) {
	st := s.s7.exists
	st.mu.Lock()
	defer st.mu.Unlock()
	row, ok := st.neg[existsKey{driveID, fileID}]
	if !ok {
		return nil, false
	}
	if !row.expires.After(time.Now()) {
		delete(st.neg, existsKey{driveID, fileID})
		return nil, false
	}
	return row.err, true
}

// existsNegPut 写负缓存（有界：满时先清过期行，仍满则整表重置，
// 与正缓存同口径）。
func (s *Server) existsNegPut(driveID, fileID string, err error) {
	ttl := existsUnavailableNegTTL
	if _, gone := err.(*driveFileGone); gone {
		ttl = existsGoneNegTTL
	}
	st := s.s7.exists
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.neg == nil {
		st.neg = map[existsKey]existsNegEntry{}
	}
	if len(st.neg) >= 10000 {
		now := time.Now()
		for k, row := range st.neg {
			if !row.expires.After(now) {
				delete(st.neg, k)
			}
		}
		if len(st.neg) >= 10000 {
			st.neg = map[existsKey]existsNegEntry{}
		}
	}
	st.neg[existsKey{driveID, fileID}] = existsNegEntry{
		err: err, expires: time.Now().Add(ttl)}
}

// existsNegDrop 清负缓存行（探测成功时调用）。
func (s *Server) existsNegDrop(driveID, fileID string) {
	st := s.s7.exists
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.neg, existsKey{driveID, fileID})
}

func driveExistsCacheTTL() int {
	return envx.Int(os.Getenv("DRIVE_EXISTS_CACHE_TTL_SEC"), 600, 0, 86400)
}

func driveExistsRetryWindow() int {
	return envx.Int(os.Getenv("DRIVE_EXISTS_RETRY_WINDOW_SEC"), 15, 0, 600)
}

func (s *Server) existsTombstone(ctx context.Context, fileID string) bool {
	if s.s5Redis == nil {
		return false
	}
	ok, err := s.s5Redis.Exists(ctx, existsInvalPrefix+fileID)
	return err == nil && ok
}

func (s *Server) existsOKRedis(ctx context.Context, fileID string) bool {
	if s.s5Redis == nil {
		return false
	}
	v, ok, err := s.s5Redis.Get(ctx, existsOKPrefix+fileID)
	return err == nil && ok && v != ""
}

func (s *Server) publishExistsOK(ctx context.Context, fileID string) {
	if s.s5Redis == nil {
		return
	}
	_ = s.s5Redis.SetEX(ctx, existsOKPrefix+fileID, "1", driveExistsCacheTTL())
	_, _ = s.s5Redis.Del(ctx, existsInvalPrefix+fileID)
}

func (s *Server) publishExistsTombstone(ctx context.Context, fileID string) {
	if s.s5Redis == nil {
		return
	}
	_ = s.s5Redis.SetEX(ctx, existsInvalPrefix+fileID, "1", 600)
}

func (s *Server) existsCachePut(driveID, fileID string) {
	ttl := driveExistsCacheTTL()
	if ttl <= 0 {
		return
	}
	st := s.s7.exists
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.cache) >= 10000 {
		now := time.Now()
		for k, exp := range st.cache {
			if !exp.After(now) {
				delete(st.cache, k)
			}
		}
		if len(st.cache) >= 10000 {
			st.cache = map[existsKey]time.Time{}
		}
	}
	st.cache[existsKey{driveID, fileID}] = time.Now().Add(time.Duration(ttl) * time.Second)
}

func (s *Server) dropLocalExists(driveID, fileID string) {
	st := s.s7.exists
	st.mu.Lock()
	defer st.mu.Unlock()
	if driveID != "" {
		delete(st.cache, existsKey{driveID, fileID})
		return
	}
	for k := range st.cache {
		if k.fileID == fileID {
			delete(st.cache, k)
		}
	}
}

// invalidateDriveExistsCache 对齐 invalidate_drive_exists_cache。
func (s *Server) invalidateDriveExistsCache(ctx context.Context, driveID, fileID string) {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return
	}
	s.dropLocalExists(strings.TrimSpace(driveID), fileID)
	s.existsNegDrop(strings.TrimSpace(driveID), fileID)
	s.publishExistsTombstone(ctx, fileID)
}

func (s *Server) existsCacheHit(ctx context.Context, driveID, fileID string) bool {
	if driveExistsCacheTTL() <= 0 {
		return false
	}
	st := s.s7.exists
	st.mu.Lock()
	exp, ok := st.cache[existsKey{driveID, fileID}]
	localLive := ok && exp.After(time.Now())
	if ok && !localLive {
		delete(st.cache, existsKey{driveID, fileID})
	}
	st.mu.Unlock()
	if !localLive {
		if s.existsOKRedis(ctx, fileID) && !s.existsTombstone(ctx, fileID) {
			s.existsCachePut(driveID, fileID)
			return true
		}
		return false
	}
	if s.existsTombstone(ctx, fileID) {
		s.dropLocalExists(driveID, fileID)
		return false
	}
	if s.existsOKRedis(ctx, fileID) {
		s.existsCachePut(driveID, fileID)
	}
	return true
}

// rangeStartToken 对齐 _range_start_token；repr 用于 Redis 键哈希。
type rangeToken struct {
	kind string // absent | start | suffix | raw
	n    int64
	raw  string
}

func (t rangeToken) repr() string {
	switch t.kind {
	case "absent":
		return "('absent',)"
	case "start":
		return fmt.Sprintf("('start', %d)", t.n)
	case "suffix":
		return fmt.Sprintf("('suffix', %d)", t.n)
	default:
		return fmt.Sprintf("('raw', '%s')", t.raw)
	}
}

func parseRangeStartToken(header string, present bool) rangeToken {
	if !present {
		return rangeToken{kind: "absent"}
	}
	text := strings.TrimSpace(header)
	if text == "" {
		return rangeToken{kind: "absent"}
	}
	first := text
	if i := strings.Index(text, ","); i >= 0 {
		first = strings.TrimSpace(text[:i])
	}
	if !strings.HasPrefix(strings.ToLower(first), "bytes=") {
		return rangeToken{kind: "raw", raw: text}
	}
	spec := strings.TrimSpace(first[strings.Index(first, "=")+1:])
	if strings.HasPrefix(spec, "-") {
		num := strings.TrimSpace(spec[1:])
		if n, err := strconv.ParseInt(num, 10, 64); err == nil && isAllDigits(num) {
			return rangeToken{kind: "suffix", n: n}
		}
		return rangeToken{kind: "raw", raw: text}
	}
	start := spec
	if i := strings.Index(spec, "-"); i >= 0 {
		start = strings.TrimSpace(spec[:i])
	}
	if n, err := strconv.ParseInt(start, 10, 64); err == nil && isAllDigits(start) {
		return rangeToken{kind: "start", n: n}
	}
	return rangeToken{kind: "raw", raw: text}
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// streamClientIdentity 对齐 _stream_client_identity（stream_limits 与
// exists 重试共用）：设备 → 会话 → 用户 → anon。
func streamClientIdentity(r *http.Request, user *readapi.User) string {
	device := ""
	if auth := readapi.ParseEmbyAuthorizationPy(r.Header.Get("X-Emby-Authorization")); auth != nil {
		device = auth["DeviceId"]
	}
	if device == "" {
		device = r.Header.Get("X-Emby-Device-Id")
	}
	if device == "" {
		device = r.Header.Get("X-Device-Id")
	}
	q := r.URL.Query()
	if device == "" {
		device = q.Get("DeviceId")
	}
	device = strings.TrimSpace(device)
	if device != "" {
		return "dev:" + truncRunes(device, 100)
	}
	if sess := strings.TrimSpace(q.Get("PlaySessionId")); sess != "" {
		return "ses:" + truncRunes(sess, 64)
	}
	if user != nil {
		return fmt.Sprintf("user:%d", user.ID)
	}
	return "anon"
}

func openingBurst(tok rangeToken, age time.Duration) bool {
	return tok.kind == "start" && tok.n == 0 && age >= 0 &&
		age < 300*time.Millisecond
}

// driveExistsRapidRetry 对齐 drive_exists_rapid_retry。
func (s *Server) driveExistsRapidRetry(ctx context.Context, r *http.Request, user *readapi.User, fileID string) bool {
	fileID = strings.TrimSpace(fileID)
	window := driveExistsRetryWindow()
	if window <= 0 || fileID == "" {
		return false
	}
	_, present := r.Header["Range"]
	tok := parseRangeStartToken(r.Header.Get("Range"), present)
	identity := streamClientIdentity(r, user)
	localKey := identity + "\x1f" + fileID + "\x1f" + tok.repr()
	now := time.Now()
	st := s.s7.exists
	st.mu.Lock()
	prev, hasPrev := st.retry[localKey]
	localHit := false
	if hasPrev && openingBurst(tok, now.Sub(prev)) {
		// 连发：保持第一次的时间戳。
	} else {
		st.retry[localKey] = now
		if len(st.retry) > 10000 {
			cutoff := now.Add(-time.Duration(window) * time.Second)
			for k, ts := range st.retry {
				if ts.Before(cutoff) {
					delete(st.retry, k)
				}
			}
			if len(st.retry) > 10000 {
				st.retry = map[string]time.Time{}
				st.retry[localKey] = now
			}
		}
		if hasPrev {
			age := now.Sub(prev)
			if age >= 0 && age <= time.Duration(window)*time.Second {
				localHit = true
			}
		}
	}
	st.mu.Unlock()
	hit := localHit || s.retrySeenRedis(ctx, identity, fileID, tok, window)
	if hit && !s.forceRecheckAllowed(ctx, fileID) {
		return false
	}
	return hit
}

func (s *Server) retrySeenRedis(ctx context.Context, identity, fileID string, tok rangeToken, window int) bool {
	if s.s5Redis == nil {
		return false
	}
	raw := identity + "\x1f" + fileID + "\x1f" + tok.repr()
	sum := sha256.Sum256([]byte(raw))
	key := existsRetryPrefix + hex.EncodeToString(sum[:])[:32]
	now := time.Now()
	created, err := s.s5Redis.SetNXEx(ctx, key,
		strconv.FormatFloat(float64(now.UnixNano())/1e9, 'f', 6, 64), window)
	if err != nil || created {
		return false
	}
	v, vok, err := s.s5Redis.Get(ctx, key)
	if err != nil || !vok || v == "" {
		return false
	}
	ts, perr := strconv.ParseFloat(v, 64)
	if perr == nil {
		age := time.Duration((float64(now.UnixNano())/1e9 - ts) * float64(time.Second))
		if openingBurst(tok, age) {
			return false
		}
	}
	_ = s.s5Redis.ExpireKey(ctx, key, window)
	return true
}

// forceRecheckAllowed 对齐 _force_recheck_allowed。
func (s *Server) forceRecheckAllowed(ctx context.Context, fileID string) bool {
	interval := envx.Int(os.Getenv("DRIVE_EXISTS_FORCE_MIN_INTERVAL_SEC"), 60, 0, 3600)
	if interval <= 0 {
		return true
	}
	now := time.Now()
	st := s.s7.exists
	st.mu.Lock()
	prev, ok := st.forced[fileID]
	if ok && now.Sub(prev) >= 0 && now.Sub(prev) < time.Duration(interval)*time.Second {
		st.mu.Unlock()
		return false
	}
	st.forced[fileID] = now
	if len(st.forced) > 10000 {
		cutoff := now.Add(-time.Duration(interval) * time.Second)
		for k, ts := range st.forced {
			if ts.Before(cutoff) {
				delete(st.forced, k)
			}
		}
	}
	st.mu.Unlock()
	if s.s5Redis == nil {
		return true
	}
	created, err := s.s5Redis.SetNXEx(ctx, existsForcedPrefix+fileID, "1", interval)
	if err != nil {
		return true
	}
	return created
}

type driveFileGone struct{ msg string }
type driveFileUnavailable struct{ msg string }

func (e *driveFileGone) Error() string        { return e.msg }
func (e *driveFileUnavailable) Error() string { return e.msg }

// driveFileExistsSync 对齐 _drive_file_exists_sync（同步执行，调用方
// 保证不在 DB 临界区内长等：Go 无 run_db 线程池约束，直接调用）。
func (s *Server) driveFileExistsSync(ctx context.Context, driveID, fileID string, forceRecheck bool) error {
	return s.driveFileExistsSyncWith(ctx, driveID, fileID, forceRecheck,
		func(ctx context.Context) error {
			return s.driveFileExistsRemote(ctx, driveID, fileID)
		})
}

// existsRemoteTimeout 是合并执行者探测的总上限：files.get 本体
// 客户端 3 秒，余量留给令牌获取；防执行者断开剥离取消后同键
// 等待者无限挂住。
const existsRemoteTimeout = 15 * time.Second

// driveFileExistsSyncWith 是 driveFileExistsSync 的合并本体：
// 正缓存命中直接放行；负缓存命中直接回上次错误（gone 60 秒 /
// unavailable 10 秒）；冷探测同键 singleflight 合并只打一次
// remote，等待者共享同一结论。forceRecheck 绕过正/负缓存且
// 合并键带 force 标记——强制复验不吃普通探测的负缓存结论，
// 代价是 force 与普通并发时最多各打一次。remote 为注入缝，
// 生产传 driveFileExistsRemote。
func (s *Server) driveFileExistsSyncWith(ctx context.Context, driveID, fileID string,
	forceRecheck bool, remote func(ctx context.Context) error) error {
	if !forceRecheck {
		if s.existsCacheHit(ctx, driveID, fileID) {
			return nil
		}
		if err, hit := s.existsNegHit(driveID, fileID); hit {
			return err
		}
	}
	sfKey := driveID + "\x1f" + fileID
	if forceRecheck {
		sfKey += "\x1fforce"
	}
	_, err, _ := s.existsSF.Do(sfKey, func() (any, error) {
		if !forceRecheck {
			// 双重检查：等合并期间上一轮可能已写正/负缓存。
			if s.existsCacheHit(ctx, driveID, fileID) {
				return nil, nil
			}
			if negErr, hit := s.existsNegHit(driveID, fileID); hit {
				return nil, negErr
			}
		}
		runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), existsRemoteTimeout)
		defer cancel()
		if err := remote(runCtx); err != nil {
			if _, gone := err.(*driveFileGone); gone {
				s.invalidateDriveExistsCache(runCtx, driveID, fileID)
			}
			s.existsNegPut(driveID, fileID, err)
			return nil, err
		}
		s.existsNegDrop(driveID, fileID)
		return nil, nil
	})
	return err
}

func (s *Server) driveFileExistsRemote(ctx context.Context, driveID, fileID string) error {
	token, failed := s.getTokenForDrive(ctx, driveID)
	if failed {
		return &driveFileUnavailable{msg: "Drive 凭据失效"}
	}
	if token == "" {
		return &driveFileUnavailable{msg: "无可用 Drive 凭据"}
	}
	u := "https://www.googleapis.com/drive/v3/files/" + url.PathEscape(fileID) +
		"?supportsAllDrives=true&fields=id"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return &driveFileUnavailable{msg: fmt.Sprintf("files.get 调用失败：%v", err)}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return &driveFileUnavailable{msg: fmt.Sprintf("files.get 调用失败：%v", err)}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode == 404:
		return &driveFileGone{msg: "Drive 文件已不存在：" + fileID}
	case resp.StatusCode == 401:
		if ts := s.s7Tokens(); ts != nil {
			ts.NoteUnauthorized(u, token)
		}
		return &driveFileUnavailable{msg: "Drive 凭据失效（401）"}
	case resp.StatusCode != 200:
		return &driveFileUnavailable{msg: fmt.Sprintf("files.get 返回 %d", resp.StatusCode)}
	}
	s.existsCachePut(driveID, fileID)
	s.publishExistsOK(ctx, fileID)
	return nil
}

// ensureDriveFilePlayable 对齐 _ensure_drive_file_playable：
// 回 (true, nil) 走快路 302；(false, nil) 回落原路径；(false, ge) 抛错。
func (s *Server) ensureDriveFilePlayable(ctx context.Context, it *readapi.Item, fileID string, forceRecheck bool) (bool, *gateError) {
	driveID := s.driveMountIDForItem(ctx, s5ItemOf(it))
	if driveID == "" {
		return false, nil
	}
	err := s.driveFileExistsSync(ctx, driveID, fileID, forceRecheck)
	if err != nil {
		if gone, ok := err.(*driveFileGone); ok {
			return false, &gateError{Status: 404, Detail: "媒体来源不可用：" + gone.msg}
		}
		if un, ok := err.(*driveFileUnavailable); ok {
			return false, &gateError{Status: 503, Detail: "媒体来源暂不可用：" + un.msg}
		}
		return false, &gateError{Status: 503, Detail: "媒体来源暂不可用：" + err.Error()}
	}
	return true, nil
}
