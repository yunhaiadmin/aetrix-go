/**
 * 跨年活动态 + 套餐目录共享数据源（module 级单例缓存）。
 *
 * 数据源只有一个真实接口：GET /api/user/economy/payment/plans（realm_id=0 拉全部服），
 * 同一份回包里的 promo 与 plans 供三处共用：
 *   - 活动中心 /user/events（倒计时、加赠天数、年卡每天折算）
 *   - 概览 /game/account 的「跨年活动」入口胶囊 + 已到期横幅文案
 *   - 片库首页 /library 的「跨年活动」入口胶囊
 * 活动/套餐不是用户私产数据，跨账号共享缓存无害；换会话不失效也安全。
 */
import { ref } from 'vue'
import { paymentApi, type PromoInfo, type SubscriptionPlan } from '@/api/economy'

const promo = ref<PromoInfo | null>(null)
const plans = ref<SubscriptionPlan[]>([])
const loaded = ref(false)
const loadFailed = ref(false)
const lastLoadedAt = ref(0)
let inflight: Promise<void> | null = null

/** 缓存有效期：入口胶囊常驻保活页（StreamHomeView），过期后下次触发时静默重拉 */
const FRESH_MS = 5 * 60 * 1000

async function load(force = false): Promise<void> {
  if (inflight) return inflight
  if (!force && loaded.value && Date.now() - lastLoadedAt.value < FRESH_MS) return
  loadFailed.value = false
  inflight = (async () => {
    try {
      const res = await paymentApi.plans(0)
      promo.value = res.promo ?? null
      plans.value = Array.isArray(res.plans) ? res.plans : []
      loaded.value = true
      lastLoadedAt.value = Date.now()
    } catch {
      // 已有旧数据时保留旧数据不再标失败（页面继续用上一拍）；首次失败由页面给重试
      if (!loaded.value) loadFailed.value = true
    } finally {
      inflight = null
    }
  })()
  return inflight
}

export function useEventsPromo() {
  return { promo, plans, loaded, loadFailed, lastLoadedAt, load }
}
