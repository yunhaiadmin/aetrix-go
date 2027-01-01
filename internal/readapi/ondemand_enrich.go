package readapi

// ondemand_enrich.go：按需补资料（on-demand enrich，2027-01-01 立项）。
//
// 借 go-emby「刷到才补」思路，形态按本站定版：直挂 Drive、内部不
// 生成 strm；不建第二套 TMDB 调用——读侧只把被刷到的待补条目提
// 优先级/翻回 pending，实际刮削仍走 enrich 工人唯一认领链
// （claim 谓词/退避/配额全复用）。浏览请求绝不等 TMDB：触发是
// 非阻塞的（有界信号量满即丢弃、单飞合并、 per-item 冷却缓存），
// 先回现有数据，后台补完落库后下一次刷到即是新资料。
//
// 触发面：条目详情（直达放行面，含未绑定条目）+ Items 列表页
// （货架/搜索共用 buildResult；货架本身仍按身份案 A 过滤未绑定，
// 本文件不改任何可见性口径——未绑定条目不会因按需补提前上架）。
//
// 只动 pending（提优先级+清退避到期）与 failed（按 janitor
// FailedRescue 同口径翻 pending：attempts 清零、
// failed_reschedules+1 且不超上限）。done 条目不翻：none/字段
// 缺失/脏 done 已有 janitor 周期回捞，按需翻 done 会与之打架且
// 有「补完仍缺→再翻」空转风险。
//
// 配置（system_configs，env 同名大写优先；管理端刮削 tuning 面
// 同步登记）：
//   enrich_on_demand_enabled       默认 1（关=行为与改前完全一致）
//   enrich_on_demand_priority      默认 90（高于管理员手动 50）
//   enrich_on_demand_cooldown_sec  默认 3600（同条目触发冷却，钳 [60,604800]）
//   enrich_on_demand_max_concurrent 默认 4（后台更新并发上限，env 专供）

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
	"github.com/yunhaiadmin/aetrix-go/internal/singleflight"
)

// onDemandState 是按需补的进程内状态（冷却缓存+单飞+有界并发）。
// 零值不可用，New() 装配；测试可直接构造。
type onDemandState struct {
	sem      chan struct{}
	group    singleflight.Group
	mu       sync.Mutex
	cooldown map[int64]time.Time
	// exec 执行单条目提优先级/翻 pending，返回受影响行数。
	// 默认走 store.pool；测试注入计数实现。
	exec func(ctx context.Context, id int64, priority int, failedMaxRounds int) (int64, error)
	// now 可注入时钟（冷却判定测试）。
	now func() time.Time
}

func newOnDemandState(maxConcurrent int) *onDemandState {
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	return &onDemandState{
		sem:      make(chan struct{}, maxConcurrent),
		cooldown: map[int64]time.Time{},
		now:      time.Now,
	}
}

// needsOnDemandEnrich 判定条目是否值得触发按需补：仅 movie/series
// （episode/season 跟随所属 series 补，避免整季刷屏触发），且
// 缺海报或未绑定任一外部身份。仅缺简介不触发（存量 2715 条
// done 无简介，多为 TMDB 本身无简介，触发只会空转）。
func needsOnDemandEnrich(it *Item) bool {
	if it == nil || it.ID <= 0 {
		return false
	}
	if it.ItemType != "movie" && it.ItemType != "series" {
		return false
	}
	if it.DeletedAt != nil || it.MergedIntoID != nil {
		return false
	}
	posterMissing := it.PosterPath == nil || strings.TrimSpace(*it.PosterPath) == ""
	unbound := (it.TmdbID == nil || strings.TrimSpace(*it.TmdbID) == "") &&
		(it.ImdbID == nil || strings.TrimSpace(*it.ImdbID) == "") &&
		(it.ExternalIDs == nil || strings.TrimSpace(*it.ExternalIDs) == "" ||
			strings.TrimSpace(*it.ExternalIDs) == "{}" ||
			strings.TrimSpace(*it.ExternalIDs) == "null")
	return posterMissing || unbound
}

const (
	// onDemandCooldownMaxEntries 是冷却缓存条数硬上限：窗内
	// 条目再多也不许越过（见 claimCooldown 的重置口径）。
	onDemandCooldownMaxEntries = 10000
	// 冷却秒数钳位区间：下限防配置写小把去重打穿，上限 7 天
	// 防极大值乘 time.Second 溢出 Duration 变负（负窗会让冷却
	// 判定恒假、每刷必触发）。
	onDemandCooldownMinSec = 60
	onDemandCooldownMaxSec = 604800
)

// clampOnDemandCooldownSec 把配置的冷却秒数钳进
// [onDemandCooldownMinSec, onDemandCooldownMaxSec]，钳后乘
// time.Second 不溢出。
func clampOnDemandCooldownSec(sec int) int {
	if sec < onDemandCooldownMinSec {
		return onDemandCooldownMinSec
	}
	if sec > onDemandCooldownMaxSec {
		return onDemandCooldownMaxSec
	}
	return sec
}

// claimCooldown 原子地检查并占用条目冷却窗：窗内返回 false
// （本次不触发），窗外/首次返回 true 并记下时刻。
//
// 硬有界（2027-01-01 D 单 P2）：此前超 10000 只清过期项，窗内
// 条目（冷却默认 1 小时）清不掉时 map 可继续无界涨。现口径与
// 起播预热去重表一致——新增条目将越上限时先清过期，仍满则
// 整表重置（冷却失效只多触发一次提优先级 UPDATE，不影响
// 正确性）；已在表内的条目过期重占不新增、不触发重置。
func (st *onDemandState) claimCooldown(id int64, window time.Duration) bool {
	now := st.now()
	st.mu.Lock()
	defer st.mu.Unlock()
	at, exists := st.cooldown[id]
	if exists && now.Sub(at) < window {
		return false
	}
	if !exists && len(st.cooldown) >= onDemandCooldownMaxEntries {
		for k, at := range st.cooldown {
			if now.Sub(at) >= window {
				delete(st.cooldown, k)
			}
		}
		if len(st.cooldown) >= onDemandCooldownMaxEntries {
			st.cooldown = map[int64]time.Time{}
		}
	}
	st.cooldown[id] = now
	return true
}

// releaseCooldown 在触发被丢弃（并发满）时释放冷却占用，
// 让下一次刷到还能重试，而不是白等一个冷却窗。
func (st *onDemandState) releaseCooldown(id int64) {
	st.mu.Lock()
	delete(st.cooldown, id)
	st.mu.Unlock()
}

// onDemandConfig 读按需补配置（env 优先 → system_configs 热读缓存
// → 默认）。读不到/非法一律回默认，绝不因配置问题影响浏览。
func (s *Server) onDemandConfig(ctx context.Context) (enabled bool, priority int, cooldown time.Duration, failedMaxRounds int) {
	get := func(envName, key, def string) string {
		if s.cfg != nil {
			if v := strings.TrimSpace(s.cfg.Get(envName, "")); v != "" {
				return v
			}
		}
		if s.store != nil {
			return s.store.configString(ctx, key, def)
		}
		return def
	}
	enabled = envx.FlagZeroOnly(get("ENRICH_ON_DEMAND_ENABLED", "enrich_on_demand_enabled", "1"), true)
	priority = envx.IntPlain(get("ENRICH_ON_DEMAND_PRIORITY", "enrich_on_demand_priority", "90"), 90)
	if priority < 0 {
		priority = 0
	}
	if priority > 1000 {
		priority = 1000
	}
	coolSec := envx.IntPlain(get("ENRICH_ON_DEMAND_COOLDOWN_SEC", "enrich_on_demand_cooldown_sec", "3600"), 3600)
	cooldown = time.Duration(clampOnDemandCooldownSec(coolSec)) * time.Second
	failedMaxRounds = envx.IntPlain(get("", "enrich_failed_max_reschedules", "3"), 3)
	if failedMaxRounds < 0 {
		failedMaxRounds = 0
	}
	return enabled, priority, cooldown, failedMaxRounds
}

// triggerOnDemandEnrich 对一页/一条已渲染条目做非阻塞按需补触发。
// 调用方在写响应前后均可：本函数只做内存判定+起 goroutine，
// 不发 SQL、不等待。开关关时零动作（行为与改前一致）。
func (s *Server) triggerOnDemandEnrich(ctx context.Context, items []*Item) {
	if s.ode == nil || len(items) == 0 {
		return
	}
	enabled, priority, cooldown, failedMaxRounds := s.onDemandConfig(ctx)
	if !enabled {
		return
	}
	var ids []int64
	for _, it := range items {
		if !needsOnDemandEnrich(it) {
			continue
		}
		if !s.ode.claimCooldown(it.ID, cooldown) {
			continue
		}
		ids = append(ids, it.ID)
		if len(ids) >= 50 { // 单页触发上限，防大页刷屏打 DB
			break
		}
	}
	if len(ids) == 0 {
		return
	}
	// 有界并发：信号量满即丢弃本次触发并释放冷却（下次刷到重试），
	// 后台任务绝不给浏览主链路添堵。
	select {
	case s.ode.sem <- struct{}{}:
	default:
		for _, id := range ids {
			s.ode.releaseCooldown(id)
		}
		return
	}
	safego.Go(s.log, "readapi-on-demand-enrich", func() {
		defer func() { <-s.ode.sem }()
		// 后台上下文与请求解耦（客户端断开不取消补资料），
		// 总时限 10 秒，超时放弃等下一次刷到。
		bg, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, id := range ids {
			// 单飞合并：同条目并发触发只执行一次 UPDATE，
			// 其余等待同一结果（冷却缓存之外的第二道合并）。
			_, _, _ = s.ode.group.Do(strconv.FormatInt(id, 10), func() (any, error) {
				n, err := s.odeExec(bg, id, priority, failedMaxRounds)
				if err != nil {
					s.log.Debug("on-demand enrich 触发失败", "item_id", id, "err", err)
				} else if n > 0 {
					s.log.Debug("on-demand enrich 已提优先级", "item_id", id, "priority", priority)
				}
				return n, err
			})
		}
	})
}

// odeExec 执行单条目更新（测试注入点优先）。
func (s *Server) odeExec(ctx context.Context, id int64, priority int, failedMaxRounds int) (int64, error) {
	if s.ode.exec != nil {
		return s.ode.exec(ctx, id, priority, failedMaxRounds)
	}
	tag, err := s.store.pool.Exec(ctx, `
		UPDATE emby_items SET
			enrich_status='pending',
			enrich_priority=GREATEST(COALESCE(enrich_priority,0), $2),
			enrich_next_retry_at=NULL,
			enrich_attempts=CASE WHEN enrich_status='failed' THEN 0 ELSE enrich_attempts END,
			enrich_failed_reschedules=CASE WHEN enrich_status='failed'
				THEN COALESCE(enrich_failed_reschedules,0)+1
				ELSE enrich_failed_reschedules END
		WHERE id=$1
		  AND deleted_at IS NULL AND merged_into_id IS NULL
		  AND metadata_locked IS NOT TRUE
		  AND is_announced IS NOT TRUE
		  AND manual_unbound IS NOT TRUE
		  AND (enrich_status='pending'
		       OR (enrich_status='failed'
		           AND COALESCE(enrich_failed_reschedules,0) < $3))`,
		id, priority, failedMaxRounds)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
