<script setup lang="ts">
/**
 * 官网定价（ax 换皮批 1）——说明书逐页对照表第 19 行、第 5 节③
 * 深色营销面外壳（悬浮胶囊导航 + 定价 Hero）+ 与站内订阅共用的单选对比表组件
 * （AxPlanCompare，官网版去掉结算栏，按钮「立即开通」跳登录后订阅）。
 * 深化（2026-12-30 #8）：官网定价与站内订阅页同口径——线路分段
 * （国际线路 / 国内直连，大类与价格倍率取 plans 接口 line_categories）、
 * 四档显示名与年付 11 个月价均交由 AxPlanCompare 按线路渲染；
 * 套餐与价格全部走公开接口 paymentApi.plans() 实时读取，不写死任何价格。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { Check } from 'lucide-vue-next'
import AxNavPill, { type AxNavItem } from '@/components/ax/AxNavPill.vue'
import AxPlanCompare from '@/components/ax/AxPlanCompare.vue'
import { paymentApi, type SubscriptionPlan } from '@/api/economy'
import { branding } from '@/composables/useBranding'

const router = useRouter()

const navItems: AxNavItem[] = [
  { key: 'home', label: '首页' },
  { key: 'pricing', label: '定价' },
  { key: 'login', label: '登录' },
]
function onNav(key: string) {
  if (key === 'home') router.push('/welcome')
  else if (key === 'login') router.push('/login')
}
function goRegister() {
  router.push({ path: '/login', query: { mode: 'register' } })
}

const loading = ref(true)
const failed = ref(false)
const plans = ref<SubscriptionPlan[]>([])
const plansEnabled = ref(true)
/** 可购买线路大类（plans 接口 line_categories）：国内直连停用期间分段自动消失 */
const lineCategories = ref<{ category: string; name: string; price_multiplier?: number }[]>([])
const selectedLine = ref('')

const lineOptions = computed(() => {
  const cats = (lineCategories.value || []).filter((c) => c && c.category)
  // 分段顺序照站内订阅页：国内直连在左、国际线路在右
  const rank = (g: string) => (g === '国内直连' ? 0 : g === '国际线路' ? 1 : 2)
  return [...cats].sort((a, b) => rank(a.category) - rank(b.category))
})
watch(lineOptions, (opts) => {
  if (!opts.some((o) => o.category === selectedLine.value)) {
    // 默认国际线路（与站内默认选套餐声明线路一致），没有则取首个分段
    selectedLine.value = (opts.find((o) => o.category === '国际线路') ?? opts[0])?.category ?? ''
  }
}, { immediate: true })
const lineMultiplier = computed(() => {
  const hit = lineOptions.value.find((o) => o.category === selectedLine.value)
  const m = hit?.price_multiplier
  return typeof m === 'number' && Number.isFinite(m) && m > 0 ? m : 1
})

async function loadPlans() {
  loading.value = true
  failed.value = false
  try {
    const res = await paymentApi.plans()
    plans.value = res.plans || []
    plansEnabled.value = res.enabled !== false
    lineCategories.value = res.line_categories ?? []
  } catch {
    failed.value = true
  } finally {
    loading.value = false
  }
}
onMounted(loadPlans)

function onSelectPlan(_plan: SubscriptionPlan) {
  // 官网版无结算栏：开通动作回站内订阅页完成（未登录先登录）
  router.push('/login')
}

const includes = ['多设备同步观看', '无广告干扰', '4K · HDR 规格支持', '片库持续更新', '求片与追剧']
const faqs = [
  {
    q: '套餐怎么开通？',
    a: '注册账号并登录后，在站内订阅页选择线路与套餐即可开通。官网价格由同一套餐配置实时读取，与站内同源、价格一致；年付按 11 个月月价计价。',
  },
  {
    q: '国际线路和国内直连有什么区别？',
    a: '国际线路面向全球访问，电信、联通与海外网络推荐使用；国内直连仅中国移动网络可用，直连服务器不用挂梯子，价格按线路倍率上浮（现行为国际线路的 1.5 倍，以上方切换线路后的实时价格为准）。',
  },
  {
    q: '支持哪些客户端？',
    a: 'Emby 官方客户端与 Infuse 等第三方播放器均可接入，手机、电视、电脑都支持，观看进度多端同步。',
  },
  {
    q: '可以几台设备同时看？',
    a: '同播路数按所选套餐的权益约定，见上方套餐规格；不同套餐档位不同，选购时留意对比表中的说明。',
  },
  {
    q: '价格以后会变吗？',
    a: '本页价格与站内订阅页同源、实时读取后台套餐配置，线路倍率与年付优惠同步生效；已开通的订阅在有效期内不受调价影响。',
  },
]
const year = new Date().getFullYear()
</script>

<template>
  <div class="pricing">
    <div class="pricing-nav">
      <AxNavPill
        :items="navItems"
        active-key="pricing"
        :brand="branding.site_name"
        brand-sub="SERVICE"
        cta-text="立即加入"
        theme-follow
        @select="onNav"
        @cta="goRegister"
      />
    </div>

    <header class="pricing-hero">
      <p class="eyebrow eyebrow--center">PRICING</p>
      <h1 class="pricing-title">简单透明的定价</h1>
      <p class="pricing-sub">一份订阅，全部设备通用。免费注册即可浏览片库，开通订阅后开始观看。</p>
    </header>

    <main class="pricing-main">
      <div v-if="loading" class="pricing-state" role="status">
        <span class="spinner" aria-hidden="true" />
        <span>正在加载…</span>
      </div>

      <div v-else-if="failed" class="pricing-state">
        <p>套餐加载失败，稍后再试。</p>
        <button type="button" class="retry-btn" @click="loadPlans">重试</button>
      </div>

      <div v-else-if="!plansEnabled || plans.length === 0" class="pricing-note">
        <h2 class="pricing-note-title">套餐暂未上架</h2>
        <p class="pricing-note-text">订阅套餐正在准备中，稍后再来看看；已注册用户可先免费浏览片库。</p>
      </div>

      <template v-else>
        <!-- 线路分段（2026-12-30）：大类与倍率取接口 line_categories，
             两线以上才出分段（停用/旧后端不出），价格随切换实时重算 -->
        <div v-if="lineOptions.length > 1" class="pricing-lines" role="tablist" aria-label="选择线路">
          <button
            v-for="opt in lineOptions"
            :key="opt.category"
            type="button"
            role="tab"
            class="pricing-lines__item"
            :class="{ 'pricing-lines__item--on': opt.category === selectedLine }"
            :aria-selected="opt.category === selectedLine"
            @click="selectedLine = opt.category"
          >{{ opt.category }}</button>
        </div>
        <p v-if="selectedLine === '国内直连'" class="pricing-line-tip">
          国内直连仅中国移动网络可用，直连服务器不用挂梯子；电信、联通用户请选国际线路。
        </p>
        <p v-else-if="selectedLine === '国际线路'" class="pricing-line-tip">
          国际线路面向全球访问，电信、联通及海外网络推荐使用。
        </p>

        <AxPlanCompare
          :plans="plans"
          :line-group="selectedLine"
          :price-multiplier="lineMultiplier"
          cta-text="立即开通"
          @select="onSelectPlan"
        />
        <p class="pricing-billing-note">年付按 11 个月月价计价（等于送 1 个月）；月价随所选线路按倍率实时计算。</p>

        <p class="pricing-includes-title">所有套餐都包含</p>
        <ul class="pricing-includes">
          <li v-for="item in includes" :key="item">
            <Check :size="16" class="includes-check" aria-hidden="true" />{{ item }}
          </li>
        </ul>
      </template>

      <section class="pricing-faq">
        <h2 class="faq-title">常见问题</h2>
        <article v-for="f in faqs" :key="f.q" class="faq-card">
          <h3 class="faq-q">{{ f.q }}</h3>
          <p class="faq-a">{{ f.a }}</p>
        </article>
      </section>

      <section class="pricing-team">
        <div>
          <h2 class="team-title">团体与更多方案</h2>
          <p class="team-text">多人共用或有特殊需求？注册后联系管理员，获取适合你的方案。</p>
        </div>
        <RouterLink to="/login" class="team-btn">联系开通</RouterLink>
      </section>
    </main>

    <footer class="pricing-foot">
      <span>© {{ year }} {{ branding.site_name }} · 自建 Emby 影视服务平台</span>
      <span class="pricing-foot-links">
        <RouterLink to="/welcome">首页</RouterLink>
        <RouterLink to="/privacy">隐私政策</RouterLink>
        <RouterLink to="/login">登录</RouterLink>
      </span>
    </footer>
  </div>
</template>

<style scoped>
/* 全页跟随用户主题（D5-01 核销）：原站定价页不强制深色，根用 bg-canvas 主题令牌，
   只有落地页 data-force-dark。此前写死「上深下浅」与原站不符，改主题翻转变量。 */
/* --p-* 主题别名定义在 styles/ax-tokens.css（令牌契约只认被引入样式表里的定义）。 */
.pricing {
  min-height: 100vh;
  background: var(--ax-d-bg);
  color: var(--p-text);
  font-family: var(--ax-font-sans);
}
:root[data-theme='light'] .pricing {
  /* 顶部 250px 淡彩虹洗色（友站定价页实测三色：粉 rgb(249,227,222)／薄荷 rgb(222,242,237)／
     淡紫白 rgb(252,251,254)，顶部最浓、250px 处溶入页底白；横向三色＋纵向淡出两层叠加）。
     深色态无洗色（友站实测为浅色页），保持原底色。 */
  background:
    linear-gradient(180deg, rgba(252, 251, 254, 0) 0%, var(--ax-l-bg) 250px),
    linear-gradient(90deg, rgb(249, 227, 222) 0%, rgb(222, 242, 237) 50%, rgb(252, 251, 254) 100%);
  background-size: 100% 250px, 100% 250px;
  background-repeat: no-repeat;
  background-color: var(--ax-l-bg);
}
.pricing-nav {
  position: fixed;
  top: 0;
  left: 0;
  right: 0;
  z-index: 50;
  /* standalone 下胶囊导航整体让位状态栏（普通 Safari env 为 0） */
  padding-top: env(safe-area-inset-top, 0px);
}
.eyebrow {
  margin: 0 0 18px;
  font-size: var(--ax-fs-aux);
  font-weight: var(--ax-fw-semibold);
  letter-spacing: var(--ax-ls-eyebrow);
  text-transform: uppercase;
  color: var(--p-text-2);
}
.eyebrow--center { text-align: center; }

.pricing-hero {
  padding: 150px 28px 54px;
  text-align: center;
  animation: ax-blur-in var(--ax-dur-hero) var(--ax-ease-pop);
}
.pricing-title {
  margin: 0 0 16px;
  font-family: var(--ax-font-display);
  font-size: clamp(40px, 5.6vw, 68px);
  font-weight: var(--ax-fw-black);
  line-height: 1.1;
}
.pricing-sub {
  margin: 0 auto;
  max-width: 560px;
  font-size: var(--ax-fs-lead);
  line-height: var(--ax-lh-body);
  color: var(--p-text-2);
}

/* 定价主体：与 Hero 同一画布（跟随主题），卡片走主题表面色 */
.pricing-main {
  color: var(--p-text);
  padding: 56px 28px 84px;
}
.pricing-state {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 12px;
  min-height: 210px;
  font-size: var(--ax-fs-body);
  color: var(--p-text-2);
}
.spinner {
  width: 20px;
  height: 20px;
  border-radius: 50%;
  border: 2px solid var(--p-border);
  border-top-color: var(--p-text-2);
  animation: ax-spin 0.8s linear infinite;
}
.retry-btn {
  height: 38px;
  padding: 0 18px;
  border: var(--ax-border-w) solid var(--p-border);
  border-radius: var(--ax-radius-pill);
  background: var(--p-surface);
  color: var(--p-text);
  font: inherit;
  font-size: var(--ax-fs-caption);
  font-weight: var(--ax-fw-semibold);
  cursor: pointer;
}
.pricing-note {
  max-width: 680px;
  margin: 0 auto;
  padding: 34px 32px;
  text-align: center;
  /* 深色主题下改琥珀暗玻璃（原浅黄实块在深底上成贴片）；浅色主题恢复浅黄块 */
  background: rgba(245, 158, 11, 0.1);
  border: var(--ax-border-w) solid rgba(245, 158, 11, 0.35);
  border-radius: var(--ax-radius-card-sm);
}
:root[data-theme='light'] .pricing-note {
  background: var(--ax-warn-bg-2);
  border-color: var(--ax-warn-bg);
}
.pricing-note-title {
  margin: 0 0 10px;
  font-family: var(--ax-font-display);
  font-size: var(--ax-fs-h3);
  font-weight: var(--ax-fw-extrabold);
  color: var(--p-warn);
}
.pricing-note-text {
  margin: 0;
  font-size: var(--ax-fs-body);
  line-height: var(--ax-lh-body);
  color: var(--p-warn);
}

.pricing-includes-title {
  margin: 54px 0 18px;
  text-align: center;
  font-family: var(--ax-font-display);
  font-size: var(--ax-fs-title);
  font-weight: var(--ax-fw-bold);
}

/* 线路切换（2026-12-30 #8）：与站内订阅页同形（国内直连 / 国际线路） */
.pricing-lines {
  display: flex;
  gap: 2px;
  width: fit-content;
  max-width: 100%;
  margin: 0 auto 20px;
  padding: 3px;
  border-radius: var(--ax-radius-pill);
  background: var(--p-surface);
  border: 1px solid var(--p-border);
}
.pricing-lines__item {
  border: none;
  background: transparent;
  padding: 7px 18px;
  border-radius: var(--ax-radius-pill);
  font-family: var(--ax-font-sans);
  font-size: var(--ax-fs-caption);
  font-weight: var(--ax-fw-semibold);
  color: var(--p-text-2);
  cursor: pointer;
}
.pricing-lines__item--on {
  /* 选中段反色胶囊（浅色：黑底白字；深色：白底黑字），与站内订阅页分段同口径 */
  background: var(--p-text);
  color: var(--p-surface);
  box-shadow: var(--ax-shadow-soft);
}
.pricing-line-tip {
  max-width: 560px;
  margin: -8px auto 22px;
  text-align: center;
  font-size: var(--ax-fs-caption);
  line-height: 1.6;
  color: var(--p-text-2);
}
.pricing-billing-note {
  margin: 18px auto 0;
  text-align: center;
  font-size: var(--ax-fs-aux);
  color: var(--p-text-2);
}
.pricing-includes {
  list-style: none;
  display: flex;
  justify-content: center;
  gap: 14px 30px;
  flex-wrap: wrap;
  margin: 0 auto;
  padding: 0;
  max-width: var(--ax-container-pricing);
  font-size: var(--ax-fs-body);
}
.pricing-includes li {
  display: inline-flex;
  align-items: center;
  gap: 7px;
}
.includes-check { color: var(--ax-success); }

/* FAQ：单列展开式（原站口径） */
.pricing-faq {
  max-width: 680px;
  margin: 76px auto 0;
}
.faq-title {
  margin: 0 0 26px;
  text-align: center;
  font-family: var(--ax-font-display);
  font-size: var(--ax-fs-h2);
  font-weight: var(--ax-fw-extrabold);
}
.faq-card {
  background: var(--p-surface);
  border: var(--ax-border-w) solid var(--p-border);
  border-radius: var(--ax-radius-card-sm);
  padding: 28px;
  margin-bottom: 16px;
}
.faq-q {
  margin: 0 0 8px;
  font-family: var(--ax-font-display);
  font-size: 17px;
  font-weight: var(--ax-fw-bold);
}
.faq-a {
  margin: 0;
  font-size: var(--ax-fs-body);
  line-height: 1.7;
  color: var(--p-text-2);
}

/* 团体横条 */
.pricing-team {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 24px;
  flex-wrap: wrap;
  max-width: var(--ax-container-pricing);
  margin: 56px auto 0;
  padding: 28px 30px;
  background: var(--p-surface);
  border: var(--ax-border-w) solid var(--p-border);
  border-radius: var(--ax-radius-card);
}
.team-title {
  margin: 0 0 6px;
  font-family: var(--ax-font-display);
  font-size: 20px;
  font-weight: var(--ax-fw-bold);
}
.team-text {
  margin: 0;
  font-size: var(--ax-fs-body);
  color: var(--p-text-2);
}
.team-btn {
  display: inline-flex;
  align-items: center;
  height: 44px;
  padding: 0 24px;
  border: var(--ax-border-w) solid var(--p-border);
  border-radius: var(--ax-radius-pill);
  background: var(--p-surface);
  color: var(--p-text);
  font-size: var(--ax-fs-body);
  font-weight: var(--ax-fw-semibold);
  text-decoration: none;
  white-space: nowrap;
}

.pricing-foot {
  display: flex;
  justify-content: space-between;
  gap: 16px;
  flex-wrap: wrap;
  max-width: var(--ax-container-marketing);
  margin: 0 auto;
  padding: 22px 28px 30px;
  font-size: var(--ax-fs-aux);
  color: var(--p-text-2);
}
.pricing-foot-links {
  display: inline-flex;
  gap: 22px;
}
.pricing-foot-links a {
  color: var(--p-text-2);
  text-decoration: none;
}
.pricing-foot-links a:hover { color: var(--p-text); }

@media (prefers-reduced-motion: reduce) {
  .pricing-hero { animation: none; }
  .spinner { animation-duration: 1.6s; }
}
</style>
