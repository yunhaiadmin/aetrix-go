package watchtogether

import (
	"context"
	"crypto/rand"
	"log/slog"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/pyjson"
)

// 本文件是 watch_together.py 的移植（G1）：一起看房间 hub。
// 红线：房间内只传控制信号（play/pause/seek/锚点），不传流
// 地址与令牌；房主独控由服务端执法（成员 event 直接回
// not_host、不改态不广播）。

// 本包是一起看房间引擎（watch_together.py 移植）：房间状态、成员表、
// 房间存储（Redis 优先 / 进程内 TTL 降级）、邀请码与同步协议全部在
// 本包内；与 biz 进程的耦合收敛成 Deps 三个显式依赖（日志 / Redis /
// 访问检查回调），HTTP 端点与 *Server 方法留在 biz 薄挂载。

// Conn 是一起看广播的最小连接契约（biz 的 *wsConn 实现）。
type Conn interface {
	SendJSON(v any) error
}

// Redis 是房间存储用到的 Redis 命令面（biz 的 redisClient 适配）。
type Redis interface {
	Do(args ...string) (any, error)
}

// Deps 是 Hub 的显式依赖。
type Deps struct {
	Log *slog.Logger
	// Redis 返回 nil 表示未启用/不可用（与 REDIS_ENABLED!=true 同口径）。
	Redis func() Redis
	// AccessCheck 对齐 db_access_checker：返回（用户名，片存在，可播）。
	AccessCheck func(ctx context.Context, userID int64, itemGUID string) (string, bool, bool)
}

const (
	wtRoomTTLSeconds = 21600
	wtMaxMembers     = 8
	// 邀请码 8 位纯数字（2026-12-12 口径对齐批 A）。存量 6 位
	// 混合码房间不受影响：joinRoom 按码查房、不校验格式，旧码在
	// 房间 TTL（6 小时）内仍可加入；新房一律发 8 位数字码。
	wtCodeAlphabet = "0123456789"
	wtCodeLength   = 8
)

const (
	wtMsgAlreadyInRoom = "你已经在一个一起看房间里了，先退出再试。"
	wtMsgItemNotFound  = "这部片不存在，或不在可播范围内。"
	wtMsgGateDenied    = "还没过播放门禁：开通订阅后即可一起看。"
	wtMsgRoomNotFound  = "房间不存在或已结束，核对邀请码再试。"
	wtMsgRoomFull      = "这个房间人满了，下次早点来。"
	wtMsgNotInRoom     = "你还不在这个房间里。"
	wtMsgNotHostEnd    = "只有房主能结束一起看。"
	wtMsgNotHostCtrl   = "只有房主能控制播放。"
	wtMsgBadEvent      = "不支持的同步事件。"
	wtMsgInternal      = "一起看出了点问题，稍后再试。"
)

type watchError struct {
	code string
	msg  string
}

func (e *watchError) Error() string { return e.msg }

type wtState struct {
	Playing  bool
	Position float64
	Rate     float64
	Ts       float64
}

type wtRoom struct {
	Code      string
	ItemID    string
	HostID    int64
	CreatedAt float64
	State     wtState
}

func (r *wtRoom) toObj() *pyjson.Obj {
	out := pyjson.New()
	out.Set("code", r.Code)
	out.Set("item_id", r.ItemID)
	out.Set("host_id", pyjson.Num{Raw: strconv.FormatInt(r.HostID, 10)})
	out.Set("created_at", pyjson.Num{Raw: pyjson.FloatStr(r.CreatedAt)})
	st := pyjson.New()
	st.Set("playing", r.State.Playing)
	st.Set("position", pyjson.Num{Raw: pyjson.FloatStr(r.State.Position)})
	st.Set("rate", pyjson.Num{Raw: pyjson.FloatStr(r.State.Rate)})
	st.Set("ts", pyjson.Num{Raw: pyjson.FloatStr(r.State.Ts)})
	out.Set("state", st)
	return out
}

func wtRoomFromObj(obj *pyjson.Obj) *wtRoom {
	r := &wtRoom{}
	if v, ok := obj.Get("code"); ok {
		r.Code, _ = v.(string)
	}
	if v, ok := obj.Get("item_id"); ok {
		r.ItemID, _ = v.(string)
	}
	if v, ok := obj.Get("host_id"); ok {
		if n, isNum := v.(pyjson.Num); isNum {
			r.HostID, _ = n.Int64()
		}
	}
	if v, ok := obj.Get("created_at"); ok {
		r.CreatedAt = pyNumFloat(v)
	}
	if v, ok := obj.Get("state"); ok {
		if st, isObj := v.(*pyjson.Obj); isObj {
			if pv, ok := st.Get("playing"); ok {
				r.State.Playing, _ = pv.(bool)
			}
			if pv, ok := st.Get("position"); ok {
				r.State.Position = pyNumFloat(pv)
			}
			if pv, ok := st.Get("rate"); ok {
				r.State.Rate = pyNumFloat(pv)
			}
			if pv, ok := st.Get("ts"); ok {
				r.State.Ts = pyNumFloat(pv)
			}
		}
	}
	return r
}

func pyNumFloat(v any) float64 {
	if n, ok := v.(pyjson.Num); ok {
		f, err := strconv.ParseFloat(n.Raw, 64)
		if err == nil {
			return f
		}
	}
	return 0
}

func nowFloat() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// currentPosition 对齐 current_position：播放中外推，钳 ≥0。
func currentPosition(st wtState, now float64) float64 {
	pos := st.Position
	if st.Playing {
		ts := st.Ts
		if ts == 0 {
			ts = now
		}
		elapsed := now - ts
		if elapsed < 0 {
			elapsed = 0
		}
		rate := st.Rate
		if rate == 0 {
			rate = 1
		}
		pos += elapsed * rate
	}
	if pos < 0 {
		pos = 0
	}
	return pos
}

// ---- 房间存储（Redis 优先、进程内 TTL 降级） ----

type wtMemEntry struct {
	room     *wtRoom
	expireAt float64
}

type wtRoomStore struct {
	deps    Deps
	mu      sync.Mutex
	decided bool
	redis   Redis
	mem     map[string]wtMemEntry
}

func newWtRoomStore(deps Deps) *wtRoomStore {
	return &wtRoomStore{deps: deps, mem: map[string]wtMemEntry{}}
}

func (st *wtRoomStore) ensureRedis() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.decided {
		return
	}
	st.decided = true
	c := st.deps.Redis()
	if c == nil {
		return
	}
	if _, err := c.Do("PING"); err != nil {
		st.deps.Log.Warn("一起看房间存储连不上 Redis，降级进程内存储", "err", err)
		return
	}
	st.redis = c
}

func (st *wtRoomStore) dropRedis(err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.redis != nil {
		st.deps.Log.Warn("一起看房间存储 Redis 故障，降级进程内存储", "err", err)
		st.redis = nil
	}
}

func (st *wtRoomStore) get(code string) *wtRoom {
	st.ensureRedis()
	st.mu.Lock()
	rc := st.redis
	st.mu.Unlock()
	if rc != nil {
		raw, err := rc.Do("GET", "wt:room:"+code)
		if err != nil {
			st.dropRedis(err)
		} else if raw == nil {
			return nil
		} else if text, ok := raw.(string); ok && text != "" {
			v, jerr := pyjson.Parse([]byte(text))
			if jerr != nil {
				st.dropRedis(errJSONDecode)
			} else if obj, isObj := v.(*pyjson.Obj); isObj {
				return wtRoomFromObj(obj)
			} else {
				st.dropRedis(errJSONDecode)
			}
		} else {
			return nil
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	entry, ok := st.mem[code]
	if !ok {
		return nil
	}
	if entry.expireAt <= nowFloat() {
		delete(st.mem, code)
		return nil
	}
	return entry.room
}

var errJSONDecode = &watchError{code: "json", msg: "room record decode failed"}

func (st *wtRoomStore) set(code string, room *wtRoom) {
	st.ensureRedis()
	st.mu.Lock()
	rc := st.redis
	st.mu.Unlock()
	if rc != nil {
		b, err := pyjson.MarshalValue(room.toObj())
		if err == nil {
			_, err = rc.Do("SET", "wt:room:"+code, string(b), "EX",
				strconv.Itoa(wtRoomTTLSeconds))
		}
		if err != nil {
			st.dropRedis(err)
		} else {
			return
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.mem[code] = wtMemEntry{room: room, expireAt: nowFloat() + wtRoomTTLSeconds}
}

func (st *wtRoomStore) delete(code string) {
	st.ensureRedis()
	st.mu.Lock()
	rc := st.redis
	st.mu.Unlock()
	if rc != nil {
		if _, err := rc.Do("DEL", "wt:room:"+code); err != nil {
			st.dropRedis(err)
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.mem, code)
}

func (st *wtRoomStore) list() []*wtRoom {
	st.ensureRedis()
	st.mu.Lock()
	rc := st.redis
	st.mu.Unlock()
	if rc != nil {
		rooms, err := st.listRedis(rc)
		if err != nil {
			st.dropRedis(err)
		} else {
			return rooms
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := nowFloat()
	out := []*wtRoom{}
	for code, entry := range st.mem {
		if entry.expireAt <= now {
			delete(st.mem, code)
		} else {
			out = append(out, entry.room)
		}
	}
	return out
}

func (st *wtRoomStore) listRedis(rc Redis) ([]*wtRoom, error) {
	rooms := []*wtRoom{}
	cursor := "0"
	for {
		res, err := rc.Do("SCAN", cursor, "MATCH", "wt:room:*", "COUNT", "100")
		if err != nil {
			return nil, err
		}
		parts, ok := res.([]any)
		if !ok || len(parts) != 2 {
			return nil, errJSONDecode
		}
		keys, _ := parts[1].([]any)
		for _, k := range keys {
			keyStr, _ := k.(string)
			raw, err := rc.Do("GET", keyStr)
			if err != nil {
				return nil, err
			}
			text, _ := raw.(string)
			if text == "" {
				continue
			}
			v, jerr := pyjson.Parse([]byte(text))
			if jerr != nil {
				continue
			}
			if obj, isObj := v.(*pyjson.Obj); isObj {
				rooms = append(rooms, wtRoomFromObj(obj))
			}
		}
		switch c := parts[0].(type) {
		case string:
			cursor = c
		case int64:
			cursor = strconv.FormatInt(c, 10)
		default:
			cursor = "0"
		}
		if cursor == "0" {
			return rooms, nil
		}
	}
}

// ---- hub ----

type wtMember struct {
	userID   int64
	username string
}

type Hub struct {
	deps  Deps
	store *wtRoomStore

	mu     sync.Mutex
	order  map[string][]Conn
	conns  map[string]map[Conn]wtMember
	wsRoom map[Conn]string
}

func NewHub(deps Deps) *Hub {
	if deps.Log == nil {
		deps.Log = slog.Default()
	}
	if deps.Redis == nil {
		deps.Redis = func() Redis { return nil }
	}
	return &Hub{
		deps:   deps,
		store:  newWtRoomStore(deps),
		order:  map[string][]Conn{},
		conns:  map[string]map[Conn]wtMember{},
		wsRoom: map[Conn]string{},
	}
}

func (h *Hub) attach(code string, wc Conn, userID int64, username string) {
	set := h.conns[code]
	if set == nil {
		set = map[Conn]wtMember{}
		h.conns[code] = set
	}
	if _, ok := set[wc]; !ok {
		h.order[code] = append(h.order[code], wc)
	}
	set[wc] = wtMember{userID: userID, username: username}
	h.wsRoom[wc] = code
}

// detach 返回摘除前的房间 code（不在房回 ""）。
func (h *Hub) detach(wc Conn) string {
	code, ok := h.wsRoom[wc]
	if !ok {
		return ""
	}
	delete(h.wsRoom, wc)
	if set, ok := h.conns[code]; ok {
		delete(set, wc)
		ord := h.order[code]
		for i, c := range ord {
			if c == wc {
				h.order[code] = append(ord[:i], ord[i+1:]...)
				break
			}
		}
		if len(set) == 0 {
			delete(h.conns, code)
			delete(h.order, code)
		}
	}
	return code
}

func (h *Hub) userStillIn(code string, userID int64) bool {
	for _, m := range h.conns[code] {
		if m.userID == userID {
			return true
		}
	}
	return false
}

func (h *Hub) uniqueUserCount(code string) int {
	seen := map[int64]bool{}
	for _, m := range h.conns[code] {
		seen[m.userID] = true
	}
	return len(seen)
}

func (h *Hub) membersPayload(code string, room *wtRoom) []any {
	seen := map[int64]bool{}
	out := []any{}
	for _, wc := range h.order[code] {
		m, ok := h.conns[code][wc]
		if !ok || seen[m.userID] {
			continue
		}
		seen[m.userID] = true
		item := pyjson.New()
		item.Set("user_id", pyjson.Num{Raw: strconv.FormatInt(m.userID, 10)})
		item.Set("username", m.username)
		item.Set("is_host", m.userID == room.HostID)
		out = append(out, item)
	}
	return out
}

func (h *Hub) snapshot(code string, room *wtRoom) *pyjson.Obj {
	out := pyjson.New()
	out.Set("code", code)
	out.Set("item_id", room.ItemID)
	out.Set("host_id", pyjson.Num{Raw: strconv.FormatInt(room.HostID, 10)})
	out.Set("members", h.membersPayload(code, room))
	st := pyjson.New()
	st.Set("playing", room.State.Playing)
	st.Set("position", pyjson.Num{Raw: pyjson.FloatStr(currentPosition(room.State, nowFloat()))})
	rate := room.State.Rate
	if rate == 0 {
		rate = 1
	}
	st.Set("rate", pyjson.Num{Raw: pyjson.FloatStr(rate)})
	st.Set("ts", pyjson.Num{Raw: pyjson.FloatStr(nowFloat())})
	out.Set("state", st)
	return out
}

func (h *Hub) send(wc Conn, payload any) {
	_ = wc.SendJSON(payload)
}

func (h *Hub) broadcast(code string, payload any, exclude Conn) {
	for _, wc := range append([]Conn{}, h.order[code]...) {
		if wc == exclude {
			continue
		}
		h.send(wc, payload)
	}
}

func wtNewCode() string {
	var b strings.Builder
	for i := 0; i < wtCodeLength; i++ {
		b.WriteByte(wtCodeAlphabet[randBelow(int64(len(wtCodeAlphabet)))])
	}
	return b.String()
}

func (h *Hub) createRoom(ctx context.Context, wc Conn, userID int64, itemGUID string) (*pyjson.Obj, error) {
	h.mu.Lock()
	_, inRoom := h.wsRoom[wc]
	h.mu.Unlock()
	if inRoom {
		return nil, &watchError{"already_in_room", wtMsgAlreadyInRoom}
	}
	username, found, allowed := h.deps.AccessCheck(ctx, userID, itemGUID)
	if !found {
		return nil, &watchError{"item_not_found", wtMsgItemNotFound}
	}
	if !allowed {
		return nil, &watchError{"gate_denied", wtMsgGateDenied}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	code := wtNewCode()
	for i := 0; i < 5; i++ {
		if h.store.get(code) == nil {
			break
		}
		code = wtNewCode()
	}
	now := nowFloat()
	room := &wtRoom{
		Code:      code,
		ItemID:    itemGUID,
		HostID:    userID,
		CreatedAt: now,
		State:     wtState{Playing: false, Position: 0, Rate: 1, Ts: now},
	}
	h.store.set(code, room)
	h.attach(code, wc, userID, username)
	return h.snapshot(code, room), nil
}

func (h *Hub) joinRoom(ctx context.Context, wc Conn, userID int64, rawCode string) (*pyjson.Obj, error) {
	code := strings.ToUpper(strings.TrimSpace(rawCode))
	room := h.store.get(code)
	if room == nil {
		return nil, &watchError{"room_not_found", wtMsgRoomNotFound}
	}
	h.mu.Lock()
	current := h.wsRoom[wc]
	h.mu.Unlock()
	if current == code {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.snapshot(code, room), nil
	}
	if current != "" {
		h.leaveRoom(wc, userID)
		room = h.store.get(code)
		if room == nil {
			return nil, &watchError{"room_not_found", wtMsgRoomNotFound}
		}
	}
	username, found, allowed := h.deps.AccessCheck(ctx, userID, room.ItemID)
	if !found {
		return nil, &watchError{"item_not_found", wtMsgItemNotFound}
	}
	if !allowed {
		return nil, &watchError{"gate_denied", wtMsgGateDenied}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.userStillIn(code, userID) && h.uniqueUserCount(code) >= wtMaxMembers {
		return nil, &watchError{"room_full", wtMsgRoomFull}
	}
	h.attach(code, wc, userID, username)
	snap := h.snapshot(code, room)
	var member any
	if members, ok := snap.Get("members"); ok {
		if arr, isArr := members.([]any); isArr {
			for _, m := range arr {
				if mo, isObj := m.(*pyjson.Obj); isObj {
					if uv, ok := mo.Get("user_id"); ok {
						if n, isNum := uv.(pyjson.Num); isNum {
							if id, ok := n.Int64(); ok && id == userID {
								member = mo
							}
						}
					}
				}
			}
		}
	}
	joined := pyjson.New()
	joined.Set("type", "wt.member_joined")
	joined.Set("member", member)
	members, _ := snap.Get("members")
	joined.Set("members", members)
	h.broadcast(code, joined, wc)
	return snap, nil
}

// leaveRoom 对齐 _leave_room：摘除 → 空房删记录 → 房主转让
// （host_changed 先于 member_left）。
func (h *Hub) leaveRoom(wc Conn, userID int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	code := h.detach(wc)
	if code == "" {
		return
	}
	room := h.store.get(code)
	if room == nil {
		return
	}
	if len(h.conns[code]) == 0 {
		h.store.delete(code)
		return
	}
	payloads := []*pyjson.Obj{}
	if room.HostID == userID && !h.userStillIn(code, userID) {
		members := h.membersPayload(code, room)
		if len(members) > 0 {
			first, _ := members[0].(*pyjson.Obj)
			var newHost int64
			if first != nil {
				if uv, ok := first.Get("user_id"); ok {
					if n, isNum := uv.(pyjson.Num); isNum {
						newHost, _ = n.Int64()
					}
				}
			}
			if newHost != 0 {
				room.HostID = newHost
				h.store.set(code, room)
				p := pyjson.New()
				p.Set("type", "wt.host_changed")
				p.Set("host_id", pyjson.Num{Raw: strconv.FormatInt(newHost, 10)})
				p.Set("members", h.membersPayload(code, room))
				payloads = append(payloads, p)
			}
		}
	}
	left := pyjson.New()
	left.Set("type", "wt.member_left")
	left.Set("user_id", pyjson.Num{Raw: strconv.FormatInt(userID, 10)})
	left.Set("members", h.membersPayload(code, room))
	payloads = append(payloads, left)
	for _, p := range payloads {
		h.broadcast(code, p, nil)
	}
}

func (h *Hub) dissolveRoom(wc Conn, userID int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	code, ok := h.wsRoom[wc]
	if !ok {
		return &watchError{"not_in_room", wtMsgNotInRoom}
	}
	room := h.store.get(code)
	if room == nil {
		h.detach(wc)
		return &watchError{"room_not_found", wtMsgRoomNotFound}
	}
	if room.HostID != userID {
		return &watchError{"not_host", wtMsgNotHostEnd}
	}
	ended := pyjson.New()
	ended.Set("type", "wt.ended")
	ended.Set("reason", "dissolved")
	h.broadcast(code, ended, nil)
	for _, memberWC := range append([]Conn{}, h.order[code]...) {
		h.detach(memberWC)
	}
	h.store.delete(code)
	return nil
}

// pyMsgStr 对齐 str(data.get(k) or "")。
func pyMsgStr(obj *pyjson.Obj, key string) string {
	v, present := obj.Get(key)
	if !present || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case pyjson.Num:
		if iv, ok := t.Int64(); ok {
			return strconv.FormatInt(iv, 10)
		}
		if f, err := strconv.ParseFloat(t.Raw, 64); err == nil {
			return pyjson.FloatStr(f)
		}
		return t.Raw
	}
	return ""
}

// pyMsgFloat 对齐 float(data.get(k) or 0) 的 try/except 口径：
// 转换失败回 ok=false。
func pyMsgFloat(obj *pyjson.Obj, key string) (float64, bool) {
	v, present := obj.Get(key)
	if !present || v == nil {
		return 0, true
	}
	switch t := v.(type) {
	case pyjson.Num:
		f, err := strconv.ParseFloat(t.Raw, 64)
		if err != nil {
			return 0, false
		}
		return f, true
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

func pyMsgBool(obj *pyjson.Obj, key string) (bool, bool) {
	v, present := obj.Get(key)
	if !present {
		return false, false
	}
	switch t := v.(type) {
	case bool:
		return t, true
	case nil:
		return false, true
	case pyjson.Num:
		f, _ := strconv.ParseFloat(t.Raw, 64)
		return f != 0, true
	case string:
		return t != "", true
	case []any:
		return len(t) > 0, true
	case *pyjson.Obj:
		return len(t.Keys) > 0, true
	}
	return false, true
}

func (h *Hub) handleEvent(wc Conn, userID int64, data *pyjson.Obj) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	code, ok := h.wsRoom[wc]
	if !ok {
		return &watchError{"not_in_room", wtMsgNotInRoom}
	}
	room := h.store.get(code)
	if room == nil {
		h.detach(wc)
		return &watchError{"room_not_found", wtMsgRoomNotFound}
	}
	if room.HostID != userID {
		return &watchError{"not_host", wtMsgNotHostCtrl}
	}
	event := pyMsgStr(data, "event")
	if event != "play" && event != "pause" && event != "seek" {
		return &watchError{"bad_event", wtMsgBadEvent}
	}
	position, _ := pyMsgFloat(data, "position")
	if position < 0 {
		position = 0
	}
	state := room.State
	switch event {
	case "play":
		state.Playing = true
	case "pause":
		state.Playing = false
	default: // seek
		if b, present := pyMsgBool(data, "playing"); present {
			state.Playing = b
		}
	}
	state.Position = position
	state.Ts = nowFloat()
	room.State = state
	h.store.set(code, room)
	username := ""
	if m, ok := h.conns[code][wc]; ok {
		username = m.username
	}
	rate := state.Rate
	if rate == 0 {
		rate = 1
	}
	out := pyjson.New()
	out.Set("type", "wt.event")
	out.Set("event", event)
	out.Set("position", pyjson.Num{Raw: pyjson.FloatStr(position)})
	out.Set("playing", state.Playing)
	out.Set("rate", pyjson.Num{Raw: pyjson.FloatStr(rate)})
	out.Set("from_user_id", pyjson.Num{Raw: strconv.FormatInt(userID, 10)})
	out.Set("from_username", username)
	out.Set("ts", pyjson.Num{Raw: pyjson.FloatStr(state.Ts)})
	h.broadcast(code, out, wc)
	return nil
}

func (h *Hub) handleState(wc Conn, userID int64, data *pyjson.Obj) {
	h.mu.Lock()
	defer h.mu.Unlock()
	code, ok := h.wsRoom[wc]
	if !ok {
		return
	}
	room := h.store.get(code)
	if room == nil || room.HostID != userID {
		return
	}
	position, okPos := pyMsgFloat(data, "position")
	rate, okRate := pyMsgFloat(data, "rate")
	if !okPos || !okRate {
		return
	}
	if position < 0 {
		position = 0
	}
	if rate <= 0 {
		rate = 1
	}
	playing, _ := pyMsgBool(data, "playing")
	state := wtState{Playing: playing, Position: position, Rate: rate, Ts: nowFloat()}
	room.State = state
	h.store.set(code, room)
	out := pyjson.New()
	out.Set("type", "wt.sync")
	out.Set("position", pyjson.Num{Raw: pyjson.FloatStr(currentPosition(state, nowFloat()))})
	out.Set("playing", state.Playing)
	out.Set("rate", pyjson.Num{Raw: pyjson.FloatStr(state.Rate)})
	out.Set("ts", pyjson.Num{Raw: pyjson.FloatStr(state.Ts)})
	h.broadcast(code, out, wc)
}

func (h *Hub) HandleMessage(ctx context.Context, wc Conn, userID int64, data *pyjson.Obj) {
	action := pyMsgStr(data, "action")
	sendErr := func(err error) {
		if we, ok := err.(*watchError); ok {
			out := pyjson.New()
			out.Set("type", "wt.error")
			out.Set("error", we.code)
			out.Set("message", we.msg)
			h.send(wc, out)
			return
		}
		out := pyjson.New()
		out.Set("type", "wt.error")
		out.Set("error", "internal")
		out.Set("message", wtMsgInternal)
		h.send(wc, out)
	}
	switch action {
	case "wt.create":
		snap, err := h.createRoom(ctx, wc, userID, pyMsgStr(data, "item_id"))
		if err != nil {
			sendErr(err)
			return
		}
		out := pyjson.New()
		out.Set("type", "wt.created")
		mergeObj(out, snap)
		h.send(wc, out)
	case "wt.join":
		snap, err := h.joinRoom(ctx, wc, userID, pyMsgStr(data, "code"))
		if err != nil {
			sendErr(err)
			return
		}
		out := pyjson.New()
		out.Set("type", "wt.joined")
		mergeObj(out, snap)
		h.send(wc, out)
	case "wt.leave":
		h.leaveRoom(wc, userID)
	case "wt.dissolve":
		if err := h.dissolveRoom(wc, userID); err != nil {
			sendErr(err)
		}
	case "wt.event":
		if err := h.handleEvent(wc, userID, data); err != nil {
			sendErr(err)
		}
	case "wt.state":
		h.handleState(wc, userID, data)
	}
}

func (h *Hub) HandleDisconnect(ctx context.Context, wc Conn, userID int64) {
	defer func() { _ = recover() }()
	h.leaveRoom(wc, userID)
}

// ---- 管理面（端点归 S5，hub 本体在本片） ----

func (h *Hub) adminRoomView(room *wtRoom) *pyjson.Obj {
	snap := h.snapshot(room.Code, room)
	out := pyjson.New()
	out.Set("code", room.Code)
	out.Set("item_id", room.ItemID)
	out.Set("host_id", pyjson.Num{Raw: strconv.FormatInt(room.HostID, 10)})
	out.Set("created_at", pyjson.Num{Raw: pyjson.FloatStr(room.CreatedAt)})
	members, _ := snap.Get("members")
	out.Set("members", members)
	count := 0
	if arr, isArr := members.([]any); isArr {
		count = len(arr)
	}
	out.Set("member_count", pyjson.Num{Raw: strconv.Itoa(count)})
	state, _ := snap.Get("state")
	out.Set("state", state)
	out.Set("max_members", pyjson.Num{Raw: strconv.Itoa(wtMaxMembers)})
	out.Set("ttl_seconds", pyjson.Num{Raw: strconv.Itoa(wtRoomTTLSeconds)})
	return out
}

func (h *Hub) ListRoomsAdmin() []*pyjson.Obj {
	rooms := h.store.list()
	views := []*pyjson.Obj{}
	h.mu.Lock()
	for _, room := range rooms {
		views = append(views, h.adminRoomView(room))
	}
	h.mu.Unlock()
	// created_at 倒序（稳定排序，Python sort 同口径）
	for i := 1; i < len(views); i++ {
		for j := i; j > 0; j-- {
			a := viewCreatedAt(views[j-1])
			b := viewCreatedAt(views[j])
			if b > a {
				views[j-1], views[j] = views[j], views[j-1]
			} else {
				break
			}
		}
	}
	return views
}

func viewCreatedAt(v *pyjson.Obj) float64 {
	if raw, ok := v.Get("created_at"); ok {
		return pyNumFloat(raw)
	}
	return 0
}

func (h *Hub) GetRoomAdmin(rawCode string) *pyjson.Obj {
	code := strings.ToUpper(strings.TrimSpace(rawCode))
	room := h.store.get(code)
	if room == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.adminRoomView(room)
}

func (h *Hub) ForceCloseRoom(rawCode string) *pyjson.Obj {
	code := strings.ToUpper(strings.TrimSpace(rawCode))
	room := h.store.get(code)
	if room == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	view := h.adminRoomView(room)
	ended := pyjson.New()
	ended.Set("type", "wt.ended")
	ended.Set("reason", "admin_closed")
	h.broadcast(code, ended, nil)
	for _, wc := range append([]Conn{}, h.order[code]...) {
		h.detach(wc)
	}
	h.store.delete(code)
	return view
}

// mergeObj 把 src 的键按序写入 dst（biz playstatus.go 同实现）。
func mergeObj(dst, src *pyjson.Obj) {
	for _, k := range src.Keys {
		v, _ := src.Get(k)
		dst.Set(k, v)
	}
}

// randBelow 取 [0,n) 均匀随机数（crypto/rand，与 biz tg.go 同实现）。
func randBelow(n int64) int64 {
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		return 0
	}
	return v.Int64()
}
