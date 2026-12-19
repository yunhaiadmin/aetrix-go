// Command conductor 是 aetrix-app 单容器的看护进程（容器 PID 1）。
//
// 背景：2026-12-05 起五个 Go 服务＋前端 web 合为一个镜像、六个
// 容器分开跑；2026-12-07 用户对标自建项目形态（FMBY＝应用＋PG＋
// Redis 三件套）拍板再进一步：六个角色合进一个容器。服务代码零
// 改动，合并只动镜像入口与编排——由本看护在容器内拉起六个进程
// 并逐个看护：
//
//   - 单角色崩溃只重启该角色（指数退避 1s→30s，稳定运行 60s 后
//     退避计数清零），不连带整容器——播放面（web/proto/relay）
//     不许被后台工人（worker）的崩溃闪断（用户定版：后台不许
//     拖累主链路）。不用 s6-overlay 的理由：不给构建引入外部
//     tarball 依赖，本看护只用标准库、随同仓 Go 工具链一起编，
//     角色表（进程/专属 env/探针）与六个服务的代码同仓同版。
//   - SIGTERM/SIGINT 转发给全部子进程，25s 优雅退出窗口，超时
//     SIGKILL 收尾；身为 PID 1 同时回收一切孤儿进程（proto/
//     worker 拉起的 ffmpeg 等孙进程），不留僵尸。
//   - 子进程 stdout/stderr 逐行转为合法 JSON（注入 role 字段）
//     转发到容器输出，docker logs aetrix-app 一处看全六个角色
//     （旧形态六个容器六份日志）。旧口径逐行加 "[role] " 前缀
//     会破坏 JSON 结构化日志，批 1 起改走 role 字段。
//   - 聚合健康：状态周期落 /run/aetrix/status.json；子命令
//     health 读状态（须新鲜、六角色均为 running）并现场探测
//     五个 HTTP 角色的健康端点，全过才 exit 0——与旧六容器各自
//     的 healthcheck 逐项对应（Go 角色 wget /api/health、web
//     wget /、worker kill -0 1 看存活；worker 无 HTTP 面，聚合
//     口径用看护记录的存活状态代替）。
//
// 子命令：
//
//	conductor          看护模式（容器 ENTRYPOINT 默认）
//	conductor health   聚合健康检查（compose/Dockerfile 的 healthcheck 用）
//	conductor status   打印 status.json（运维抽查）
//	conductor <role>   单角色直跑（exec 交接，与 deploy/entrypoint.sh
//	                   同语义，调试/应急用）
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/logging"
)

const (
	statusDir  = "/run/aetrix"
	statusPath = "/run/aetrix/status.json"

	backoffBase  = time.Second
	backoffCap   = 30 * time.Second
	stableReset  = 60 * time.Second
	shutdownWait = 25 * time.Second
	statusStale  = 15 * time.Second
	probeTimeout = 2 * time.Second

	// web 启动门控（2026-12-19 启动竞态修复）：nginx 反代的本机上游
	// （biz/readapi/proto）端口未监听前不拉起 web，避免容器启动瞬间
	// 部署就绪轮询打到 /api/* 时 nginx error log 刷一条「connect()
	// failed ... 127.0.0.1:18084」的 ERROR 假告警。轮询在后台进行，
	// 其余角色照常立即启动；20s 上限兜底（上游迟迟起不来也不让静态
	// 页面永远不上，nginx 会先服务静态资源并对代理路径回 502）。
	webGatePoll    = 100 * time.Millisecond
	webGateTimeout = 20 * time.Second
	webProbeDial   = 300 * time.Millisecond
)

// webUpstreamRoles 是 docker/nginx.conf 三个 upstream 块对应的角色
// （端口从各自 probe 地址派生，改端口自动跟随，两边不另存副本）。
var webUpstreamRoles = []string{"biz", "readapi", "proto"}

// roleSpec 是一个角色的看护定义。env 只放「多读者须不同值/有无
// 语义」的键（逐项注明旧 compose 出处）；其余键（监听地址族、
// BIZ_START_TASKS、AETRIX_APP_VERSION 等只有单个二进制读的）仍
// 在合并 compose 的 environment 里以并集形式下发，与旧形态逐键
// 对应——见 deploy/docker-compose.app.yml 文件头对照表。
type roleSpec struct {
	name  string
	argv  []string
	env   []string
	probe string // HTTP 健康端点；""＝无 HTTP 面、只看存活（worker）
}

func roleSpecs() []roleSpec {
	return []roleSpec{
		{
			name:  "web",
			argv:  []string{"/docker-entrypoint.sh", "nginx", "-g", "daemon off;"},
			probe: "http://127.0.0.1/",
		},
		{
			// ENRICH_WORKER 只由 biz 读（admindash 的补全 enabled
			// 口径），旧 biz compose 单独覆盖为 1（共享 .env 里的
			// 0 是 Python worker 的闸）；放进程环境并集会让口径
			// 来源含糊，钉在角色 env 里与旧注入逐字一致。
			// EMBY_IMAGE_DIR：biz 及其内嵌的封面/图片/刮削读写模块
			// （imageDirBiz、census_libs、admincover、usermedialib、
			// scan/tmdbapply、seeksvc、enrich/imagestore）必须与
			// readapi/worker 共用 /data/images 卷——缺此键时 biz 回退
			// /tmp/aetrix_cache/images，后台媒体库封面与 Emby/用户侧
			// 读写路径分裂（封面全 404）。
			name:  "biz",
			argv:  []string{"/usr/local/bin/aetrix-biz"},
			env:   []string{"ENRICH_WORKER=1", "EMBY_IMAGE_DIR=/data/images"},
			probe: "http://127.0.0.1:18084/api/health",
		},
		{
			// EMBY_IMAGE_DIR：旧 readapi/worker compose 写死
			// /data/images；三个读者（biz/readapi/worker）同值，故
			// 逐角色钉住而不放并集（并集会让 web/proto/relay 也带上
			// 该键，口径含糊；biz 侧同值注入见其上注释）。
			name:  "readapi",
			argv:  []string{"/usr/local/bin/aetrix-readapi"},
			env:   []string{"EMBY_IMAGE_DIR=/data/images"},
			probe: "http://127.0.0.1:18082/api/health",
		},
		{
			// RELAY_HOT_CACHE_DIR 被 relay 配置读取，proto 内嵌
			// 中继与独立 relay 必须是两个目录（进程内记账不许
			// 共写，旧两容器各一份），同容器内只能靠角色 env 分。
			name:  "proto",
			argv:  []string{"/usr/local/bin/aetrix-proto"},
			env:   []string{"RELAY_HOT_CACHE_DIR=/data/relay-hot-cache-proto"},
			probe: "http://127.0.0.1:18083/api/health",
		},
		{
			name:  "relay",
			argv:  []string{"/usr/local/bin/aetrix-relay"},
			env:   []string{"RELAY_HOT_CACHE_DIR=/data/relay-hot-cache-go"},
			probe: "http://127.0.0.1:18081/api/health",
		},
		{
			name: "worker",
			argv: []string{"/usr/local/bin/aetrix-worker"},
			env:  []string{"EMBY_IMAGE_DIR=/data/images"},
		},
	}
}

// mergeEnv 合并进程环境与角色 env：同名键后者胜（与旧 compose
// 「environment 压 env_file」的优先级口径一致）。看护拉起子进程
// 与单角色 exec 直跑共用，不依赖 execve 对重复键的未定义行为。
func mergeEnv(base, overrides []string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	pos := make(map[string]int, len(base))
	put := func(kv string) {
		k, _, _ := strings.Cut(kv, "=")
		if i, ok := pos[k]; ok {
			out[i] = kv
			return
		}
		pos[k] = len(out)
		out = append(out, kv)
	}
	for _, kv := range base {
		put(kv)
	}
	for _, kv := range overrides {
		put(kv)
	}
	return out
}

// exitDesc 把 WaitStatus 渲染成一行可读的退出原因（WaitStatus
// 本身没有 String 方法）。
func exitDesc(ws syscall.WaitStatus) string {
	switch {
	case ws.Exited():
		return fmt.Sprintf("exit status %d", ws.ExitStatus())
	case ws.Signaled():
		return "signal: " + ws.Signal().String()
	default:
		return fmt.Sprintf("wait status %d", int(ws))
	}
}

// nextBackoff 第 consecutive 次连续短命退出后的重启等待：
// 1s,2s,4s,8s,16s,30s,30s…（consecutive 从 1 起）。
func nextBackoff(consecutive int) time.Duration {
	d := backoffBase
	for i := 1; i < consecutive && d < backoffCap; i++ {
		d *= 2
	}
	if d > backoffCap {
		d = backoffCap
	}
	return d
}

// ---- 状态文件（聚合健康的事实源） ----

type roleStatus struct {
	State    string `json:"state"` // running|backoff|stopped
	PID      int    `json:"pid,omitempty"`
	Restarts int    `json:"restarts"`
	LastExit string `json:"last_exit,omitempty"`
}

type statusFile struct {
	UpdatedAt time.Time             `json:"updated_at"`
	Roles     map[string]roleStatus `json:"roles"`
}

// ---- 看护主体 ----

type exitEvent struct {
	pid int
	ws  syscall.WaitStatus
}

type roleRuntime struct {
	spec      roleSpec
	state     string
	pid       int
	startedAt time.Time
	restarts  int
	consec    int
	lastExit  string
	timer     *time.Timer
}

type supervisor struct {
	mu       sync.Mutex
	roles    map[string]*roleRuntime
	order    []*roleRuntime
	byPID    map[int]*roleRuntime
	exited   chan exitEvent
	stopping atomic.Bool
}

func newSupervisor() *supervisor {
	s := &supervisor{
		roles:  make(map[string]*roleRuntime),
		byPID:  make(map[int]*roleRuntime),
		exited: make(chan exitEvent, 64),
	}
	for _, spec := range roleSpecs() {
		rt := &roleRuntime{spec: spec, state: "stopped"}
		s.roles[spec.name] = rt
		s.order = append(s.order, rt)
	}
	return s
}

var logMu sync.Mutex

type lockedWriter struct{ w io.Writer }

func (l lockedWriter) Write(p []byte) (int, error) {
	logMu.Lock()
	defer logMu.Unlock()
	return l.w.Write(p)
}

// pipeLog 把子进程输出逐行转为合法 JSON 写到容器输出。单行上限
// 1MiB（slog 长行/堆栈行不截断到失真）；超限行由 Scanner 报错
// 终止本路转发，不影响看护本身。
//
//   - 原行已是 JSON 对象：注入 role 字段后输出（conductor 是角色
//     归属的权威，行内已有 role 也被覆盖）；
//   - 其余行（纯文本、截断 JSON、非对象 JSON）：包进信封
//     {"time","level":<按行内容推断>,"msg":<原行>,"role":<role>}；
//     nginx [error]/[warn] 等级别标记与 panic 行按原级别映射
//     （L-083：此前一律 INFO，ERROR grep 漏掉全部 nginx 错误）。
//
// 这样下游 JSON 解析不再被 "[role] " 前缀打断，六角色仍可按
// role 字段区分。空行也进信封（与旧口径每行都输出一致）。
func pipeLog(role string, r io.ReadCloser, w io.Writer) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		if !writeJSONLogLine(role, sc.Text(), w) {
			return
		}
	}
}

func writeJSONLogLine(role, line string, w io.Writer) bool {
	var obj map[string]any
	if err := json.Unmarshal([]byte(line), &obj); err == nil && obj != nil {
		obj["role"] = role
		if _, hasLevel := obj["level"]; !hasLevel {
			// JSON 行缺 level 时按 msg 内容补推断级别（L-083）。
			if msg, ok := obj["msg"].(string); ok {
				obj["level"] = plainLineLevel(msg)
			} else {
				obj["level"] = "INFO"
			}
		}
		return writeJSONValue(obj, w)
	}
	return writeLogEnvelope(role, line, w)
}

// plainLineLevel 按纯文本行内容推断级别（L-083）：nginx error log
// 的 [emerg]/[alert]/[crit]/[error] → ERROR、[warn] → WARN、
// [notice]/[info] → INFO、[debug] → DEBUG；Go panic 与 goroutine
// 堆栈行 → ERROR；其余 INFO。只认行首附近的级别标记，避免正文
// 里偶然出现的 [error] 字样误升级别——nginx 格式为
// "2026/12/10 07:41:39 [error] 137#137: ..."，标记在时间戳后。
func plainLineLevel(line string) string {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "panic:") || strings.HasPrefix(trimmed, "goroutine ") {
		return "ERROR"
	}
	// nginx 时间戳 "2026/12/10 07:41:39 " 长 20，标记紧随其后；
	// 只看前 40 字符，正文深处的 [error] 字样不算级别标记。
	head := trimmed
	if len(head) > 40 {
		head = head[:40]
	}
	for marker, level := range map[string]string{
		"[emerg]": "ERROR", "[alert]": "ERROR", "[crit]": "ERROR",
		"[error]": "ERROR", "[warn]": "WARN",
		"[notice]": "INFO", "[info]": "INFO", "[debug]": "DEBUG",
	} {
		if strings.Contains(head, marker) {
			return level
		}
	}
	return "INFO"
}

func writeLogEnvelope(role, line string, w io.Writer) bool {
	return writeJSONValue(struct {
		Time  string `json:"time"`
		Level string `json:"level"`
		Msg   string `json:"msg"`
		Role  string `json:"role"`
	}{Time: time.Now().UTC().Format(time.RFC3339Nano), Level: plainLineLevel(line), Msg: line, Role: role}, w)
}

// writeJSONValue 把值编码为一行紧凑 JSON（不转义 HTML 字符，
// 原行里的 & < > 保持原样，解码值不变）。
func writeJSONValue(v any, w io.Writer) bool {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return false
	}
	_, err := w.Write(buf.Bytes())
	return err == nil
}

// launch 拉起一个角色（首次与退避后重启共用）。启动失败按立即
// 退出处理（记 lastExit 并退避），不让看护整体死掉。
//
// 持锁跨越 Start＋pid 登记是刻意的：收尸循环可能在子进程刚拉起
// 的瞬间就收到它的退出（缺配置键秒退的角色正是如此），若登记
// 晚于分发，这个退出会被误判成孤儿孙进程、角色永不重启。锁只
// 覆盖 fork/exec 的毫秒级窗口，分发侧短暂等待无碍。
func (s *supervisor) launch(rt *roleRuntime) {
	cmd := exec.Command(rt.spec.argv[0], rt.spec.argv[1:]...)
	cmd.Env = mergeEnv(os.Environ(), rt.spec.env)
	outPipe, err := cmd.StdoutPipe()
	var errPipe io.ReadCloser
	if err == nil {
		errPipe, err = cmd.StderrPipe()
	}

	s.mu.Lock()
	if s.stopping.Load() {
		s.mu.Unlock()
		return
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		rt.lastExit = "start failed: " + err.Error()
		rt.consec++
		rt.restarts++
		rt.state = "backoff"
		rt.timer = time.AfterFunc(nextBackoff(rt.consec), func() { s.launch(rt) })
		s.mu.Unlock()
		slog.Error("conductor: role start failed", "role", rt.spec.name, "err", err)
		s.writeStatus()
		return
	}
	rt.pid = cmd.Process.Pid
	rt.startedAt = time.Now()
	rt.state = "running"
	s.byPID[rt.pid] = rt
	s.mu.Unlock()
	go pipeLog(rt.spec.name, outPipe, lockedWriter{os.Stdout})
	go pipeLog(rt.spec.name, errPipe, lockedWriter{os.Stderr})
	slog.Info("conductor: role started", "role", rt.spec.name, "pid", rt.pid)
	s.writeStatus()
}

// onRoleExit 处理一个角色进程的退出：停机中落 stopped；否则按
// 本次运行时长决定退避计数（跑满 stableReset 视为稳定、计数
// 清零后从 1 起），排退避重启。
func (s *supervisor) onRoleExit(rt *roleRuntime, ws syscall.WaitStatus) {
	s.mu.Lock()
	ran := time.Since(rt.startedAt)
	rt.pid = 0
	rt.lastExit = exitDesc(ws)
	if s.stopping.Load() {
		rt.state = "stopped"
		s.mu.Unlock()
		s.writeStatus()
		return
	}
	if ran >= stableReset {
		rt.consec = 0
	}
	rt.consec++
	rt.restarts++
	rt.state = "backoff"
	delay := nextBackoff(rt.consec)
	rt.timer = time.AfterFunc(delay, func() { s.launch(rt) })
	s.mu.Unlock()
	slog.Warn("conductor: role exited, restarting after backoff",
		"role", rt.spec.name, "exit", exitDesc(ws), "ran", ran.Round(time.Millisecond), "backoff", delay)
	s.writeStatus()
}

// reapLoop 是 PID 1 的收尸循环：Wait4 收一切子进程退出，认识的
// pid 交 dispatch 分发，不认识的（被六角色拉起又失去父进程的
// 孙进程，如 ffmpeg）收掉即完，不留僵尸。
func (s *supervisor) reapLoop() {
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, 0, nil)
		if err != nil {
			// ECHILD 等：短暂无子进程可收（全员退避的瞬间）。
			// 本循环贯穿容器生命周期，不退出。
			time.Sleep(200 * time.Millisecond)
			continue
		}
		s.exited <- exitEvent{pid: pid, ws: ws}
	}
}

func (s *supervisor) dispatchLoop() {
	for ev := range s.exited {
		s.mu.Lock()
		rt := s.byPID[ev.pid]
		if rt != nil {
			delete(s.byPID, ev.pid)
		}
		s.mu.Unlock()
		if rt == nil {
			continue // 孤儿孙进程：已收尸，无事可做
		}
		s.onRoleExit(rt, ev.ws)
	}
}

func (s *supervisor) writeStatus() {
	s.mu.Lock()
	st := statusFile{UpdatedAt: time.Now(), Roles: make(map[string]roleStatus, len(s.order))}
	for _, rt := range s.order {
		st.Roles[rt.spec.name] = roleStatus{
			State: rt.state, PID: rt.pid, Restarts: rt.restarts, LastExit: rt.lastExit,
		}
	}
	s.mu.Unlock()
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := statusPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err == nil {
		_ = os.Rename(tmp, statusPath)
	}
}

func (s *supervisor) heartbeatLoop() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for range t.C {
		s.writeStatus()
	}
}

func (s *supervisor) allStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rt := range s.order {
		if rt.pid > 0 {
			return false
		}
	}
	return true
}

// shutdown 停机：停一切待重启计时、给全部在跑角色发 SIGTERM，
// 等 shutdownWait 后仍活着的 SIGKILL 收尾。
func (s *supervisor) shutdown() {
	s.stopping.Store(true)
	s.mu.Lock()
	var pids []int
	for _, rt := range s.order {
		if rt.timer != nil {
			rt.timer.Stop()
		}
		if rt.state == "backoff" || rt.state == "starting" {
			rt.state = "stopped"
		}
		if rt.pid > 0 {
			pids = append(pids, rt.pid)
		}
	}
	s.mu.Unlock()
	s.writeStatus()
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(shutdownWait)
	for time.Now().Before(deadline) {
		if s.allStopped() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	s.mu.Lock()
	var left []int
	for _, rt := range s.order {
		if rt.pid > 0 {
			left = append(left, rt.pid)
		}
	}
	s.mu.Unlock()
	for _, pid := range left {
		slog.Warn("conductor: role did not exit in grace window, killing", "pid", pid)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	end := time.Now().Add(2 * time.Second)
	for time.Now().Before(end) {
		if s.allStopped() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func runSupervise() int {
	if err := os.MkdirAll(statusDir, 0o755); err != nil {
		slog.Error("conductor: mkdir status dir", "err", err)
		return 1
	}
	s := newSupervisor()
	// 先落一版全 stopped 状态：health 在 compose start_period 内
	// 靠状态新鲜度＋探针判定，不会因文件缺失误报看护已死。
	s.writeStatus()
	// web 等三上游端口就绪后再拉起（后台等待，不阻塞其他角色）：
	// 消除 nginx 早于 biz 监听导致的启动瞬间 connection refused 告警。
	gateCtx, cancelGate := context.WithCancel(context.Background())
	defer cancelGate()
	for _, rt := range s.order {
		if rt.spec.name == "web" {
			continue
		}
		s.launch(rt)
	}
	if web := s.roles["web"]; web != nil {
		go s.launchWebWhenReady(gateCtx, web)
	}
	go s.reapLoop()
	go s.dispatchLoop()
	go s.heartbeatLoop()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	<-sigCh
	slog.Info("conductor: shutting down")
	cancelGate()
	// 第二次信号＝立即强杀收尾，不再走优雅窗口。
	go func() {
		<-sigCh
		s.mu.Lock()
		for _, rt := range s.order {
			if rt.pid > 0 {
				_ = syscall.Kill(rt.pid, syscall.SIGKILL)
			}
		}
		s.mu.Unlock()
		os.Exit(1)
	}()
	s.shutdown()
	slog.Info("conductor: all roles stopped")
	return 0
}

// webUpstreamAddrs 返回 nginx 需要反代的三个本机上游 host:port
// （由 roleSpecs 的 probe 地址派生，与 docker/nginx.conf 的
// upstream 块一一对应）。
func webUpstreamAddrs() []string {
	specs := roleSpecs()
	out := make([]string, 0, len(webUpstreamRoles))
	for _, role := range webUpstreamRoles {
		for _, spec := range specs {
			if spec.name != role {
				continue
			}
			if u, err := url.Parse(spec.probe); err == nil && u.Host != "" {
				out = append(out, u.Host)
			}
		}
	}
	return out
}

// waitForTCPAddrs 轮询拨号 addrs，直到全部可连（返回 true）或超过
// timeout / ctx 取消（返回 false）。只做本机回环 TCP 连接探活
// （连上即关，不发 HTTP 请求），轮询间隔 poll，单次拨号有界。
func waitForTCPAddrs(ctx context.Context, addrs []string, poll, timeout time.Duration) bool {
	if len(addrs) == 0 {
		return true
	}
	deadline := time.Now().Add(timeout)
	dialer := &net.Dialer{Timeout: webProbeDial}
	for {
		allReady := true
		for _, addr := range addrs {
			dctx, cancel := context.WithTimeout(ctx, webProbeDial)
			conn, err := dialer.DialContext(dctx, "tcp", addr)
			cancel()
			if err != nil {
				allReady = false
				continue
			}
			_ = conn.Close()
		}
		if allReady {
			return true
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return false
		}
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
	}
}

// launchWebWhenReady 先在状态里把 web 标为 starting，等三上游端口就绪
// 后调用 launch；超时仍拉起 web（静态页面可用，代理路径待上游恢复）；
// ctx 取消（停机）则不拉起。
func (s *supervisor) launchWebWhenReady(ctx context.Context, web *roleRuntime) {
	s.mu.Lock()
	if s.stopping.Load() {
		s.mu.Unlock()
		return
	}
	web.state = "starting"
	s.mu.Unlock()
	s.writeStatus()
	ready := waitForTCPAddrs(ctx, webUpstreamAddrs(), webGatePoll, webGateTimeout)
	if !ready {
		if ctx.Err() != nil {
			s.mu.Lock()
			if web.pid == 0 && web.state == "starting" {
				web.state = "stopped"
			}
			s.mu.Unlock()
			s.writeStatus()
			return
		}
		slog.Warn("conductor: web upstream gate timed out, launching web anyway",
			"timeout", webGateTimeout, "upstreams", strings.Join(webUpstreamAddrs(), ","))
	}
	s.launch(web)
}

// ---- health / status 子命令 ----

// probeAll 现场探测五个 HTTP 角色的健康端点（2s 超时，2xx/3xx
// 算过——web 的 / 正常回 200，此口径只防把重定向误判成死）。
func probeAll() map[string]bool {
	out := make(map[string]bool)
	client := &http.Client{Timeout: probeTimeout}
	for _, spec := range roleSpecs() {
		if spec.probe == "" {
			continue
		}
		resp, err := client.Get(spec.probe)
		if err != nil {
			out[spec.name] = false
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		out[spec.name] = resp.StatusCode >= 200 && resp.StatusCode < 400
	}
	return out
}

// evalHealth 聚合判定：状态文件须新鲜、六角色均为 running、
// HTTP 角色探针须过。返回问题清单（空＝健康）。
func evalHealth(st *statusFile, probes map[string]bool, now time.Time) []string {
	var problems []string
	if now.Sub(st.UpdatedAt) > statusStale {
		problems = append(problems, "status file stale (conductor heartbeat lost)")
	}
	for _, spec := range roleSpecs() {
		rs, ok := st.Roles[spec.name]
		if !ok {
			problems = append(problems, spec.name+": missing from status")
			continue
		}
		if rs.State != "running" {
			problems = append(problems, fmt.Sprintf("%s: state=%s", spec.name, rs.State))
			continue
		}
		if spec.probe != "" && !probes[spec.name] {
			problems = append(problems, spec.name+": health probe failed")
		}
	}
	return problems
}

func runHealth() int {
	data, err := os.ReadFile(statusPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "conductor health: status unreadable:", err)
		return 1
	}
	var st statusFile
	if err := json.Unmarshal(data, &st); err != nil {
		fmt.Fprintln(os.Stderr, "conductor health: status unparsable:", err)
		return 1
	}
	problems := evalHealth(&st, probeAll(), time.Now())
	for _, p := range problems {
		fmt.Fprintln(os.Stderr, "conductor health:", p)
	}
	if len(problems) > 0 {
		return 1
	}
	return 0
}

func runStatus() int {
	data, err := os.ReadFile(statusPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "conductor status: unreadable:", err)
		return 1
	}
	_, _ = os.Stdout.Write(data)
	fmt.Println()
	return 0
}

// execRole 单角色直跑：与 deploy/entrypoint.sh 同语义（环境＝
// 进程环境＋角色 env，exec 交接、PID 与信号语义同旧单角色
// 容器）。调试/应急用，不走看护。
func execRole(name string) {
	for _, spec := range roleSpecs() {
		if spec.name != name {
			continue
		}
		env := mergeEnv(os.Environ(), spec.env)
		if err := syscall.Exec(spec.argv[0], spec.argv, env); err != nil {
			fmt.Fprintln(os.Stderr, "conductor: exec", name, ":", err)
			os.Exit(127)
		}
	}
	fmt.Fprintln(os.Stderr, "conductor: unknown subcommand/role:", name,
		"(want health|status|web|biz|readapi|proto|relay|worker)")
	os.Exit(64)
}

func main() {
	// conductor 自身日志与六角色同口径：JSON + LOG_LEVEL（批 12a）。
	// health/status 子命令不打 slog，装配无副作用；execRole 交接
	// 后子进程按自身 main 重新装配。
	logging.Setup("conductor")
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "health":
			os.Exit(runHealth())
		case "status":
			os.Exit(runStatus())
		default:
			execRole(os.Args[1])
		}
	}
	os.Exit(runSupervise())
}
