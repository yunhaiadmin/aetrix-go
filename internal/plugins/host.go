package plugins

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcore"
)

// 本文件移植 cedar backend/plugins/host.py：插件宿主（进程内运行时）。
//
// 四类契约：routes（handler 收请求 dict、回 (status, payload)；分发
// 先查注册表状态，未启用/未登记一律 404）、events（ctx.on 订阅）、
// metadata（ctx.metadata_provider 登记，门面带启停门控 + 连续失败
// 3 次熔断 300 秒）、tasks（ctx.every 登记到统一调度器）。
// 启停热生效：ApplyState 在状态变更后调用，启用先清旧注册再重新
// register（幂等），禁用清注册。全程不重启进程。
//
// 与 Python 的结构性差异（DV-43）：上传包内的 Python 代码无法在 Go
// 进程内执行——包插件的验签/安装/状态机/管理面全部等价，但装载时
// 按「装载失败」记错误并回 404（行为等价于 Python 插件模块装载即
// 抛错的情形）。

// Request 是分发给插件 handler 的请求（对齐 host.dispatch 的 dict）。
type Request struct {
	PluginID string
	Scope    string
	Method   string
	Path     string // 已 strip("/") 的子路径
	Query    map[string]string
	Body     any
	User     map[string]any
	Params   map[string]string

	Host *Host
}

// Handler 插件路由处理方：回 (status, payload)；error 等价于 Python
// handler 抛异常（宿主记 record_error 并回 500 插件内部错误）。
type Handler func(ctx context.Context, req *Request) (int, any, error)

// MetadataProvider 元数据提供方（契约三）。
type MetadataProvider interface {
	SourceID() string
	Search(ctx context.Context, title string, year any, kind string) (any, error)
	Fetch(ctx context.Context, externalID string) (any, error)
}

// Module 是插件模块（register(ctx) 暴露四类契约登记）。
type Module interface {
	Register(c *Context) error
}

// ModuleFunc 函数形态的 Module。
type ModuleFunc func(c *Context) error

// Register 实现 Module。
func (f ModuleFunc) Register(c *Context) error { return f(c) }

// Context 是插件注册时拿到的唯一宿主接口（PluginContext）。
type Context struct {
	host     *Host
	PluginID string
	// Core 是 core_api 门面（契约 1.1）：碰核心能力只许走这里。
	Core *bizcore.Facade
}

// Route 契约一：加接口。scope 缺省 "user"。
func (c *Context) Route(method, path string, h Handler, scope string) {
	if scope == "" {
		scope = "user"
	}
	c.host.addRoute(c.PluginID, scope, method, path, h)
}

// On 契约二：收事件。
func (c *Context) On(eventType string, h EventHandler) error {
	return c.host.Bus.Subscribe(c.PluginID, eventType, h)
}

// MetadataProvider 契约三：补元数据。
func (c *Context) MetadataProvider(p MetadataProvider) error {
	return c.host.addMetadataProvider(c.PluginID, p)
}

// Every 契约四：计划任务。
func (c *Context) Every(taskID string, intervalSeconds float64, fn TaskFunc) {
	c.host.Scheduler.Register(c.PluginID, taskID, intervalSeconds, fn, false)
}

// KVGet 插件自有存储区读。
func (c *Context) KVGet(ctx context.Context, q Querier, key string, def any) (any, error) {
	return c.host.Registry.KVGet(ctx, q, c.PluginID, key, def)
}

// KVSet 插件自有存储区写。
func (c *Context) KVSet(ctx context.Context, q Querier, key string, value any) error {
	return c.host.Registry.KVSet(ctx, q, c.PluginID, key, value)
}

// Config 插件生效配置。
func (c *Context) Config(ctx context.Context, q Querier) (map[string]any, error) {
	return c.host.Registry.GetConfig(ctx, q, c.PluginID)
}

// IsEnabled 本插件是否启用（q 为 nil 走热读快照）。
func (c *Context) IsEnabled(ctx context.Context, q Querier) bool {
	return c.host.Registry.IsEnabled(ctx, q, c.PluginID)
}

// Publish 经宿主发布事件（模块级 publish 口径：懒装配 + 永不抛）。
func (c *Context) Publish(ctx context.Context, eventType string, payload map[string]any, session Querier) int {
	return c.host.PublishEvent(ctx, eventType, payload, session)
}

type routeKey struct {
	pluginID, scope, method, path string
}

type patternRoute struct {
	pluginID, scope, method string
	segments                []string
	handler                 Handler
}

type metaEntry struct {
	pluginID string
	provider MetadataProvider
}

type metaState struct {
	failures  int
	openUntil time.Time
}

const (
	metaBreakerThreshold = 3
	metaBreakerCooldown  = 300 * time.Second
)

// Host 插件宿主（进程内单例由组合根持有）。
type Host struct {
	pool      *pgxpool.Pool
	log       *slog.Logger
	Registry  *Registry
	Bus       *EventBus
	Scheduler *Scheduler
	Core      *bizcore.Facade
	// Builtins 内置插件模块工厂（组合根注入）。
	Builtins map[string]func() Module

	mu            sync.RWMutex
	routes        map[routeKey]Handler
	patternRoutes []patternRoute
	metadata      map[string]metaEntry
	metaState     map[string]*metaState
	registered    map[string]bool
	bootstrapped  bool
}

// NewHost 构造宿主并完成总线/调度器的钩子注入（对齐 PluginHost.__init__）。
func NewHost(pool *pgxpool.Pool, log *slog.Logger, registry *Registry, core *bizcore.Facade) *Host {
	if log == nil {
		log = slog.Default()
	}
	h := &Host{
		pool: pool, log: log, Registry: registry, Core: core,
		Bus:        NewEventBus(log),
		Scheduler:  NewScheduler(log),
		routes:     map[routeKey]Handler{},
		metadata:   map[string]metaEntry{},
		metaState:  map[string]*metaState{},
		registered: map[string]bool{},
		Builtins:   map[string]func() Module{},
	}
	h.Bus.SetEnabledChecker(func(pid string) bool {
		return registry.IsEnabled(context.Background(), nil, pid)
	})
	h.Bus.SetErrorHook(h.onComponentError)
	h.Scheduler.SetEnabledChecker(func(pid string) bool {
		return registry.IsEnabled(context.Background(), nil, pid)
	})
	h.Scheduler.SetErrorHook(h.onComponentError)
	return h
}

func (h *Host) onComponentError(pluginID, component string, err error) {
	h.Registry.RecordError(context.Background(), pluginID,
		fmt.Sprintf("%s: %s", component, err.Error()))
}

// ---------------- 注册收集（Register 期间调用） ----------------

func (h *Host) addRoute(pluginID, scope, method, path string, handler Handler) {
	cleaned := strings.Trim(path, "/")
	var segments []string
	if cleaned != "" {
		segments = strings.Split(cleaned, "/")
	}
	isPattern := false
	for _, s := range segments {
		if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
			isPattern = true
			break
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if isPattern {
		for i, pr := range h.patternRoutes {
			if pr.pluginID == pluginID && pr.scope == scope &&
				strings.EqualFold(pr.method, method) &&
				strSliceEqual(pr.segments, segments) {
				h.patternRoutes[i].handler = handler
				return
			}
		}
		h.patternRoutes = append(h.patternRoutes, patternRoute{
			pluginID: pluginID, scope: scope, method: strings.ToUpper(method),
			segments: segments, handler: handler,
		})
		return
	}
	h.routes[routeKey{pluginID, scope, strings.ToUpper(method), cleaned}] = handler
}

func strSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// findRoute 先精确匹配，再 {param} 模式匹配。
func (h *Host) findRoute(pluginID, scope, method, subpath string) (Handler, map[string]string) {
	cleaned := strings.Trim(subpath, "/")
	h.mu.Lock()
	handler := h.routes[routeKey{pluginID, scope, strings.ToUpper(method), cleaned}]
	patterns := append([]patternRoute(nil), h.patternRoutes...)
	h.mu.Unlock()
	if handler != nil {
		return handler, map[string]string{}
	}
	var segments []string
	if cleaned != "" {
		segments = strings.Split(cleaned, "/")
	}
	for _, pr := range patterns {
		if pr.pluginID != pluginID || pr.scope != scope ||
			!strings.EqualFold(pr.method, method) {
			continue
		}
		if len(pr.segments) != len(segments) {
			continue
		}
		params := map[string]string{}
		matched := true
		for i, want := range pr.segments {
			got := segments[i]
			if strings.HasPrefix(want, "{") && strings.HasSuffix(want, "}") {
				params[want[1:len(want)-1]] = got
			} else if want != got {
				matched = false
				break
			}
		}
		if matched {
			return pr.handler, params
		}
	}
	return nil, map[string]string{}
}

func (h *Host) addMetadataProvider(pluginID string, p MetadataProvider) error {
	sourceID := ""
	if p != nil {
		sourceID = p.SourceID()
	}
	if sourceID == "" {
		return fmt.Errorf("元数据 provider 缺少 source_id")
	}
	h.mu.Lock()
	h.metadata[sourceID] = metaEntry{pluginID: pluginID, provider: p}
	h.mu.Unlock()
	return nil
}

func (h *Host) clearPlugin(pluginID string) {
	h.mu.Lock()
	for k := range h.routes {
		if k.pluginID == pluginID {
			delete(h.routes, k)
		}
	}
	kept := h.patternRoutes[:0]
	for _, pr := range h.patternRoutes {
		if pr.pluginID != pluginID {
			kept = append(kept, pr)
		}
	}
	h.patternRoutes = kept
	for sid, entry := range h.metadata {
		if entry.pluginID == pluginID {
			delete(h.metadata, sid)
			delete(h.metaState, sid)
		}
	}
	h.mu.Unlock()
	h.Bus.UnsubscribePlugin(pluginID)
	h.Scheduler.UnregisterPlugin(pluginID)
}

// ---------------- 装载 ----------------

func (h *Host) registerPlugin(pluginID string, registerFn func(c *Context) error) error {
	h.clearPlugin(pluginID)
	core := h.Core
	if core != nil {
		core = core.ForPlugin(pluginID)
	}
	ctx := &Context{host: h, PluginID: pluginID, Core: core}
	if err := registerFn(ctx); err != nil {
		return err
	}
	h.mu.Lock()
	h.registered[pluginID] = true
	h.mu.Unlock()
	return nil
}

// ApplyState 状态变更后调用：启用→（重新）注册；禁用/错误→全断。
func (h *Host) ApplyState(ctx context.Context, pluginID string) {
	if !h.Registry.IsEnabled(ctx, nil, pluginID) {
		h.clearPlugin(pluginID)
		h.mu.Lock()
		delete(h.registered, pluginID)
		h.mu.Unlock()
		return
	}
	h.loadOne(ctx, pluginID)
}

func (h *Host) loadOne(ctx context.Context, pluginID string) bool {
	if factory, ok := h.Builtins[pluginID]; ok {
		module := factory()
		if err := h.registerPlugin(pluginID, module.Register); err != nil {
			h.log.Warn("插件装载失败", "plugin", pluginID, "error", err)
			h.Registry.RecordError(ctx, pluginID, "装载失败")
			return false
		}
		return true
	}
	row, err := h.Registry.GetRow(ctx, nil, pluginID)
	if err != nil || row == nil || row.InstallPath == nil || *row.InstallPath == "" {
		return false
	}
	// 包插件：入口是 Python 代码，Go 进程无法执行（DV-43）——按
	// Python 装载抛错的同一口径记「装载失败」并回未装载。
	entry := filepath.Join(*row.InstallPath, "plugin", "__init__.py")
	if _, err := os.Stat(entry); err != nil {
		h.log.Warn("插件装载失败", "plugin", pluginID, "error", err)
		h.Registry.RecordError(ctx, pluginID, "装载失败")
		return false
	}
	h.log.Warn("插件装载失败（包插件代码无法在 Go 进程内执行）", "plugin", pluginID)
	h.Registry.RecordError(ctx, pluginID, "装载失败")
	return false
}

// Bootstrap 进程启动装配：同步内置登记 → 装载全部启用插件 →
// （可选）起调度器。幂等；失败只记日志。
func (h *Host) Bootstrap(ctx context.Context, startTasks bool) (synced int, loaded []string) {
	h.mu.Lock()
	if h.bootstrapped {
		h.mu.Unlock()
		return 0, nil
	}
	h.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			h.log.Warn("插件宿主 bootstrap 失败", "error", r)
			synced, loaded = 0, nil
		}
	}()
	n, err := h.Registry.SyncBuiltin(ctx)
	if err != nil {
		h.log.Warn("插件宿主 bootstrap 失败", "error", err)
		return 0, nil
	}
	synced = n
	rows, err := h.Registry.ListRows(ctx, nil)
	if err != nil {
		h.log.Warn("插件宿主 bootstrap 失败", "error", err)
		return synced, nil
	}
	for _, row := range rows {
		if row.Status == StatusEnabled {
			if h.loadOne(ctx, row.ID) {
				loaded = append(loaded, row.ID)
			}
		}
	}
	if startTasks {
		h.Scheduler.Start()
	}
	h.mu.Lock()
	h.bootstrapped = true
	h.mu.Unlock()
	return synced, loaded
}

// ---------------- 契约一：路由分发 ----------------

// Dispatch 分发一条插件路由请求。未登记/未启用/无此路由一律 404。
// 强化（§8）：进程内直调 handler，无 HTTP 自调用开销。
func (h *Host) Dispatch(ctx context.Context, q Querier, pluginID, scope, method, subpath string, query map[string]string, body any, userInfo map[string]any) (int, any) {
	if !h.Registry.IsEnabled(ctx, q, pluginID) {
		return 404, map[string]any{"detail": "插件未启用"}
	}
	handler, params := h.findRoute(pluginID, scope, method, subpath)
	if handler == nil && !h.isRegistered(pluginID) {
		// 已启用但本进程还没装载：补装一次。
		if h.loadOne(ctx, pluginID) {
			handler, params = h.findRoute(pluginID, scope, method, subpath)
		}
	}
	if handler == nil {
		return 404, map[string]any{"detail": "插件路由不存在"}
	}
	if query == nil {
		query = map[string]string{}
	}
	if userInfo == nil {
		userInfo = map[string]any{}
	}
	req := &Request{
		PluginID: pluginID, Scope: scope, Method: strings.ToUpper(method),
		Path: strings.Trim(subpath, "/"), Query: query, Body: body,
		User: userInfo, Params: params, Host: h,
	}
	status, payload, err := func() (status int, payload any, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		return handler(ctx, req)
	}()
	if err != nil {
		h.log.Warn("插件路由异常", "plugin", pluginID, "path", subpath, "error", err)
		h.Registry.RecordError(ctx, pluginID, fmt.Sprintf("route %s: %s", subpath, err.Error()))
		return 500, map[string]any{"detail": "插件内部错误"}
	}
	if _, isMap := payload.(map[string]any); !isMap {
		payload = map[string]any{"data": payload}
	}
	return status, payload
}

// RegisteredPlugins 返回本进程已完成契约装配的插件 id（排序，
// 对拍内省用）。
func (h *Host) RegisteredPlugins() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.registered))
	for id := range h.registered {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func (h *Host) isRegistered(pluginID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.registered[pluginID]
}

// ---------------- 事件发布（模块级 publish 口径） ----------------

// PublishEvent 核心侧发布入口：无订阅者时先懒装配内置订阅者；
// 永不抛，返回实际投递数。
func (h *Host) PublishEvent(ctx context.Context, eventType string, payload map[string]any, session Querier) (delivered int) {
	defer func() {
		if r := recover(); r != nil {
			h.log.Warn("插件事件发布异常", "event", eventType, "error", r)
			delivered = 0
		}
	}()
	if !h.Bus.HasSubscribers(eventType) {
		h.ensureEventSubscribers(ctx, eventType)
	}
	return h.Bus.Publish(ctx, eventType, payload, session)
}

func (h *Host) ensureEventSubscribers(ctx context.Context, _ string) {
	for _, entry := range h.Registry.BuiltinEntries() {
		m := entry.Manifest
		if m == nil || !hasCapability(m, "events") {
			continue
		}
		if h.isRegistered(m.ID) {
			continue
		}
		func() {
			defer func() { _ = recover() }()
			if h.Registry.IsEnabled(ctx, nil, m.ID) {
				h.loadOne(ctx, m.ID)
			}
		}()
	}
}

func (h *Host) ensureMetadataSource(ctx context.Context, _ string) {
	for _, entry := range h.Registry.BuiltinEntries() {
		m := entry.Manifest
		if m == nil || !hasCapability(m, "metadata") {
			continue
		}
		if h.isRegistered(m.ID) {
			continue
		}
		func() {
			defer func() { _ = recover() }()
			if h.Registry.IsEnabled(ctx, nil, m.ID) {
				h.loadOne(ctx, m.ID)
			}
		}()
	}
}

func hasCapability(m *Manifest, cap string) bool {
	for _, c := range m.Capabilities {
		if c == cap {
			return true
		}
	}
	return false
}

// ---------------- 契约三：元数据门面 ----------------

func (h *Host) metaGate(ctx context.Context, sourceID string) MetadataProvider {
	h.mu.Lock()
	entry, ok := h.metadata[sourceID]
	h.mu.Unlock()
	if !ok {
		h.ensureMetadataSource(ctx, sourceID)
		h.mu.Lock()
		entry, ok = h.metadata[sourceID]
		h.mu.Unlock()
	}
	if !ok {
		return nil
	}
	if !h.Registry.IsEnabled(ctx, nil, entry.pluginID) {
		return nil
	}
	h.mu.Lock()
	state := h.metaState[sourceID]
	h.mu.Unlock()
	if state != nil && state.openUntil.After(time.Now()) {
		return nil
	}
	return entry.provider
}

func (h *Host) metaDone(ctx context.Context, sourceID string, ok bool, callErr error, pluginID string) {
	h.mu.Lock()
	state := h.metaState[sourceID]
	if state == nil {
		state = &metaState{}
		h.metaState[sourceID] = state
	}
	if ok {
		state.failures = 0
		h.mu.Unlock()
		return
	}
	state.failures++
	if state.failures >= metaBreakerThreshold {
		state.openUntil = time.Now().Add(metaBreakerCooldown)
		state.failures = 0
	}
	h.mu.Unlock()
	if callErr != nil {
		h.Registry.RecordError(ctx, pluginID, fmt.Sprintf("metadata: %s", callErr.Error()))
	}
}

func (h *Host) metaPluginID(sourceID string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if entry, ok := h.metadata[sourceID]; ok {
		return entry.pluginID
	}
	return ""
}

// MetadataSearch 元数据检索门面：未登记/禁用/熔断中回 (nil, false)。
func (h *Host) MetadataSearch(ctx context.Context, sourceID, title string, year any, kind string) (any, bool) {
	provider := h.metaGate(ctx, sourceID)
	if provider == nil {
		return nil, false
	}
	pluginID := h.metaPluginID(sourceID)
	result, err := provider.Search(ctx, title, year, kind)
	if err != nil {
		h.log.Warn("插件元数据 search 失败", "source", sourceID, "error", err)
		h.metaDone(ctx, sourceID, false, err, pluginID)
		return nil, false
	}
	h.metaDone(ctx, sourceID, true, nil, pluginID)
	return result, true
}

// MetadataFetch 元数据拉取门面（口径同 MetadataSearch）。
func (h *Host) MetadataFetch(ctx context.Context, sourceID, externalID string) (any, bool) {
	provider := h.metaGate(ctx, sourceID)
	if provider == nil {
		return nil, false
	}
	pluginID := h.metaPluginID(sourceID)
	result, err := provider.Fetch(ctx, externalID)
	if err != nil {
		h.log.Warn("插件元数据 fetch 失败", "source", sourceID, "error", err)
		h.metaDone(ctx, sourceID, false, err, pluginID)
		return nil, false
	}
	h.metaDone(ctx, sourceID, true, nil, pluginID)
	return result, true
}

// MetadataSources 已登记的元数据源（source_id → plugin_id）。
func (h *Host) MetadataSources() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]string{}
	for sid, entry := range h.metadata {
		out[sid] = entry.pluginID
	}
	return out
}

// ResetForTests 测试/运维用：清全部注册并复位 bootstrap 标记。
func (h *Host) ResetForTests() {
	h.mu.Lock()
	h.routes = map[routeKey]Handler{}
	h.patternRoutes = nil
	h.metadata = map[string]metaEntry{}
	h.metaState = map[string]*metaState{}
	h.registered = map[string]bool{}
	h.bootstrapped = false
	h.mu.Unlock()
}
