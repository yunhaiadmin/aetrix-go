<template>
  <div v-if="open" class="tp-mask" @click.self="onMaskClick">
    <div
      ref="sheetRef"
      class="tp-sheet"
      role="dialog"
      aria-modal="true"
      aria-label="账户充值"
      @focusin="onSheetFocusIn"
      @focusout="onSheetFocusOut"
    >
      <!-- 第 1 步：充值前确认（照友站两步充值，2026-12-30 补齐）：
           三条须知 + 5 秒倒计时，读完才能继续；文案按我方口径 -->
      <template v-if="phase === 'notice'">
      <div class="tp-head">
        <h3 class="tp-title">充值前确认 <span class="tp-step">1/2</span></h3>
        <button type="button" class="tp-close" aria-label="关闭" @click="close">
          <X :size="20" />
        </button>
      </div>
      <div class="tp-notices">
        <section class="tp-notice">
          <p class="tp-notice__title">虚拟服务不支持退款</p>
          <p class="tp-notice__body">会员开通后不支持退款，首次使用建议先按月体验，确认能正常播放再大额充值。</p>
        </section>
        <section class="tp-notice">
          <p class="tp-notice__title">线路提示</p>
          <p class="tp-notice__body">
            「国内直连（移动直连）」仅中国移动网络可用；电信、联通用户请选国际线路，不要购买移动直连版。
            不确定选哪条，可以先<RouterLink class="tp-notice__link" to="/game/speedtest" @click="close">测速</RouterLink>再决定。
          </p>
        </section>
        <section class="tp-notice">
          <p class="tp-notice__title">设备与客户端</p>
          <p class="tp-notice__body">
            老旧电视或盒子解码性能不足时可能卡顿、偏色，请先确认设备支持。
            <RouterLink class="tp-notice__link" :to="{ path: '/game/guide', hash: '#supported-clients' }" @click="close">支持的客户端</RouterLink>
          </p>
        </section>
      </div>
      <AxButton
        variant="primary"
        block
        :dark="themeResolved === 'dark'"
        class="tp-confirm"
        :disabled="noticeLeft > 0"
        @click="phase = 'form'"
      >{{ noticeLeft > 0 ? `请仔细阅读（${noticeLeft}s）` : '我已知晓，继续充值' }}</AxButton>
      </template>

      <template v-else-if="phase === 'form'">
      <div class="tp-head">
        <h3 class="tp-title">账户充值 <span v-if="info?.enabled" class="tp-step">2/2</span></h3>
        <button type="button" class="tp-close" aria-label="关闭" @click="close">
          <X :size="20" />
        </button>
      </div>
      <p class="tp-sub">充值前请确认金额，充值后不支持退款。</p>
      <!-- 赠金活动标识：服务端下发生效百分比（期外/关闭为 0 不显示），
           文案走配置（{pct} 替换为生效值），前端不写死活动 -->
      <p v-if="info?.enabled && bonusPct > 0" class="tp-bonus">{{ bonusLabel }}</p>

      <!-- 未开通态：诚实提示，不假接支付 -->
      <template v-if="!info?.enabled">
        <p class="tp-note tp-note--lead">在线充值暂未开通，可以先通过兑换码给余额入账。</p>
        <AxButton variant="primary" block :dark="themeResolved === 'dark'" class="tp-confirm" @click="close">知道了</AxButton>
      </template>

      <template v-else>
        <!-- 余额行（钱包余额由钱包页透传，居中灰字） -->
        <p class="tp-balance">余额 ${{ balance }}</p>

        <!-- 常驻金额行：居中成组（$ + 大号数字），金额唯一来源；
             无边框无底色，输入框就是这行本身（限额全按 info 下发） -->
        <div class="tp-amount-row" :class="{ 'tp-amount-row--pulse': amountPulse }">
          <span class="tp-amount-sign" aria-hidden="true">$</span>
          <input
            ref="amountInputRef"
            v-model="amountText"
            class="tp-amount"
            :class="{ 'tp-amount--dim': hintState !== 'valid' }"
            type="text"
            inputmode="decimal"
            placeholder="1.00"
            autocomplete="off"
            :style="{ width: amountWidthCh + 'ch' }"
            :disabled="submitting"
            aria-label="充值金额（美元）"
            @input="onAmountInput"
          />
        </div>

        <!-- 提示行三态：默认最低额 / 超限红字 / 有效金额折算行；
             数字货币选中时有效态文案：USDT 为「支付 X.XX USDT
             · 另需矿工费」（1:1），其余资产为「按下单时实时价
             折算 · 另需矿工费」（矿工费由付款方钱包承担） -->
        <p v-if="hintState === 'over'" class="tp-hint tp-hint--over" role="alert">
          {{ isCryptoSel ? `单笔充值不能超过 $${info.max_usd_epay}` : `法币单笔充值不能超过 $${info.max_usd_epay}` }}
        </p>
        <p v-else-if="hintState === 'valid'" class="tp-hint">
          <template v-if="isCryptoSel && selectedCrypto?.asset === 'usdt'">支付 {{ payableUsdText }} USDT · 另需矿工费</template>
          <template v-else-if="isCryptoSel">按下单时实时价折算 · 另需矿工费</template>
          <template v-else>≈ ¥{{ payableText }} · 含 {{ feePctText }}% 手续费 · 汇率 {{ rateText }}</template>
          <template v-if="bonusPct > 0"> · 到账 ${{ arrivalText }}（含赠金 ${{ bonusText }}）</template>
        </p>
        <p v-else class="tp-hint">最低充值 ${{ info.min_usd }}</p>

        <!-- 金额档位：打开默认选中第一档 $10；点了把金额填进输入框并收起
             键盘；选中档位（含「自定义」）呈浅灰填充选中态 -->
        <div class="tp-tiers" role="radiogroup" aria-label="充值金额">
          <button
            v-for="t in tiers"
            :key="t"
            type="button"
            class="tp-tier"
            :class="{ 'tp-tier--on': activeTier === t }"
            role="radio"
            :aria-checked="activeTier === t"
            @click="pickTier(t)"
          >${{ t }}</button>
          <button
            type="button"
            class="tp-tier"
            :class="{ 'tp-tier--on': customTierOn }"
            role="radio"
            :aria-checked="activeTier === 'custom'"
            @click="focusCustom"
          >自定义</button>
        </div>

        <!-- 支付通道页签（分段轨道，友站口径）：一轨两段，左
             「法币支付」右「数字货币」，默认停法币；选中段是
             轨道里凸起的实色胶囊、未选中段是轨道底上的裸字；
             仅当服务端下发 crypto_options 时出现，未配置不留
             假入口 -->
        <div v-if="hasCrypto" ref="payTabsRef" class="tp-tabs" role="tablist" aria-label="支付通道">
          <!-- 滑动指示器（微动效线 B）：独立胶囊在轨道内弹性跟随选中页签 -->
          <span
            class="tp-tabs__thumb"
            :class="{ 'tp-tabs__thumb--ready': payThumbReady }"
            :style="{
              width: `${payThumbWidth}px`,
              height: `${payThumbHeight}px`,
              transform: `translate3d(${payThumbX}px, ${payThumbY}px, 0)`,
            }"
            aria-hidden="true"
          ></span>
          <button
            type="button"
            class="tp-tab"
            :class="{ 'tp-tab--on': payTab === 'fiat' }"
            role="tab"
            :aria-selected="payTab === 'fiat'"
            @click="selectTab('fiat')"
          >法币支付</button>
          <button
            type="button"
            class="tp-tab"
            :class="{ 'tp-tab--on': payTab === 'crypto' }"
            role="tab"
            :aria-selected="payTab === 'crypto'"
            @click="selectTab('crypto')"
          >数字货币</button>
        </div>

        <!-- 法币方式（按服务端下发列表渲染）：单选行＝品牌徽标 +
             名称 + radio 圆圈，整行可点 -->
        <template v-if="payTab === 'fiat'">
        <span class="tp-label">支付方式</span>
        <div class="tp-methods" role="radiogroup" aria-label="支付方式">
          <button
            v-for="m in fiatMethods"
            :key="m"
            type="button"
            class="tp-method"
            :class="{ 'tp-method--on': method === m }"
            role="radio"
            :aria-checked="method === m"
            @click="pickFiatMethod(m)"
          >
            <span class="tp-method__radio" aria-hidden="true"></span>
            <PayMethodIcon v-if="m === 'alipay' || m === 'wxpay'" :method="m" />
            <span v-else class="tp-method__badge" :class="`tp-method__badge--${m}`" aria-hidden="true">{{ methodBadge(m) }}</span>
            <span class="tp-method__name">{{ methodLabel(m) }}</span>
            <span class="tp-method__fee">{{ methodFeeText(m) }}</span>
          </button>
        </div>
        </template>

        <!-- 数字货币方式区：先「网络」横排胶囊（带网络品牌
             图标）、再「币种」竖排单选（带币种品牌图标），全部
             按服务端下发的 crypto_options 动态渲染（管理员启用
             哪个就显示哪个）；金额仍填美元，USDT 提示 1:1 应付
             额、其余资产提示按下单时实时价折算，均带「另需矿
             工费」 -->
        <template v-else>
        <span class="tp-label">网络</span>
        <div class="tp-nets">
          <button
            v-for="n in networks"
            :key="n"
            type="button"
            class="tp-net"
            :class="{ 'tp-net--on': selectedNetwork === n }"
            :aria-pressed="selectedNetwork === n"
            @click="selectNetwork(n)"
          >
            <CryptoBrandIcon :icon="n" :size="15" />
            {{ networkLabel(n) }}
          </button>
        </div>
        <span class="tp-label">币种</span>
        <div class="tp-methods" role="radiogroup" aria-label="币种">
          <button
            v-for="o in coinsForNetwork"
            :key="o.type"
            type="button"
            class="tp-method"
            :class="{ 'tp-method--on': method === o.type }"
            role="radio"
            :aria-checked="method === o.type"
            @click="method = o.type"
          >
            <span class="tp-method__radio" aria-hidden="true"></span>
            <CryptoBrandIcon v-if="coinIcon(o.asset)" :icon="coinIcon(o.asset)" />
            <span v-else class="tp-method__badge" :class="`tp-method__badge--${o.asset}`" aria-hidden="true">{{ coinBadge(o.asset) }}</span>
            <span class="tp-method__name">{{ assetLabel(o.asset) }}</span>
            <span class="tp-method__fee">免手续费</span>
          </button>
        </div>
        </template>

        <p v-if="formError" class="tp-err" role="alert">{{ formError }}</p>
        <AxButton
          variant="primary"
          block
          :dark="themeResolved === 'dark'"
          class="tp-confirm tp-confirm--pay"
          :disabled="!canSubmit"
          @click="submit"
        >
          <span v-if="submitting" class="tp-spinner" aria-hidden="true"></span>
          <template v-else>{{ payTab === 'crypto' ? `确认支付 $${payableUsdText || '0.00'}` : '生成支付单' }}</template>
        </AxButton>
      </template>
      </template>
      <!-- 等待屏：与表单共用同一张卡片，同卡片内切换 -->
      <TopupWaiting
        v-else
        :phase="waitPhase"
        :fail-kind="failKind"
        :amount-cny="payCny"
        :amount-unit="payUnit"
        :credit-usd="creditUsd"
        :pay-url="payUrl"
        :deadline-ms="pollDeadlineMs"
        @close="close"
        @retry="retryTopup"
      />
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * TopupSheet —— 在线充值弹窗（钱包批 3，形态照友站 recharge-dialog
 * 录屏逐帧量测口径）：居中弹窗（2026-12-06 用户亲点，原底部浮
 * 卡改居中）；标题「账户充值」+ 退款提示副文；
 * 余额行（居中）+ 常驻金额行（居中成组、打开不自动聚焦、键盘
 * 只在用户点入时起，金额唯一来源），档位 $10/$30/$50/$70，打开默认选中第一档 $10（金额行
 * 强样式 + 折算提示行打开即在），点了把金额填进输入框并收起键盘、
 * 「自定义」只聚焦输入框；选中档位（含金额不等于任一档位时的
 * 「自定义」）呈浅灰填充选中态；提示行三态（最低额 / 超限红字 /
 * ≈¥折算行，居中）；金额区之下是支付通道页签（分段轨道「法币
 * 支付 / 数字货币」：一轨两段、选中段是凸起实色胶囊、未选中
 * 段是轨道底裸字，默认法币，仅服务端下发 crypto_options 时
 * 出现）；法币页签内支付方式按服务端 info 下发列表渲染成单选行
 * （列表上下细线、radio 在左；支付宝/微信用官方品牌图标，其余
 * 方式回落首字徽标）；数字货币页签内先「网络」横排胶囊（带
 * 网络品牌图标）、再「币种」竖排单选（带币种品牌图标），全部
 * 按 crypto_options 动态渲染（管理员启用哪个资产.网络就显示
 * 哪个），USDT 提示行「支付 X.XX USDT · 另需矿工费」（1:1、
 * 免手续费）、其余资产提示「按下单时实时价折算 · 另需矿工
 * 费」；
 * 主钮走正典 AxButton primary，文案法币「生成支付单」、数字
 * 货币「确认支付 $X.XX」（带当前金额，点它生成支付单后跳网
 * 关），提交中只剩转圈。
 * 金额校验、费率、汇率、限额全读 info（钱包信息接口的 topup
 * 块），前端不写死；应付预览与后端同一公式（美元 × 生效汇率 ×
 * (1+费率%)，到分取整），入账以后端订单为准。下单成功后在同卡片内切等待屏
 * （TopupWaiting）：新窗口开支付页（iOS Safari 下 window.open 须在点击手势
 * 同步调用，故先同步开空白页再写地址）、二维码扫码同付、每 3 秒轮询订单状态
 * 到账/失败/10 分钟超时；paid 即停轮询并通知钱包页刷新余额。
 */
import { computed, onUnmounted, ref, watch } from 'vue'
import { RouterLink } from 'vue-router'
import { X } from 'lucide-vue-next'
import { walletApi, type CryptoPayOption, type WalletTopupInfo } from '@/api/wallet'
import { useTheme } from '@/composables/useTheme'
import { useSegSlider } from '@/composables/useSegSlider'
import AxButton from '@/components/ax/AxButton.vue'
import CryptoBrandIcon from '@/components/profile/CryptoBrandIcon.vue'
import PayMethodIcon from '@/components/profile/PayMethodIcon.vue'
import TopupWaiting from '@/components/profile/TopupWaiting.vue'
import '../../styles/traffic-view.css'
import { toUserMessage } from '@/utils/toUserMessage'
import { calcTopupCnyFen, formatFeeBpPct, formatFenText, resolveTopupFeeBp } from '@/utils/topupFee'

const props = defineProps<{
  open: boolean
  info: WalletTopupInfo | null
  /** 当前钱包余额（字符串，两位小数，钱包页透传） */
  balance: string
}>()

const emit = defineEmits<{
  close: []
  /** 到账：带入账美元串，钱包页据此刷新余额与流水 */
  paid: [creditUsd: string]
}>()

const { resolved: themeResolved } = useTheme()

const tiers = [10, 30, 50, 70]
/** 初始即第一档（$10）：弹窗若以 open=true 直接挂载（watch 不触发）
 * 也要是默认选中态；重开时 watch 里同样重置到第一档 */
const amountText = ref(String(tiers[0]))
const amountInputRef = ref<HTMLInputElement | null>(null)
const method = ref('alipay')
const formError = ref('')
const submitting = ref(false)
const sheetRef = ref<HTMLElement | null>(null)
/** 焦点是否落在弹窗内的输入框上（iOS 遮罩误关守卫用，见 onMaskClick） */
const inputFocused = ref(false)

/** 等待屏状态机：form 表单 / waiting 等付款 / paid 到账 / failed 失败 */
type WaitPhase = 'notice' | 'form' | 'waiting' | 'paid' | 'failed'
/** 第 1 步须知倒计时（秒）：打开弹层起 5 秒，读完才能继续 */
const noticeLeft = ref(0)
let noticeTimer: number | null = null
function startNoticeCountdown() {
  stopNoticeCountdown()
  noticeLeft.value = 5
  noticeTimer = window.setInterval(() => {
    noticeLeft.value -= 1
    if (noticeLeft.value <= 0) stopNoticeCountdown()
  }, 1000)
}
function stopNoticeCountdown() {
  if (noticeTimer !== null) {
    window.clearInterval(noticeTimer)
    noticeTimer = null
  }
  if (noticeLeft.value < 0) noticeLeft.value = 0
}
type WaitFailKind = 'failed' | 'expired' | 'timeout'
const phase = ref<WaitPhase>('form')
const failKind = ref<WaitFailKind>('failed')
/** 传给 TopupWaiting 的 phase（表单态不渲染它，'form' 收窄掉） */
const waitPhase = computed<'waiting' | 'paid' | 'failed'>(() =>
  phase.value === 'paid' ? 'paid' : phase.value === 'failed' ? 'failed' : 'waiting')
/** 本次订单：单号 / 应付人民币（下单返回权威值）/ 支付地址 / 到账美元 */
const orderNo = ref('')
const payCny = ref('')
/** 等待屏金额单位：法币单 '¥'、USDT 单 'USDT'、其余数字货币
 * 单 '$'（金额恒为美元额，币额由网关折算不在我方展示） */
const payUnit = ref('¥')
const payUrl = ref('')
const creditUsd = ref('')
/** 轮询：3 秒一轮、10 分钟墙钟截止；组件已卸载/弹窗已关即不启动 */
const POLL_MS = 3000
const POLL_TIMEOUT_MS = 10 * 60 * 1000
const pollTimer = ref<number | null>(null)
let pollDeadline = 0
/** 等待屏实时倒计时用（与 pollDeadline 同值，响应式下发） */
const pollDeadlineMs = ref(0)
let alive = true

function stopPolling() {
  if (pollTimer.value !== null) {
    window.clearInterval(pollTimer.value)
    pollTimer.value = null
  }
  document.removeEventListener('visibilitychange', onVisibilityChange)
}

function onVisibilityChange() {
  if (phase.value !== 'waiting') return
  if (document.hidden) {
    // 切后台只停轮询、不停墙钟截止（10 分钟是网关付款窗口，按墙钟算）
    if (pollTimer.value !== null) {
      window.clearInterval(pollTimer.value)
      pollTimer.value = null
    }
  } else if (pollTimer.value === null) {
    void pollOnce()
    pollTimer.value = window.setInterval((): void => {
      void pollOnce()
    }, POLL_MS)
  }
}

async function pollOnce() {
  if (!orderNo.value || phase.value !== 'waiting') return
  if (Date.now() > pollDeadline) {
    stopPolling()
    failKind.value = 'timeout'
    phase.value = 'failed'
    return
  }
  let order
  try {
    order = await walletApi.getTopupOrder(orderNo.value)
  } catch (e) {
    // 404＝订单找不到了（不该发生，发生了就诚实报错不再等）
    const status = (e as { response?: { status?: number } })?.response?.status
    if (status === 404) {
      stopPolling()
      failKind.value = 'failed'
      phase.value = 'failed'
    }
    // 其余瞬时失败（断网/抖动）等下一轮，不报错、不停轮询
    return
  }
  if (order.status === 'paid') {
    stopPolling()
    // 到账展示含赠金（本金 credit_usd ＋ 赠金快照 bonus_usd_fen）
    const totalFen = order.credit_usd_fen + (order.bonus_usd_fen ?? 0)
    creditUsd.value = (totalFen / 100).toFixed(2)
    phase.value = 'paid'
    emit('paid', creditUsd.value)
  } else if (order.status === 'failed' || order.status === 'expired') {
    stopPolling()
    failKind.value = order.status
    phase.value = 'failed'
  }
  // pending：继续等
}

function startPolling() {
  stopPolling()
  if (!alive || !props.open || !orderNo.value) return
  pollDeadline = Date.now() + POLL_TIMEOUT_MS
  pollDeadlineMs.value = pollDeadline
  pollTimer.value = window.setInterval((): void => {
    void pollOnce()
  }, POLL_MS)
  document.addEventListener('visibilitychange', onVisibilityChange)
}

onUnmounted(() => {
  alive = false
  stopNoticeCountdown()
  stopPolling()
  window.clearTimeout(amountPulseTimer)
  cancelAnimationFrame(amountPulseRaf)
})

/** 当前金额（美分）；输入非法（空/非数字/超两位小数）时为 null */
const usdFen = computed<number | null>(() => {
  const raw = amountText.value.trim()
  if (!/^\d+(\.\d{1,2})?$/.test(raw)) return null
  const v = Number(raw)
  if (!Number.isFinite(v) || v <= 0) return null
  return Math.round(v * 100)
})

/** 输入框宽度（ch）：不用 size 属性（浏览器换算的字符宽带内部余量，
 * 盒子会被撑宽、数字与 $ 之间空出一截）；按内容长度用 ch 定宽紧贴文字。
 * 空时 4ch 容纳 placeholder「1.00」不被裁 */
const amountWidthCh = computed(() =>
  amountText.value.length === 0 ? 4 : Math.max(1, amountText.value.length))

/** 档位高亮：输入金额正好等于某档时亮该档，否则亮「自定义」 */
const activeTier = computed<number | 'custom'>(() => {
  if (usdFen.value !== null && tiers.includes(usdFen.value / 100)) return usdFen.value / 100
  return 'custom'
})



/** method 是否为数字货币 type（命中下发的 crypto_options 任一项） */
function methodIsCrypto(m: string): boolean {
  return (props.info?.crypto_options ?? []).some((o) => o.type === m)
}

type HintState = 'default' | 'over' | 'valid'
const hintState = computed<HintState>(() => {
  const info = props.info
  if (!info || usdFen.value === null) return 'default'
  if (info.max_usd_fen > 0 && usdFen.value > info.max_usd_fen) return 'over'
  // 数字货币不看汇率：金额达最低额即有效（USDT 提示 1:1 应付额、
  // 其余资产提示按下单时实时价折算）
  if (usdFen.value >= info.min_usd_fen && (methodIsCrypto(method.value) || info.usd2cny)) return 'valid'
  return 'default'
})

/** 当前选中支付方式的手续费基点（分渠道 + 小数费率；数字货币恒 0） */
const feeBpSel = computed<number>(() =>
  resolveTopupFeeBp(props.info, method.value, methodIsCrypto(method.value)))
/** 手续费百分比展示文本：整数拆分无浮点毛刺（5.5 就显示 5.5%） */
const feePctText = computed<string>(() => formatFeeBpPct(feeBpSel.value))

/** 应付人民币预览：与后端 computeTopupBp 同一公式（一次取整到分，
 * ROUND_HALF_UP），BigInt 有理数精确计算；费率按当前选中渠道取 */
const payableText = computed<string>(() => {
  const info = props.info
  if (!info?.usd2cny || usdFen.value === null) return ''
  const rate = Number(info.usd2cny)
  if (!(rate > 0)) return ''
  const cnyFen = calcTopupCnyFen(usdFen.value, info.usd2cny, feeBpSel.value)
  return cnyFen === null ? '' : formatFenText(cnyFen)
})

/** 美元额文本（两位小数）：USDT 提示行 1:1 应付额用 */
const payableUsdText = computed<string>(() =>
  usdFen.value === null ? '' : (usdFen.value / 100).toFixed(2))

/** 汇率展示文本（两位小数）：info.usd2cny 是后端下发的原始值，
 * 计算（payableText）仍用原值保精度，上屏只修约——原样直出曾在
 * 生产出现「汇率 6.804012」六位小数 */
const rateText = computed<string>(() => {
  const r = Number(props.info?.usd2cny)
  return r > 0 ? r.toFixed(2) : ''
})

/** 充值赠金：生效百分比与文案全读 info 下发（期外/关闭为 0，
 * 标识与到账提示都不显示）；赠金预览与后端同一口径（本金美分
 * × 百分比、四舍五入到美分），入账以后端订单快照为准 */
const bonusPct = computed<number>(() => props.info?.bonus_pct ?? 0)
const bonusLabel = computed<string>(() => {
  const raw = (props.info?.bonus_label ?? '').trim()
  if (raw) return raw.replace(/\{pct\}/g, String(bonusPct.value))
  return `充值送 ${bonusPct.value}% 赠金`
})
const bonusFen = computed<number>(() =>
  usdFen.value === null || bonusPct.value <= 0
    ? 0
    : Math.round((usdFen.value * bonusPct.value) / 100))
const bonusText = computed<string>(() => (bonusFen.value / 100).toFixed(2))
const arrivalText = computed<string>(() =>
  usdFen.value === null ? '' : ((usdFen.value + bonusFen.value) / 100).toFixed(2))

/** 通道页签与数字货币选项：全部由服务端下发的 crypto_options
 * 驱动（管理员在后台启用哪个「资产.网络」就显示哪个，前端不
 * 写死币种/网络）。当前页签由 method 派生（命中任一 crypto
 * type ⇔ 数字货币），切回法币时恢复上次选中的法币方式 */
const fiatMethods = computed<string[]>(() => props.info?.methods ?? [])
const cryptoOptions = computed<CryptoPayOption[]>(() =>
  props.info?.crypto_options ?? [])
const hasCrypto = computed<boolean>(() => cryptoOptions.value.length > 0)
const selectedCrypto = computed<CryptoPayOption | undefined>(() =>
  cryptoOptions.value.find((o) => o.type === method.value))
const isCryptoSel = computed<boolean>(() => selectedCrypto.value !== undefined)
const payTab = computed<'fiat' | 'crypto'>(() =>
  isCryptoSel.value ? 'crypto' : 'fiat')
const lastFiatMethod = ref('alipay')

/* 支付通道页签滑块（微动效线 B，2026-12-27）：独立弹性胶囊，
   量选中页签位置/尺寸后以 transform + width/height 驱动；
   不改金额校验、手续费与下单链路的任何口径 */
const payTabsRef = ref<HTMLElement | null>(null)
const {
  x: payThumbX,
  y: payThumbY,
  width: payThumbWidth,
  height: payThumbHeight,
  ready: payThumbReady,
} = useSegSlider(payTabsRef, () => payTab.value, '[aria-selected="true"]')

/* 金额档位脉冲（微动效线 B）：点档位填充金额时轻弹性回弹，
   手动输入不触发，避免打字时抖动 */
const amountPulse = ref(false)
let amountPulseTimer = 0
let amountPulseRaf = 0
function pulseAmount(): void {
  amountPulse.value = false
  window.clearTimeout(amountPulseTimer)
  cancelAnimationFrame(amountPulseRaf)
  amountPulseRaf = requestAnimationFrame(() => {
    amountPulseRaf = 0
    amountPulse.value = true
    amountPulseTimer = window.setTimeout(() => {
      amountPulse.value = false
      amountPulseTimer = 0
    }, 380)
  })
}

/** 网络胶囊：下发清单里出现的网络（保序去重）；选中网络决定
 * 币种单选的候选行 */
const networks = computed<string[]>(() => {
  const out: string[] = []
  for (const o of cryptoOptions.value) {
    if (!out.includes(o.network)) out.push(o.network)
  }
  return out
})
const selectedNetwork = ref('')
const coinsForNetwork = computed<CryptoPayOption[]>(() =>
  cryptoOptions.value.filter((o) => o.network === selectedNetwork.value))

function selectTab(tab: 'fiat' | 'crypto') {
  if (tab === 'crypto') {
    if (!isCryptoSel.value) {
      method.value = coinsForNetwork.value[0]?.type
        ?? cryptoOptions.value[0]?.type
        ?? method.value
    }
  } else {
    method.value = fiatMethods.value.includes(lastFiatMethod.value)
      ? lastFiatMethod.value
      : (fiatMethods.value[0] ?? 'alipay')
  }
}

function selectNetwork(n: string) {
  selectedNetwork.value = n
  if (selectedCrypto.value?.network !== n) {
    const first = cryptoOptions.value.find((o) => o.network === n)
    if (first) method.value = first.type
  }
}

function pickFiatMethod(m: string) {
  method.value = m
  lastFiatMethod.value = m
}

/** 资产/网络展示名（仅展示：网关标识 ton 的资产对外名 GRAM，
 * 其余回落大写标识；可用性一律以后端下发清单为准） */
function assetLabel(asset: string): string {
  return { usdt: 'USDT', ton: 'GRAM' }[asset] ?? asset.toUpperCase()
}

function networkLabel(network: string): string {
  return network.toUpperCase()
}

function coinBadge(asset: string): string {
  return asset === 'usdt' ? '₮' : assetLabel(asset).charAt(0)
}

/** 币种品牌图标键：usdt 走泰达币标、ton 资产（对外名 GRAM）
 * 走钻石标；未收录的资产返回空串，单选行回落首字徽标 */
function coinIcon(asset: string): string {
  return asset === 'usdt' ? 'usdt' : asset === 'ton' ? 'gram' : ''
}

const canSubmit = computed(() =>
  !!props.info && usdFen.value !== null && hintState.value !== 'over'
  && usdFen.value >= props.info.min_usd_fen && !submitting.value)

/** 「自定义」胶囊填充态：金额有效且不等于任一档位时才填充；
 * 金额无效（如清空）不填充 */
const customTierOn = computed(() => hintState.value === 'valid' && activeTier.value === 'custom')

watch(
  () => props.open,
  (open) => {
    if (open) {
      // 打开默认选中第一档（$10）：金额行强样式、折算提示行、主钮
      // 可用态都打开即在，不再是空金额＋灰钮＋只有最低额提示的默认态
      amountText.value = String(tiers[0])
      amountPulse.value = false
      formError.value = ''
      inputFocused.value = false
      // 重开即全新一单：阶段回表单、订单状态清掉、轮询停掉
      stopPolling()
      // 两步充值：已开通在线充值时先过须知步，未开通直接表单诚实提示
      if (props.info?.enabled) {
        phase.value = 'notice'
        startNoticeCountdown()
      } else {
        phase.value = 'form'
        stopNoticeCountdown()
        noticeLeft.value = 0
      }
      failKind.value = 'failed'
      orderNo.value = ''
      payCny.value = ''
      payUnit.value = '¥'
      payUrl.value = ''
      creditUsd.value = ''
      const methods = props.info?.methods ?? []
      method.value = methods.includes('alipay')
        ? 'alipay'
        : (methods[0] ?? props.info?.crypto_options?.[0]?.type ?? 'alipay')
      if (!methodIsCrypto(method.value)) lastFiatMethod.value = method.value
      selectedNetwork.value = networks.value[0] ?? ''
      // 打开不自动聚焦金额框：键盘只在用户点「自定义」或点进
      // 输入框时才起（2026-12-06 用户亲点，对齐友站）
    }
  },
)

function methodLabel(m: string): string {
  return { alipay: '支付宝', wxpay: '微信支付', qqpay: 'QQ 钱包', usdt: 'USDT' }[m] ?? m
}

/** 品牌徽标字（回落用）：支付宝/微信走 PayMethodIcon 官方图标，
 * 只有暂无官方图标资源的方式（如 qqpay）才回落到首字徽标 */
function methodBadge(m: string): string {
  return { alipay: '支', wxpay: '微', qqpay: 'Q', usdt: '₮' }[m] ?? m.slice(0, 1).toUpperCase()
}

/** 点档位：把金额填进输入框并收起键盘（友站帧口径） */
function pickTier(t: number) {
  amountText.value = String(t)
  amountInputRef.value?.blur()
  pulseAmount()
}

/** 点「自定义」：只聚焦大输入框（内容由用户自行改/清空） */
function focusCustom() {
  amountInputRef.value?.focus()
}

function close() {
  stopNoticeCountdown()
  stopPolling()
  emit('close')
}

/** 支付方式手续费文案（费率全读 info 下发，与预览同一口径） */
function methodFeeText(m: string): string {
  const bp = resolveTopupFeeBp(props.info, m, false)
  return bp > 0 ? `手续费 ${formatFeeBpPct(bp)}%` : '免手续费'
}

/** 「重新充值」：回表单重下一单，金额保留（用户只用再点一次确认） */
function retryTopup() {
  phase.value = 'form'
  failKind.value = 'failed'
  orderNo.value = ''
  payCny.value = ''
  payUnit.value = '¥'
  payUrl.value = ''
  creditUsd.value = ''
}

/** 金额输入清洗（支付输入口径）：只留数字与最多一个小数点、
 * 小数至多 2 位；usdFen 的正则校验仍作兜底。 */
function onAmountInput(e: Event) {
  const el = e.target as HTMLInputElement
  let v = el.value.replace(/[^\d.]/g, '')
  const dot = v.indexOf('.')
  if (dot >= 0) {
    v = v.slice(0, dot + 1) + v.slice(dot + 1).replace(/\./g, '').slice(0, 2)
  }
  amountText.value = v
  if (el.value !== v) el.value = v
}

function onSheetFocusIn(e: FocusEvent) {
  if ((e.target as HTMLElement | null)?.tagName === 'INPUT') inputFocused.value = true
}

function onSheetFocusOut(e: FocusEvent) {
  const next = e.relatedTarget as HTMLElement | null
  inputFocused.value =
    !!next && next.tagName === 'INPUT' && (sheetRef.value?.contains(next) ?? false)
}

/** 遮罩点击关闭加聚焦守卫：iOS Safari 在 fixed 浮层里聚焦输入框时
 * 点位会错位，点击可能被打到遮罩上误关弹窗（关后键盘残留还会吞掉
 * 下一次点击）；焦点还在输入框里时遮罩点击不关，X 钮照常关。
 * 提交中也不许遮罩关（等下单结果出来再切等待屏）。 */
function onMaskClick() {
  if (inputFocused.value || submitting.value) return
  close()
}

async function submit() {
  if (!canSubmit.value || usdFen.value === null) return
  formError.value = ''
  submitting.value = true
  // iOS Safari：window.open 必须在点击手势里同步调用才不被拦截。
  // 先同步开一个空白页，下单成功后再把支付地址写进去；失败则关掉。
  // （不加 noopener：加了会拿不到窗口句柄、写不进地址。）
  const payWin = window.open('about:blank', '_blank')
  try {
    const res = await walletApi.createTopupOrder({
      amount_usd: (usdFen.value / 100).toFixed(2),
      payment_method: method.value,
    })
    if (payWin && !payWin.closed) payWin.location.href = res.pay_url
    submitting.value = false
    // 组件已卸载（提交中用户关了弹窗）就不切等待屏：支付页已开，
    // 回来走 /wallet?topup=1 的既有落点
    if (!alive || !props.open) return
    payCny.value = res.amount_cny
    payUnit.value = selectedCrypto.value
      ? (selectedCrypto.value.asset === 'usdt' ? 'USDT' : '$')
      : '¥'
    payUrl.value = res.pay_url
    orderNo.value = res.order_no
    phase.value = 'waiting'
    startPolling()
  } catch (e) {
    if (payWin && !payWin.closed) payWin.close()
    formError.value = toUserMessage(e)
    submitting.value = false
  }
}
</script>

<style scoped>
/* 居中实色弹窗（2026-12-06 用户亲点改居中，对齐友站
   recharge-dialog；圆角 16、遮罩黑 50% 沿 2026-11-19 友站录屏
   逐帧量测口径；深色底走我方令牌对应面）。 */
.tp-mask {
  position: fixed;
  inset: 0;
  z-index: 120;
  background: rgba(0, 0, 0, 0.5);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 10px;
  animation: tp-fade-in 0.22s ease both;
}
@keyframes tp-fade-in {
  from { opacity: 0; }
  to { opacity: 1; }
}
.tp-sheet {
  width: 100%;
  max-width: 420px;
  max-height: 88vh;
  overflow-y: auto;
  background: var(--ax-d-surface-raised);
  border: 1px solid var(--ax-glass-border);
  border-radius: 16px;
  padding: 22px 22px calc(16px + env(safe-area-inset-bottom, 0px));
  color: var(--tq-fg);
  box-shadow: var(--ax-shadow-modal);
  animation: tp-pop-in 0.28s cubic-bezier(0.32, 0.72, 0.28, 1) both;
}
html[data-theme='light'] .tp-sheet {
  background: var(--ax-l-surface);
  border-color: var(--ax-glass-border-l);
}
@keyframes tp-pop-in {
  from { transform: scale(0.96); opacity: 0; }
  to { transform: scale(1); opacity: 1; }
}
@media (prefers-reduced-motion: reduce) {
  .tp-mask, .tp-sheet { animation: none; }
  .tp-spinner { animation-duration: 1.6s; }
  .tp-tabs__thumb,
  .tp-tab,
  .tp-tier,
  .tp-net,
  .tp-method,
  .tp-method__radio,
  .tp-method__radio::after { transition: none !important; }
  .tp-amount-row--pulse,
  .tp-tier--on { animation: none !important; }
  .tp-tab:active,
  .tp-tier:active,
  .tp-net:active,
  .tp-method:active { transform: none; }
}

.tp-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
}
.tp-title { margin: 0; font-size: 24px; font-weight: 800; }
.tp-step {
  font-size: 13px;
  font-weight: 600;
  color: var(--tq-dim);
  vertical-align: 2px;
}
/* 第 1 步须知卡 */
.tp-notices {
  display: flex;
  flex-direction: column;
  gap: 10px;
  margin-top: 16px;
}
.tp-notice {
  padding: 14px 16px;
  border-radius: 16px;
  border: 1px solid var(--tq-border);
  background: var(--tq-card);
}
.tp-notice__title { margin: 0; font-size: 15px; font-weight: 700; }
.tp-notice__body {
  margin: 5px 0 0;
  font-size: 13.5px;
  line-height: 1.65;
  color: var(--tq-dim);
}
.tp-notice__link {
  color: inherit;
  font-weight: 600;
  text-decoration: underline;
  text-underline-offset: 3px;
}
.tp-method__fee {
  flex: none;
  font-size: 12.5px;
  color: var(--tq-dim);
  font-variant-numeric: tabular-nums;
}
.tp-close {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 34px;
  height: 34px;
  border-radius: 50%;
  border: none;
  background: transparent;
  color: var(--tq-dim);
  cursor: pointer;
}
.tp-sub { margin: 8px 0 0; font-size: 13.5px; line-height: 1.6; color: var(--tq-dim); }

/* 赠金活动标识：居中胶囊（实色底＋细边，与档位选中态同令牌） */
.tp-bonus {
  margin: 10px auto 0;
  width: fit-content;
  max-width: 100%;
  padding: 5px 14px;
  border-radius: 999px;
  border: 1px solid var(--tq-border);
  background: var(--tq-seg-on);
  font-size: 13px;
  font-weight: 700;
  text-align: center;
}

.tp-balance { margin: 14px 0 0; font-size: 12px; text-align: center; color: var(--tq-dim); }

/* 金额行：居中成组、无边框无底色（友站帧口径）；$ 灰 20/700，
   数字 36/800，无效（0/低于最低/超限）时数字变灰 */
.tp-amount-row {
  display: flex;
  align-items: baseline;
  justify-content: center;
  gap: 5px;
  margin-top: 10px;
  transform-origin: 50% 60%;
  will-change: transform;
}
/* 点档位填充金额时的轻弹性脉冲（微动效线 B，手动输入不触发） */
.tp-amount-row--pulse { animation: tp-amount-pop 0.36s var(--ax-ease-spring); }
@keyframes tp-amount-pop {
  0% { transform: scale(0.95); opacity: 0.72; }
  55% { transform: scale(1.03); opacity: 1; }
  100% { transform: scale(1); opacity: 1; }
}
.tp-amount-sign { font-size: 20px; font-weight: 700; color: var(--tq-dim); }
.tp-amount {
  min-width: 0;
  padding: 0;
  border: none;
  background: transparent;
  color: inherit;
  font-family: inherit;
  /* mobile.css 移动端有 input{font-size:16px !important} 防 iOS 聚焦缩放，
     该规则只要求 ≥16px，本处 36px 本就满足，但会被它压小，故带 !important 覆盖 */
  font-size: 36px !important;
  font-weight: 800;
  text-align: center;
  outline: none;
  transition: color 0.2s ease;
}
.tp-amount--dim { color: var(--tq-dim); }
.tp-amount::placeholder { color: var(--tq-dim); }

/* 字号 14：参照图提示行字形墨高实测 ≈13 CSS px、按本站 12px 字
   墨高 11 校准推得 ≈14px（推定值，量法见本单回传） */
.tp-hint { margin: 8px 0 0; font-size: 14px; text-align: center; color: var(--tq-dim); }
.tp-hint--over { color: #f87171; }
html[data-theme='light'] .tp-hint--over { color: #dc2626; }

/* 档位胶囊：整行高 ≈43、白底细边全圆角；选中态浅灰填充——
   数字档位在金额正好等于该档时亮，「自定义」在金额有效且不等于
   任一档位时亮 */
.tp-tiers { display: flex; gap: 8px; margin-top: 16px; }
.tp-tier {
  flex: 1;
  padding: 11px 0;
  border-radius: 999px;
  border: 1px solid var(--tq-border);
  background: var(--tq-card);
  color: inherit;
  font-family: inherit;
  font-size: 15px;
  font-weight: 650;
  cursor: pointer;
  white-space: nowrap;
  -webkit-tap-highlight-color: transparent;
  /* 微动效线 B：按压 squash & stretch，选中态轻弹簧回弹 */
  transition:
    transform 0.24s var(--ax-ease-spring),
    background-color 0.2s ease,
    border-color 0.2s ease;
  will-change: transform;
}
.tp-tier:active { transform: scale(0.93, 0.9); }
html[data-theme='light'] .tp-tier { background: #ffffff; }
.tp-tier--on {
  background: var(--tq-seg-on);
  animation: tp-tier-pop 0.36s var(--ax-ease-spring);
}
html[data-theme='light'] .tp-tier--on { background: rgba(17, 17, 20, 0.07); }
@keyframes tp-tier-pop {
  0% { transform: scale(0.94, 0.9); }
  60% { transform: scale(1.04, 1.05); }
  100% { transform: scale(1, 1); }
}

.tp-label {
  display: block;
  font-size: 13px;
  font-weight: 600;
  color: var(--tq-dim);
  margin: 16px 0 8px;
}
/* 支付通道页签：分段轨道（友站口径，与购流量弹窗 .tq-tabs 同
   形态、同令牌、同数值）：轨道底 --tq-seg＋内距 3px，选中段是
   凸起实色胶囊（--tq-seg-on＋--tq-seg-on-edge 描边＋
   --ax-shadow-tab），未选中段是轨道底上的裸字（透明底、
   opacity 0.65）。浅色下轨道浅灰、胶囊纯白，选中天然可见，
   旧独立胶囊形态的浅色覆盖（白胶囊贴白面板不可见）随之删除；
   微动效线 B（2026-12-27）：改为独立弹性胶囊滑块（.tp-tabs__thumb）
   在轨道内 transform 滑动，未选中段仍是轨道底裸字 */
.tp-tabs {
  position: relative;
  display: flex;
  gap: 4px;
  margin-top: 18px;
  background: var(--tq-seg);
  border-radius: 999px;
  padding: 3px;
  isolation: isolate;
}
/* 滑动指示器（微动效线 B）：独立胶囊，transform + 实测尺寸驱动，
   spring-soft 轻微过冲回弹；未量到选中项前不可见 */
.tp-tabs__thumb {
  position: absolute;
  left: 0;
  top: 0;
  z-index: 0;
  box-sizing: border-box;
  border-radius: 999px;
  background: var(--tq-seg-on);
  border: 1px solid var(--tq-seg-on-edge);
  box-shadow: var(--ax-shadow-tab);
  pointer-events: none;
  opacity: 0;
  /* 流畅度（2027-01-01）：width 不可合成，will-change 只留 transform，免无谓占合成层内存 */
  will-change: transform;
  transition:
    transform 0.34s var(--ax-ease-spring-soft),
    width 0.34s var(--ax-ease-spring-soft),
    height 0.2s ease,
    opacity 0.16s ease;
}
.tp-tabs__thumb--ready { opacity: 1; }
.tp-tab {
  position: relative;
  z-index: 1;
  flex: 1;
  /* 中和全局 mobile.css 的 button{min-height:44px}（同 .tq-tab 口径） */
  min-height: 38px;
  padding: 7px 0;
  border-radius: 999px;
  border: 1px solid transparent;
  background: transparent;
  color: inherit;
  font: inherit;
  font-size: 13.5px;
  font-weight: 600;
  opacity: 0.65;
  cursor: pointer;
  -webkit-tap-highlight-color: transparent;
  transition: opacity 0.18s ease, transform 0.2s var(--ax-ease-spring);
}
.tp-tab:active { transform: scale(0.96); }
.tp-tab--on { opacity: 1; }

/* 数字货币网络胶囊：独立胶囊横排、不等分，图标＋文字 */
.tp-nets {
  display: flex;
  gap: 8px;
  flex-wrap: wrap;
}
.tp-net {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  /* 图标＋文字间距与图标尺寸：站内 nav-link 配方（14px 字＋
     15px 图标＋6px 间距），图标约与文字同高、居左 */
  gap: 6px;
  padding: 8px 18px;
  border-radius: 999px;
  border: 1px solid var(--tq-border);
  background: var(--tq-card);
  color: var(--tq-fg);
  font: inherit;
  font-size: 13px;
  font-weight: 600;
  cursor: pointer;
  -webkit-tap-highlight-color: transparent;
  transition: transform 0.22s var(--ax-ease-spring), background-color 0.18s ease;
}
.tp-net:active { transform: scale(0.94); }
/* 选中态只加深填充、边框保留（与档位胶囊 .tp-tier--on 同口径）。
   2026-12-06 生产实证的真因有两层，缺一不可：
   ① .tp-net--on 把边框设 transparent，选中胶囊在白面板上轮廓
      消失，看起来反而不如带边框的未选中胶囊像按钮；
   ② 浅色覆盖原先写成 :global(html[...]) .tp-net 形态，构建产物
      里类名被吞、规则只命中 html 元素本身，浅色覆盖从未生效——
      浅色下选中实际吃的是 --tq-seg-on 纯白填充＋无边框，完全
      隐形。用户点 TON 后状态与币种列表都已切换、高亮看不出移
      动，误报「网络点不动」。
   故浅色覆盖改与 .tp-tier 完全同写法（普通后代选择器，构建后
   正常带 scope 落到胶囊上），且选中不再清边框。 */
.tp-net--on {
  background: var(--tq-seg-on);
}
html[data-theme='light'] .tp-net { border-color: var(--line); }
/* 浅色选中态：不用纯白的 --tq-seg-on，改与档位胶囊浅色选中态
   同一填充；边框保留上方 --line，不再清掉 */
html[data-theme='light'] .tp-net--on {
  background: rgba(17, 17, 20, 0.07);
}

/* 支付方式单选行：列表上下各一条细线，行高 54；左 radio 圆 +
   品牌首字徽标 + 名称，整行可点；选中只看 radio、不变底色字重 */
.tp-methods {
  border-top: 1px solid var(--tq-border);
  border-bottom: 1px solid var(--tq-border);
}
.tp-method {
  display: flex;
  align-items: center;
  gap: 12px;
  width: 100%;
  height: 54px;
  padding: 0 4px;
  border: none;
  background: transparent;
  color: inherit;
  font-family: inherit;
  font-size: 15.5px;
  font-weight: 500;
  text-align: left;
  cursor: pointer;
  -webkit-tap-highlight-color: transparent;
  transition: transform 0.2s var(--ax-ease-spring);
}
.tp-method:active { transform: scale(0.985); }
.tp-method__badge {
  flex: none;
  width: 24px;
  height: 24px;
  border-radius: 7px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  background: #8a8f98;
  color: #fff;
  font-size: 12px;
  font-weight: 700;
}
.tp-method__badge--alipay { background: #1677ff; }
.tp-method__badge--wxpay { background: #07c160; }
.tp-method__badge--qqpay { background: #12b7f5; }
/* USDT 品牌绿 */
.tp-method__badge--usdt { background: #26a17b; }
.tp-method__name { flex: 1; min-width: 0; }
.tp-method__radio {
  position: relative;
  flex: none;
  width: 18px;
  height: 18px;
  border-radius: 50%;
  border: 1.5px solid var(--tq-dim);
  transition: border-color 0.2s ease;
}
.tp-method__radio::after {
  content: "";
  position: absolute;
  inset: 3px;
  border-radius: 50%;
  transform: scale(0);
  transition: transform 0.28s var(--ax-ease-spring);
}
.tp-method--on .tp-method__radio { border-color: var(--tq-fg); }
.tp-method--on .tp-method__radio::after { background: var(--tq-fg); transform: scale(1); }

.tp-err { margin: 12px 0 0; font-size: 13px; color: #f87171; }
html[data-theme='light'] .tp-err { color: #dc2626; }
/* 主钮本体走正典 AxButton（玻璃栈＋全局 ::before 彩虹环），本类只管它在
   卡片里的间距；注意：AxButton 浅色 primary 的彩虹环已于 2026-12-09
   走全局 ::before 环切修复（旧 background 简写首层颜色值属无效声明、
   整条丢弃，环从未生效；见 AxButton.vue）；移动端确认钮仍保留 2px
   局部补环（友站实测核心约 2px，粗于全局 1.5px 令牌值）＋淡黄底，
   见下方媒体查询内 scoped 补环；桌面端该钮走全局环。 */
.tp-confirm {
  margin-top: 20px;
}
/* 提交中：只剩居中转圈（AxButton 禁用态自带变淡，环色随当前文字色） */
.tp-spinner {
  width: 15px;
  height: 15px;
  border-radius: 50%;
  border: 2px solid rgba(140, 140, 150, 0.35);
  border-top-color: currentColor;
  animation: tp-spin 0.7s linear infinite;
  flex: none;
}
@keyframes tp-spin {
  to { transform: rotate(360deg); }
}
.tp-note { margin: 12px 0 0; font-size: 12.5px; line-height: 1.6; color: var(--tq-dim); }
.tp-note--lead { margin-top: 14px; font-size: 13.5px; }

/* 移动端底部弹出层（2026-12-08 批 B 第 13 项）：居中对话框 → 白色底部
   弹出层（约 375 宽、顶圆角 25）；桌面端保持居中对话框 */
@media (max-width: 768px) {
  .tp-mask {
    align-items: flex-end;
    padding: 0;
  }
  .tp-sheet {
    width: min(480px, calc(100% - 18px));
    max-width: 480px;
    margin: 0 auto;
    max-height: 92dvh;
    border-radius: 25px 25px 0 0;
    animation: tp-sheet-up 0.28s cubic-bezier(0.32, 0.72, 0.28, 1) both;
    /* 钮底到 sheet 底：友站约 25px（f0050：钮底 681.7、sheet 底 706.3）；
       底 padding 24px＋1px 底边＝25px（原 16px＋1px＝17px） */
    padding-bottom: calc(24px + env(safe-area-inset-bottom, 0px));
  }
  /* 确认钮（移动端，2026-12-09 照友站 f0050–f0052 实测）：
     友站钮约 324×48、全宽、文案约 16px、彩虹边核心约 2px、
     淡黄底（左 #f6e9d4 渐淡至右 #ebf9fc，中行实测）；
     高 48px 与全宽由 AxButton md＋block 已满足，不动；
     环用 ::before 环切（与 .ov-btn--primary 同法），不用 background
     简写（首层颜色值会被浏览器判无效丢弃，即本钮彩虹缺失的根因）；
     :not(:disabled) 让禁用态仍走 AxButton 灰底＋变淡，不抢它的样式；
     淡黄底与环只限浅色主题，深色仍走 AxButton 深色 primary 原样。 */
  .tp-sheet .ax-btn.tp-confirm--pay {
    position: relative;
    font-size: 16px;
  }
  html[data-theme='light'] .tp-sheet .ax-btn.tp-confirm--pay:not(:disabled) {
    background-color: #ffffff;
    background-image: linear-gradient(100deg, #f6e9d4 0%, #f6e9d4 44%, #f1f4ec 50%, #ebf9fc 56%, #ebf9fc 100%);
  }
  html[data-theme='light'] .tp-sheet .ax-btn.tp-confirm--pay:not(:disabled)::before {
    content: "";
    position: absolute;
    inset: 0;
    border-radius: inherit;
    padding: 2px;
    background: var(--ax-rainbow);
    -webkit-mask: linear-gradient(#fff 0 0) content-box, linear-gradient(#fff 0 0);
    -webkit-mask-composite: xor;
    mask: linear-gradient(#fff 0 0) content-box, linear-gradient(#fff 0 0);
    mask-composite: exclude;
    pointer-events: none;
  }
  /* 金额胶囊约 62×45（flex 均分，375 宽下约 60×45） */
  .tp-tier { padding: 12px 0; }
}
@keyframes tp-sheet-up {
  from { transform: translateY(24px); opacity: 0; }
  to { transform: translateY(0); opacity: 1; }
}
</style>
