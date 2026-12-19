package biz

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/watchtogether"
	"github.com/yunhaiadmin/aetrix-go/internal/wsproto"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是 websocket.py 的移植（G1）：/ws/{user_id} 长连端点、
// ConnectionManager（订阅 + 投递前新鲜度复验）、通知三端点。
// 一起看 hub 在 watchtogether.go。

const wsUnauthorizedCode = wsproto.StatusPolicyViolation // 1008

type wsConn struct {
	c   *wsproto.Conn
	wmu sync.Mutex
}

func (wc *wsConn) sendJSON(v any) error {
	b, err := marshalJSONValue(v)
	if err != nil {
		return err
	}
	wc.wmu.Lock()
	defer wc.wmu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return wc.c.Write(ctx, wsproto.MessageText, b)
}

// SendJSON 是 watchtogether.Conn 的导出契约实现（转调 sendJSON，
// 指针身份不变——hub 以连接为键）。
func (wc *wsConn) SendJSON(v any) error { return wc.sendJSON(v) }

// wtRedisAdapter 把 biz 的 redisClient 适配成 watchtogether.Redis。
type wtRedisAdapter struct{ c *redisClient }

func (a wtRedisAdapter) Do(args ...string) (any, error) { return a.c.do(args...) }

// wtRedisFromEnv 按进程 REDIS_ENABLED/REDIS_URL 配置构造房间存储客户端。
func wtRedisFromEnv() watchtogether.Redis {
	if c := redisFromEnv(); c != nil {
		return wtRedisAdapter{c: c}
	}
	return nil
}

func (wc *wsConn) close(code wsproto.StatusCode) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = wc.c.Close(code, "")
	_ = ctx
}

// wsAuthSnapshot 是建连时的 token 快照（jti 原值 + 当时的
// token_version），投递复验用。jti 非字符串时 jtiOther=true
// （Python 在 PG 比较处异常 → 复验 fail-closed stale）。
type wsAuthSnapshot struct {
	jti      *string
	jtiOther bool
	tv       int64
}

type connManager struct {
	mu           sync.Mutex
	conns        map[int64]map[*wsConn]struct{}
	userOrder    []int64
	userChannels map[int64]map[string]struct{}
	channelSubs  map[string]map[int64]struct{}
	auth         map[*wsConn]wsAuthSnapshot
}

func newConnManager() *connManager {
	return &connManager{
		conns:        map[int64]map[*wsConn]struct{}{},
		userChannels: map[int64]map[string]struct{}{},
		channelSubs:  map[string]map[int64]struct{}{},
		auth:         map[*wsConn]wsAuthSnapshot{},
	}
}

func (s *Server) wsManager() *connManager {
	s.wsOnce.Do(func() {
		s.wsMgr = newConnManager()
		s.wtHub = watchtogether.NewHub(watchtogether.Deps{
			Log:         s.log,
			Redis:       wtRedisFromEnv,
			AccessCheck: s.wtAccessCheck,
		})
	})
	return s.wsMgr
}

func (m *connManager) connect(wc *wsConn, userID int64, snap wsAuthSnapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	set := m.conns[userID]
	if set == nil {
		set = map[*wsConn]struct{}{}
		m.conns[userID] = set
		m.userOrder = append(m.userOrder, userID)
	}
	set[wc] = struct{}{}
	m.auth[wc] = snap
}

func (m *connManager) disconnect(wc *wsConn, userID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if set, ok := m.conns[userID]; ok {
		delete(set, wc)
		if len(set) == 0 {
			delete(m.conns, userID)
			for i, id := range m.userOrder {
				if id == userID {
					m.userOrder = append(m.userOrder[:i], m.userOrder[i+1:]...)
					break
				}
			}
			if chans, ok := m.userChannels[userID]; ok {
				for ch := range chans {
					if subs, ok := m.channelSubs[ch]; ok {
						delete(subs, userID)
					}
				}
				delete(m.userChannels, userID)
			}
		}
	}
	delete(m.auth, wc)
}

func (m *connManager) subscribe(userID int64, channels []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	set := m.userChannels[userID]
	if set == nil {
		set = map[string]struct{}{}
		m.userChannels[userID] = set
	}
	for _, ch := range channels {
		set[ch] = struct{}{}
		subs := m.channelSubs[ch]
		if subs == nil {
			subs = map[int64]struct{}{}
			m.channelSubs[ch] = subs
		}
		subs[userID] = struct{}{}
	}
}

func (m *connManager) unsubscribe(userID int64, channels []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	set, ok := m.userChannels[userID]
	if !ok {
		return
	}
	for _, ch := range channels {
		delete(set, ch)
		if subs, ok := m.channelSubs[ch]; ok {
			delete(subs, userID)
		}
	}
}

func (m *connManager) onlineCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.conns)
}

func (m *connManager) onlineUsers() []int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]int64, len(m.userOrder))
	copy(out, m.userOrder)
	return out
}

func (m *connManager) snapshotOf(wc *wsConn) (wsAuthSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	snap, ok := m.auth[wc]
	return snap, ok
}

func (m *connManager) userConns(userID int64) []*wsConn {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []*wsConn{}
	for wc := range m.conns[userID] {
		out = append(out, wc)
	}
	return out
}

func (m *connManager) dropConn(wc *wsConn, userID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if set, ok := m.conns[userID]; ok {
		delete(set, wc)
		if len(set) == 0 {
			delete(m.conns, userID)
			for i, id := range m.userOrder {
				if id == userID {
					m.userOrder = append(m.userOrder[:i], m.userOrder[i+1:]...)
					break
				}
			}
		}
	}
	delete(m.auth, wc)
}

func (m *connManager) channelUsers(channel string) []int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []int64{}
	for uid := range m.channelSubs[channel] {
		out = append(out, uid)
	}
	return out
}

// deliveryStale 对齐 _delivery_stale：用户不存在/停用、
// token_version 变了、jti 已吊销 → stale；复验出错 fail-closed。
func (s *Server) deliveryStale(ctx context.Context, userID int64, wc *wsConn) bool {
	user, err := s.fullUserByID(ctx, s.pool, userID)
	if err != nil || user == nil || !user.IsActive {
		return true
	}
	snap, ok := s.wsManager().snapshotOf(wc)
	if !ok {
		return false
	}
	if user.TokenVersion != snap.tv {
		return true
	}
	if snap.jtiOther {
		return true
	}
	if snap.jti != nil && *snap.jti != "" {
		revoked, err := s.validator.IsJTIRevoked(ctx, *snap.jti)
		if err != nil || revoked {
			return true
		}
	}
	return false
}

// sendPersonal 对齐 send_personal：逐连接复验，stale 以 1008
// 关闭并摘除（不动频道订阅），发送失败同样摘除。
func (s *Server) sendPersonal(ctx context.Context, userID int64, message any) {
	mgr := s.wsManager()
	for _, wc := range mgr.userConns(userID) {
		if s.deliveryStale(ctx, userID, wc) {
			wc.close(wsUnauthorizedCode)
			mgr.dropConn(wc, userID)
			continue
		}
		if err := wc.sendJSON(message); err != nil {
			mgr.dropConn(wc, userID)
		}
	}
}

func (s *Server) broadcastToChannel(ctx context.Context, channel string, message any) {
	mgr := s.wsManager()
	for _, uid := range mgr.channelUsers(channel) {
		s.sendPersonal(ctx, uid, message)
	}
}

func notificationPayload(ntype, title, message string, data any) *PyObj {
	out := newPyObj()
	out.Set("type", ntype)
	out.Set("title", title)
	out.Set("message", message)
	if data == nil {
		data = newPyObj()
	}
	out.Set("data", data)
	out.Set("timestamp", pyISO(nowNaive()))
	return out
}

// authenticateWS 对齐 _authenticate_ws：返回 (user_id, 快照,
// ok)。enforce 的 HTTPException 在 WS 上下文转 None。
func (s *Server) authenticateWS(ctx context.Context, raw string) (int64, wsAuthSnapshot, bool) {
	var snap wsAuthSnapshot
	if raw == "" {
		return 0, snap, false
	}
	uid, ok := webauth.ResolveUserID(s.secret, raw)
	if !ok {
		return 0, snap, false
	}
	user, err := s.fullUserByID(ctx, s.pool, uid)
	if err != nil || user == nil || !user.IsActive {
		return 0, snap, false
	}
	payload := s.jwtDecode(raw, "access")
	if payload == nil {
		return 0, snap, false
	}
	if herr := s.enforceTokenFreshness(ctx, payload, &user.webUser); herr != nil {
		return 0, snap, false
	}
	snap.tv = user.TokenVersion
	if jti, present := payload["jti"]; present && jti != nil {
		if js, isStr := jti.(string); isStr {
			snap.jti = &js
		} else {
			snap.jtiOther = true
		}
	}
	return user.ID, snap, true
}

// channelsOf 对齐 data.get("channels", []) 的 Python 迭代
// 语义：list 取元素（须全字符串）、str 逐字、dict 取键；其余
// （含显式 null）回 ok=false（Python 在迭代/ join 处异常 →
// 走断开清理）。
func channelsOf(obj *PyObj) ([]string, bool) {
	v, present := obj.Get("channels")
	if !present {
		return []string{}, true
	}
	switch t := v.(type) {
	case []any:
		out := []string{}
		for _, e := range t {
			str, isStr := e.(string)
			if !isStr {
				return nil, false
			}
			out = append(out, str)
		}
		return out, true
	case string:
		out := []string{}
		for _, r := range t {
			out = append(out, string(r))
		}
		return out, true
	case *PyObj:
		return append([]string{}, t.Keys...), true
	}
	return nil, false
}

func (s *Server) hWS(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	rawID := params["user_id"]
	pathID, perr := parseIntParamWS(rawID)
	if perr != nil {
		errs := []any{}
		e := newPyObj()
		e.Set("type", "int_parsing")
		e.Set("loc", []any{"path", "user_id"})
		e.Set("msg", "Input should be a valid integer, unable to parse string as an integer")
		e.Set("input", rawID)
		errs = append(errs, e)
		out := newPyObj()
		out.Set("detail", errs)
		writeJSON(w, 422, out)
		return
	}
	raw := r.URL.Query().Get("token")
	if raw == "" {
		raw = strings.TrimSpace(strings.ReplaceAll(r.Header.Get("Authorization"), "Bearer", ""))
	}
	uid, snap, ok := s.authenticateWS(ctx, raw)
	if !ok || uid != pathID {
		// Python 在 accept 前 close(1008)：uvicorn 对未 accept
		// 的关闭以 HTTP 403 应答握手。
		w.WriteHeader(http.StatusForbidden)
		return
	}
	c, err := wsproto.Accept(w, r)
	if err != nil {
		return
	}
	wc := &wsConn{c: c}
	mgr := s.wsManager()
	hub := s.wtHub
	mgr.connect(wc, uid, snap)
	defer func() {
		mgr.disconnect(wc, uid)
		hub.HandleDisconnect(ctx, wc, uid)
		_ = c.CloseNow()
	}()

	hello := newPyObj()
	hello.Set("type", "connection.connected")
	hello.Set("message", "WebSocket 连接成功")
	hello.Set("user_id", PyNum{Raw: strconv.FormatInt(uid, 10)})
	hello.Set("timestamp", pyISO(nowNaive()))
	_ = wc.sendJSON(hello)

	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		if typ != wsproto.MessageText {
			return
		}
		v, jerr := ParsePyJSON(data)
		if jerr != nil {
			return
		}
		obj, isObj := v.(*PyObj)
		if !isObj {
			return
		}
		actionVal, _ := obj.Get("action")
		action, _ := actionVal.(string)
		switch {
		case strings.HasPrefix(action, "wt."):
			hub.HandleMessage(ctx, wc, uid, obj)
		case action == "subscribe" || action == "unsubscribe":
			channels, ok := channelsOf(obj)
			if !ok {
				return
			}
			resp := newPyObj()
			if action == "subscribe" {
				mgr.subscribe(uid, channels)
				resp.Set("type", "subscription.success")
			} else {
				mgr.unsubscribe(uid, channels)
				resp.Set("type", "unsubscription.success")
			}
			echo := make([]any, len(channels))
			for i, ch := range channels {
				echo[i] = ch
			}
			resp.Set("channels", echo)
			if action == "subscribe" {
				resp.Set("message", "已订阅: "+strings.Join(channels, ", "))
			} else {
				resp.Set("message", "已取消订阅: "+strings.Join(channels, ", "))
			}
			_ = wc.sendJSON(resp)
		case action == "ping":
			resp := newPyObj()
			resp.Set("type", "pong")
			resp.Set("timestamp", pyISO(nowNaive()))
			_ = wc.sendJSON(resp)
		}
	}
}

// parseIntParamWS 对齐 FastAPI path int 解析（pydantic 口径：
// 允许首尾空白与正负号、十进制）。
func parseIntParamWS(raw string) (int64, error) {
	return strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
}

// ---- 通知三端点（require_staff_user = currentAdmin） ----

var sendNotificationFields = []fieldSpec{
	intField("user_id", 0, false),
	reqStrField("title"),
	reqStrField("message"),
	reqStrField("notification_type"),
	dictField("data", true),
}

var broadcastFields = []fieldSpec{
	reqStrField("channel"),
	reqStrField("title"),
	reqStrField("message"),
	reqStrField("notification_type"),
	dictField("data", true),
}

func (s *Server) hNotificationSend(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	if _, herr := s.currentAdmin(ctx, r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, sendNotificationFields)
	if !ok {
		return
	}
	uid, _ := vals["user_id"].(int64)
	var data any
	if d, present := vals["data"]; present {
		data = d
	}
	s.sendPersonal(ctx, uid, notificationPayload(
		vals["notification_type"].(string), vals["title"].(string),
		vals["message"].(string), data))
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "通知已发送")
	writeJSON(w, 200, out)
}

func (s *Server) hNotificationBroadcast(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	if _, herr := s.currentAdmin(ctx, r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, broadcastFields)
	if !ok {
		return
	}
	var data any
	if d, present := vals["data"]; present {
		data = d
	}
	s.broadcastToChannel(ctx, vals["channel"].(string), notificationPayload(
		vals["notification_type"].(string), vals["title"].(string),
		vals["message"].(string), data))
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "广播已发送")
	writeJSON(w, 200, out)
}

func (s *Server) hNotificationOnline(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	if _, herr := s.currentAdmin(ctx, r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	mgr := s.wsManager()
	users := mgr.onlineUsers()
	arr := make([]any, len(users))
	for i, uid := range users {
		arr[i] = PyNum{Raw: strconv.FormatInt(uid, 10)}
	}
	out := newPyObj()
	out.Set("count", PyNum{Raw: strconv.Itoa(mgr.onlineCount())})
	out.Set("users", arr)
	writeJSON(w, 200, out)
}

// wsPusher 是 notify.Service 的 WS 推送适配（S4）：站内信落库后
// 经 connManager 实时推给在线连接，口径与 Python
// websocket.send_notification 一致（notificationPayload 同形）。
type wsPusher struct{ s *Server }

func (p wsPusher) SendNotification(ctx context.Context, userID int64, notificationType, title, message string, data map[string]any) {
	p.s.sendPersonal(ctx, userID, notificationPayload(notificationType, title, message, data))
}

func (p wsPusher) OnlineUsers(ctx context.Context) []int64 {
	return p.s.wsManager().onlineUsers()
}
