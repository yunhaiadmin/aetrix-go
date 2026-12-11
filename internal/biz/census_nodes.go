package biz

// census_nodes.go — 普查补迁 A3：stream_nodes.py 的 4 条管理端点与
// node_auth.py 的节点签名校验移植。
//
// 口径注记：
//   - GET /api/admin/stream-nodes 的 healthy：健康状态由 nodehealth
//     工人（node_health.py 移植）每 30 秒探活后发布到 Redis
//     （workers.StreamNodeHealthKey），本端点读真状态过滤；键缺失/
//     节点无记录按 Python is_healthy 口径默认健康。
//   - register/unregister 在 Python 里 set_nodes 先 commit、审计再 commit；
//     Go 侧合并为单事务（config 写入＋审计同事务），不可观察级差异。
//   - bundle 的 secret_key 取 biz 的 SECRET_KEY 原文（security.SECRET_KEY
//     的等价物）；该端点只认签名头，口径与 Python 一致。

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// ---- node_auth 移植 ----

func (s *Server) nodeSharedSecret() string {
	if v := strings.TrimSpace(os.Getenv("NODE_SHARED_SECRET")); v != "" {
		return v
	}
	root := s.secretTrimmed()
	if root == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(root))
	mac.Write([]byte("aetrix-node-auth"))
	return hex.EncodeToString(mac.Sum(nil))
}

func nodeSignMaxSkew() int64 {
	return envx.Int64FloatFallback(os.Getenv("NODE_AUTH_MAX_SKEW"), 300)
}

func nodeSign(secret, ts, nonce, method, path string) string {
	if path == "" {
		path = "/"
	}
	canonical := fmt.Sprintf("%s\n%s\n%s\n%s", ts, nonce, strings.ToUpper(method), path)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

var (
	nodeNonceMu  sync.Mutex
	nodeNonces   = map[string]float64{}
	nodeNonceMax = 20000
)

// rememberNodeNonce 对齐 node_auth._remember_nonce（Redis 优先、进程内回退）。
func (s *Server) rememberNodeNonce(nonce string, now float64) bool {
	skew := nodeSignMaxSkew()
	if rc := svcRedis(); rc != nil {
		res, err := rc.do("SET", "node_auth:nonce:"+nonce, "1", "NX", "EX", strconv.FormatInt(skew*2, 10))
		if err == nil {
			return res != nil
		}
	}
	nodeNonceMu.Lock()
	defer nodeNonceMu.Unlock()
	if len(nodeNonces) > nodeNonceMax {
		cutoff := now - float64(skew*2)
		for k, v := range nodeNonces {
			if v < cutoff {
				delete(nodeNonces, k)
			}
		}
	}
	if _, seen := nodeNonces[nonce]; seen {
		return false
	}
	nodeNonces[nonce] = now
	return true
}

// verifyNodeSigned 对齐 node_auth.verify_signed_headers（只认签名头）。
func (s *Server) verifyNodeSigned(r *http.Request) bool {
	expected := s.nodeSharedSecret()
	if expected == "" {
		return false
	}
	sign := strings.TrimSpace(r.Header.Get("X-Panel-Sign"))
	ts := strings.TrimSpace(r.Header.Get("X-Panel-Ts"))
	nonce := strings.TrimSpace(r.Header.Get("X-Panel-Nonce"))
	if sign == "" || ts == "" || nonce == "" || len(nonce) > 128 {
		return false
	}
	tsVal, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	now := time.Now()
	if diff := now.Unix() - tsVal; diff > nodeSignMaxSkew() || diff < -nodeSignMaxSkew() {
		return false
	}
	good := nodeSign(expected, ts, nonce, r.Method, r.URL.Path)
	if !hmac.Equal([]byte(good), []byte(sign)) {
		return false
	}
	return s.rememberNodeNonce(nonce, float64(now.UnixNano())/1e9)
}

// verifyNodeHeaders 对齐 node_auth.verify_headers（签名头或静态节点密钥）。
func (s *Server) verifyNodeHeaders(r *http.Request) bool {
	expected := s.nodeSharedSecret()
	if expected == "" {
		return false
	}
	if sign := strings.TrimSpace(r.Header.Get("X-Panel-Sign")); sign != "" {
		ts := strings.TrimSpace(r.Header.Get("X-Panel-Ts"))
		nonce := strings.TrimSpace(r.Header.Get("X-Panel-Nonce"))
		if ts == "" || nonce == "" || len(nonce) > 128 {
			return false
		}
		tsVal, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			return false
		}
		now := time.Now()
		if diff := now.Unix() - tsVal; diff > nodeSignMaxSkew() || diff < -nodeSignMaxSkew() {
			return false
		}
		good := nodeSign(expected, ts, nonce, r.Method, r.URL.Path)
		if !hmac.Equal([]byte(good), []byte(sign)) {
			return false
		}
		return s.rememberNodeNonce(nonce, float64(now.UnixNano())/1e9)
	}
	provided := strings.TrimSpace(r.Header.Get("X-Panel-Key"))
	return provided != "" && hmac.Equal([]byte(expected), []byte(provided))
}

// requirePanelKey 对齐 mount_health.require_panel_key。
func (s *Server) requirePanelKey(w http.ResponseWriter, r *http.Request) bool {
	if !s.verifyNodeHeaders(r) {
		writeDetail(w, http.StatusUnauthorized,
			"缺少或错误的节点签名 / X-Panel-Key（应为节点密钥 NODE_SHARED_SECRET，不再接受 SECRET_KEY 原文）")
		return false
	}
	return true
}

// ---- stream_nodes 数据（node_health 的 stream_nodes 键） ----

const streamNodesKey = "stream_nodes"

// rawStreamNodes 对齐 stream_nodes._raw_nodes（无默认兜底）。
func (s *Server) rawStreamNodes(ctx context.Context) []any {
	var raw *string
	err := s.pool.QueryRow(ctx, `SELECT value FROM system_configs WHERE key = $1`, streamNodesKey).Scan(&raw)
	if err != nil || raw == nil || *raw == "" {
		return []any{}
	}
	v, jerr := ParsePyJSON([]byte(*raw))
	if jerr != nil {
		return []any{}
	}
	if arr, ok := v.([]any); ok {
		return arr
	}
	return []any{}
}

// getStreamNodes 对齐 node_health.get_nodes（空配置回默认本机节点）。
func (s *Server) getStreamNodes(ctx context.Context) []any {
	nodes := s.rawStreamNodes(ctx)
	if len(nodes) > 0 {
		return nodes
	}
	// _raw_nodes 对坏 JSON 也回 []，get_nodes 同样回默认——但 get_nodes 还
	// 要求 list 非空；raw 为空即默认。
	return []any{NewPyObj(
		KV("url", "http://127.0.0.1:8000"),
		KV("weight", pyIntOf(100)),
		KV("name", "本机"),
	)}
}

func (s *Server) setStreamNodes(ctx context.Context, q webauth.Querier, nodes []any) error {
	value := dumpPyJSON(nodes)
	_, err := q.Exec(ctx,
		`INSERT INTO system_configs (key, value, description) VALUES ($1, $2, $3)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		streamNodesKey, value, "流媒体节点列表（多节点负载均衡预留）")
	return err
}

// isPublicNodeURL 对齐 stream_nodes._is_public_node_url。
func isPublicNodeURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsLoopback() && !ip.IsPrivate() && !isReservedIP(ip)
	}
	return host != "localhost"
}

// isReservedIP 近似 Python ipaddress 的 is_reserved。
func isReservedIP(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		// 240.0.0.0/4 与 0.0.0.0/8 等在 Python 里 is_reserved/is_private
		// 的细分与 Go 不完全一致；此处按 iana-ipv4-special-registry 的
		// reserved 主段判定（240/4）。
		return ip4[0] >= 240
	}
	// IPv6: ::/128 未指定、::1 已由 IsLoopback 覆盖；其余 reserved 段
	// 在节点 URL 场景几乎不出现，按非 reserved 处理。
	return ip.IsUnspecified()
}

// registerStreamNode 对齐 stream_nodes.register_node。
func registerStreamNode(nodes []any, urlRaw string, nameVal any, weightVal any) (*PyObj, []any, error) {
	nodeURL := strings.TrimRight(strings.TrimSpace(urlRaw), "/")
	if nodeURL == "" {
		return nil, nil, fmt.Errorf("节点 URL 不能为空")
	}
	u, err := url.Parse(nodeURL)
	if err != nil || (strings.ToLower(u.Scheme) != "http" && strings.ToLower(u.Scheme) != "https") {
		return nil, nil, fmt.Errorf("节点 URL 必须以 http:// 或 https:// 开头")
	}
	if !isPublicNodeURL(nodeURL) {
		return nil, nil, fmt.Errorf("节点 URL 必须是公网地址（不能是内网/回环）")
	}
	weight := int64(100)
	switch t := weightVal.(type) {
	case PyNum:
		if n, ok := pyNumberToInt64(t); ok {
			weight = n
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64); err == nil {
			weight = n
		}
	}
	if weight < 1 {
		weight = 1
	}
	name := nodeURL
	if pyTruthy(nameVal) {
		name = jsStr(nameVal)
	}
	node := NewPyObj(
		KV("url", nodeURL),
		KV("name", name),
		KV("weight", pyIntOf(weight)),
	)
	out := make([]any, 0, len(nodes)+1)
	replaced := false
	for _, n := range nodes {
		if obj, ok := n.(*PyObj); ok {
			if uv, has := obj.Get("url"); has {
				if strings.TrimRight(jsStr(uv), "/") == nodeURL && !replaced {
					out = append(out, node)
					replaced = true
					continue
				}
			}
		}
		out = append(out, n)
	}
	if !replaced {
		out = append(out, node)
	}
	return node, out, nil
}

// ---- 端点 ----

func (s *Server) hListStreamNodes(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if !s.requirePanelKey(w, r) {
		return
	}
	ctx := r.Context()
	health := s.streamNodeHealthMap(ctx)
	healthy := []any{}
	for _, n := range s.getStreamNodes(ctx) {
		obj, ok := n.(*PyObj)
		if !ok {
			// Python healthy_nodes 对非 dict 元素会 AttributeError → 500。
			s.writeCensusErr(w, fmt.Errorf("stream node entry is not a dict"))
			return
		}
		uv, _ := obj.Get("url")
		// 探活表里明确不健康的摘除；无记录默认健康（is_healthy）。
		if h, known := health[pyStrOfAny(uv)]; known && !h {
			continue
		}
		healthy = append(healthy, uv)
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("nodes", s.rawStreamNodes(ctx)),
		KV("healthy", healthy),
	))
}

// censusRedisMini 按 REDIS_URL（缺省 redis://localhost:6379/0，
// 与 database.redis_client 同口径）构造一次性 RedisMini；失败回
// nil（读方按各自降级口径处理）。census 状态面共用。
func censusRedisMini() *workers.RedisMini {
	raw := strings.TrimSpace(os.Getenv("REDIS_URL"))
	if raw == "" {
		raw = "redis://localhost:6379/0"
	}
	rm, err := workers.RedisFromURL(raw)
	if err != nil {
		return nil
	}
	return rm
}

// streamNodeHealthMap 读 nodehealth 工人发布的探活表（url →
// healthy）。键缺失/读失败/坏 JSON 回 nil＝无记录（全默认健康）。
func (s *Server) streamNodeHealthMap(ctx context.Context) map[string]bool {
	rm := censusRedisMini()
	if rm == nil {
		return nil
	}
	raw, ok, err := rm.Get(ctx, workers.StreamNodeHealthKey)
	if err != nil || !ok {
		return nil
	}
	var states map[string]struct {
		Healthy bool `json:"healthy"`
	}
	if err := json.Unmarshal([]byte(raw), &states); err != nil {
		return nil
	}
	out := make(map[string]bool, len(states))
	for url, st := range states {
		out[url] = st.Healthy
	}
	return out
}

func (s *Server) hRegisterStreamNode(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if !s.verifyNodeSigned(r) {
		writeDetail(w, http.StatusUnauthorized,
			"节点注册/注销只接受节点签名头（X-Panel-Ts/Nonce/Sign），不接受静态 X-Panel-Key；请用新版部署脚本")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	urlVal, _ := body.Get("url")
	nameVal, _ := body.Get("name")
	weightVal, hasWeight := body.Get("weight")
	if !hasWeight {
		weightVal = pyIntOf(100)
	}
	node, nodes, err := registerStreamNode(s.rawStreamNodes(ctx), jsStr(urlVal), nameVal, weightVal)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if err := s.setStreamNodes(ctx, tx, nodes); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	nodeURL, _ := node.Get("url")
	targetType := "stream_node"
	details := NewPyObj(
		KV("actor", "system"),
		KV("auth", "node_sign"),
		KV("url", nodeURL),
	)
	if err := s.core.Audit.Write(ctx, tx, nil, "stream_node_register", &targetType, nil, details, nil); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("ok", true),
		KV("node", node),
		KV("nodes", s.rawStreamNodes(ctx)),
	))
}

func (s *Server) hUnregisterStreamNode(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if !s.verifyNodeSigned(r) {
		writeDetail(w, http.StatusUnauthorized,
			"节点注册/注销只接受节点签名头（X-Panel-Ts/Nonce/Sign），不接受静态 X-Panel-Key；请用新版部署脚本")
		return
	}
	ctx := r.Context()
	rawURL := r.URL.Query().Get("url")
	target := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	nodes := s.rawStreamNodes(ctx)
	kept := []any{}
	for _, n := range nodes {
		if obj, ok := n.(*PyObj); ok {
			if uv, has := obj.Get("url"); has && strings.TrimRight(jsStr(uv), "/") == target {
				continue
			}
		}
		kept = append(kept, n)
	}
	removed := len(kept) != len(nodes)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if removed {
		if err := s.setStreamNodes(ctx, tx, kept); err != nil {
			s.writeCensusErr(w, err)
			return
		}
	}
	targetType := "stream_node"
	details := NewPyObj(
		KV("actor", "system"),
		KV("auth", "node_sign"),
		KV("url", rawURL),
		KV("removed", removed),
	)
	if err := s.core.Audit.Write(ctx, tx, nil, "stream_node_unregister", &targetType, nil, details, nil); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("ok", removed),
		KV("nodes", s.rawStreamNodes(ctx)),
	))
}

// parseBundleRemotes 对齐 stream_nodes._parse_remotes（按行扫 [段]）。
func parseBundleRemotes(confText string) []any {
	remotes := []any{}
	for _, line := range strings.Split(confText, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") && len(line) > 2 {
			remotes = append(remotes, line[1:len(line)-1])
		}
	}
	return remotes
}

func (s *Server) hStreamNodesBundle(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if !s.verifyNodeSigned(r) {
		writeDetail(w, http.StatusUnauthorized,
			"bundle 下发只接受节点签名头（X-Panel-Ts/Nonce/Sign），不接受静态 X-Panel-Key；请用新版部署脚本拉取")
		return
	}
	confPath := os.Getenv("MOUNT_RCLONE_CONF")
	if confPath == "" {
		confPath = "/config/rclone/rclone.conf"
	}
	confText := ""
	if data, err := os.ReadFile(confPath); err == nil {
		confText = string(data)
	}
	saDir := os.Getenv("RCLONE_SA_DIR")
	if saDir == "" {
		saDir = "/sa-accounts"
	}
	saFiles := NewPyObj()
	names := []string{}
	if entries, err := os.ReadDir(saDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				names = append(names, e.Name())
			}
		}
	}
	sort.Strings(names)
	if len(names) > 200 {
		names = names[:200]
	}
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(saDir, name))
		if err != nil {
			continue
		}
		saFiles.Set(name, string(data))
	}
	dbType := os.Getenv("DATABASE_TYPE")
	if dbType == "" {
		dbType = "postgresql"
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("secret_key", s.secretTrimmed()),
		KV("node_shared_secret", strings.TrimSpace(os.Getenv("NODE_SHARED_SECRET"))),
		KV("database_url", os.Getenv("DATABASE_URL")),
		KV("database_type", dbType),
		KV("rclone_conf", confText),
		KV("rclone_remotes", parseBundleRemotes(confText)),
		KV("sa_files", saFiles),
		KV("sa_count", pyIntOf(int64(len(saFiles.Keys)))),
	))
}
