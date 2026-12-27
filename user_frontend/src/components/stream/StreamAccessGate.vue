<script setup lang="ts">
/**
 * StreamAccessGate —— 片库面「未开通 / 无片库权限」访问门禁页（2026-12-27）。
 *
 * 起因（用户 12-27 真机截图）：未开通账号在概览（「未开通」）点「前往流媒体」，
 * 一路进了 /library 与 /media，接口全 401，详情页只报「登录已过期，请重新登录
 * 后继续」+「重试」死循环；底部还浮着毫无用处的片库五页签底栏，回不到概览去开通。
 *
 * 现在 StreamShell 在账号卡 view_permission.granted=false（未开通/无权限）时
 * 不再渲染片库内容与底栏，改出本门禁页：
 * - 按真实订阅状态说清楚是「未开通」还是「已到期」，给对应主按钮
 *   （立即开通 / 续费订阅 → /game/account/subscribe）与「返回概览」出口；
 * - 活动期（跨年年卡季）顺带给出活动入口胶囊（组件自隐，未开启不占位）；
 * - 「刷新权限」可重拉账号卡（购买订阅后或缓存未更新时当场自愈）。
 */
import { computed, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { Crown, RefreshCw } from 'lucide-vue-next'
import EventsEntryCapsule from '@/components/ax/EventsEntryCapsule.vue'
import { refreshEmbyAccessCard } from '@/api/emby'
import { useSubscriptionStore } from '@/stores/subscription'
import { useUserStore } from '@/stores/user'
import { primaryPlanCta } from '@/utils/subscriptionCta'

const userStore = useUserStore()
const subStore = useSubscriptionStore()

const displayName = computed(() => userStore.user?.username || '当前账号')
const rechecking = ref(false)

const copy = computed(() => {
  if (!subStore.loaded) {
    return {
      title: '正在确认订阅状态…',
      desc: '稍等片刻，正在确认当前账号的片库访问权限。',
      cta: '',
    }
  }
  if (subStore.activeSub) {
    return {
      title: '片库权限还没就绪',
      desc: '当前账号已有生效中的订阅，但片库权限暂未同步。点下方「刷新权限」或稍后再试。',
      cta: '刷新权限',
    }
  }
  if (subStore.expiredSub) {
    return {
      title: '会员已到期',
      desc: '会员已到期，续费后即可继续浏览片库、查看影片详情和播放。',
      cta: primaryPlanCta({ active: false, expired: true, hasHistory: true }),
    }
  }
  return {
    title: '开通订阅，解锁片库',
    desc: `${displayName.value} 还没有开通订阅。开通后即可浏览片库、查看影片详情和播放。`,
    cta: primaryPlanCta({ active: false, expired: false, hasHistory: subStore.subscriptions.length > 0 }),
  }
})

async function onCta() {
  if (rechecking.value) return
  rechecking.value = true
  try {
    await refreshEmbyAccessCard()
  } finally {
    rechecking.value = false
  }
}

onMounted(() => {
  void subStore.ensureLoaded()
})
</script>

<template>
  <section class="stream-gate" role="alert" aria-live="polite">
    <div class="stream-gate__card">
      <span class="stream-gate__badge" aria-hidden="true"><Crown :size="26" /></span>
      <h1 class="stream-gate__title">{{ copy.title }}</h1>
      <p class="stream-gate__desc">{{ copy.desc }}</p>
      <EventsEntryCapsule class="stream-gate__promo" />
      <div v-if="subStore.loaded" class="stream-gate__actions">
        <RouterLink
          v-if="copy.cta !== '刷新权限'"
          class="stream-gate__cta"
          to="/game/account/subscribe"
        >
          {{ copy.cta }}
        </RouterLink>
        <button
          v-else
          type="button"
          class="stream-gate__cta"
          :disabled="rechecking"
          @click="onCta"
        >
          <RefreshCw :size="16" aria-hidden="true" />
          {{ rechecking ? '正在刷新…' : copy.cta }}
        </button>
        <RouterLink class="stream-gate__ghost" to="/game/account">返回概览</RouterLink>
      </div>
      <button
        v-if="subStore.loaded && copy.cta !== '刷新权限'"
        type="button"
        class="stream-gate__recheck"
        :disabled="rechecking"
        @click="onCta"
      >
        {{ rechecking ? '正在刷新权限…' : '已开通订阅？刷新权限' }}
      </button>
    </div>
  </section>
</template>

<style scoped>
/* 片库面色板 C 令牌（.stream-scope 内），浅深两态自动跟随 data-stream-theme */
.stream-gate {
  position: relative;
  z-index: 1;
  min-height: 100vh;
  min-height: 100dvh;
  display: flex;
  align-items: center;
  justify-content: center;
  box-sizing: border-box;
  padding: calc(env(safe-area-inset-top, 0px) + 96px) 20px calc(env(safe-area-inset-bottom, 0px) + 56px);
}
.stream-gate__card {
  width: 100%;
  max-width: 420px;
  box-sizing: border-box;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
  padding: 30px 22px 22px;
  border-radius: 24px;
  border: 1px solid var(--ax-s-border);
  background: var(--ax-s-card);
  box-shadow: var(--ax-s-shadow-pill);
  text-align: center;
  color: var(--ax-s-text);
  font-family: var(--ax-font-sans);
}
.stream-gate__badge {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 56px;
  height: 56px;
  border-radius: 50%;
  background: var(--ax-s-card-soft);
  color: var(--ax-s-text);
}
.stream-gate__title {
  margin: 4px 0 0;
  font-size: 21px;
  font-weight: var(--ax-fw-bold);
  line-height: 1.3;
  letter-spacing: -0.02em;
}
.stream-gate__desc {
  margin: 0;
  max-width: 300px;
  font-size: 14px;
  line-height: 1.6;
  color: var(--ax-s-text-2);
}
.stream-gate__promo {
  margin-top: 4px;
}
.stream-gate__actions {
  width: 100%;
  display: flex;
  flex-direction: column;
  gap: 10px;
  margin-top: 8px;
}
.stream-gate__cta,
.stream-gate__ghost {
  box-sizing: border-box;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  width: 100%;
  height: 48px;
  border-radius: 24px;
  font-size: 15px;
  font-weight: var(--ax-fw-semibold);
  font-family: inherit;
  text-decoration: none;
  cursor: pointer;
}
.stream-gate__cta {
  border: none;
  background: var(--ax-s-text);
  color: var(--ax-s-bg);
}
.stream-gate__cta:disabled {
  opacity: 0.6;
  cursor: default;
}
.stream-gate__ghost {
  border: 1px solid var(--ax-s-border);
  background: var(--ax-s-pill-active-bg);
  color: var(--ax-s-text);
}
.stream-gate__recheck {
  margin-top: 2px;
  padding: 6px 10px;
  border: none;
  background: transparent;
  color: var(--ax-s-text-2);
  font-size: 13px;
  font-family: inherit;
  text-decoration: underline;
  text-underline-offset: 3px;
  cursor: pointer;
}
.stream-gate__recheck:disabled {
  opacity: 0.6;
  cursor: default;
}
@media (max-width: 767px) {
  .stream-gate {
    align-items: flex-start;
    padding-top: calc(env(safe-area-inset-top, 0px) + 84px);
  }
}
</style>
