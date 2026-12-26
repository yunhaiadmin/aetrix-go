<template>
  <!-- 活动中心（/user/events）：桌面经闸门并入用户中心统一壳，手机端透传 app 形态 -->
  <AxAccountShellGate>
    <div ref="pageEl" class="ev-page">
      <div class="ev-inner">
        <!-- 活动态读取失败（首次加载）：给重试，不假装「没有活动」 -->
        <section v-if="showError" class="ev-state" role="alert">
          <CircleAlert :size="24" aria-hidden="true" />
          <p class="ev-state__text">活动信息加载失败，请稍后重试。</p>
          <button type="button" class="ev-retry" @click="reload">重新加载</button>
        </section>

        <!-- 活动态 / 订阅态未落定：只给中性占位，不先渲染任何结论 -->
        <section v-else-if="!ready" class="ev-state" role="status" aria-live="polite">
          <p class="ev-state__text">正在读取你的权益…</p>
        </section>

        <template v-else>
          <!-- ==================== 限时活动：跨年年卡季 ==================== -->
          <template v-if="promoLive">
            <!-- 主视觉 -->
            <section class="ev-hero" aria-label="跨年年卡季">
              <div class="ev-hero__fx" aria-hidden="true">
                <i class="ev-curtain ev-curtain--l"></i>
                <i class="ev-curtain ev-curtain--r"></i>
                <i class="ev-grain"></i>
                <i class="ev-strip"></i>
              </div>

              <div class="ev-hero__grid">
                <div class="ev-hero__main">
                  <p class="ev-eyebrow">
                    <span class="ev-eyebrow__dot" aria-hidden="true"></span>
                    {{ yearFrom }} → {{ yearTo }} · 跨年年卡季
                  </p>
                  <h1 class="ev-title">
                    陪你看过 <span class="ev-title__year">{{ yearFrom }}</span>，<br />
                    再一起看进 <span class="ev-title__to">{{ yearTo }}</span>。
                  </h1>
                  <p class="ev-sub">
                    跨年限时开启：年卡直加 <b>{{ promoState.annualDays }}</b> 天，到期 30 天内续费或送
                    <b>{{ promoState.returnDays }}</b> 天，邀好友首次付费双方各得
                    <b>{{ promoState.inviteDays }}</b> 天。
                  </p>

                  <!-- 倒计时（只读后端真实 end；无 end 时不给倒计时）：翻牌时刻表 -->
                  <div v-if="countdown" class="ev-count" data-ev-glow aria-label="距活动收官倒计时">
                    <p class="ev-count__label">
                      <Clock :size="13" aria-hidden="true" /> 距活动收官还有
                    </p>
                    <div class="ev-count__row" role="timer" aria-live="off">
                      <div class="ev-count__unit ev-count__unit--days">
                        <div class="ev-count__plate">
                          <b :key="`d-${countdown.days}`">{{ pad2(countdown.days) }}</b>
                        </div>
                        <span class="ev-count__cap">天</span>
                      </div>
                      <i class="ev-count__colon" aria-hidden="true"><b></b><b></b></i>
                      <div class="ev-count__unit">
                        <div class="ev-count__plate">
                          <b :key="`h-${countdown.hours}`">{{ pad2(countdown.hours) }}</b>
                        </div>
                        <span class="ev-count__cap">时</span>
                      </div>
                      <i class="ev-count__colon" aria-hidden="true"><b></b><b></b></i>
                      <div class="ev-count__unit">
                        <div class="ev-count__plate">
                          <b :key="`m-${countdown.mins}`">{{ pad2(countdown.mins) }}</b>
                        </div>
                        <span class="ev-count__cap">分</span>
                      </div>
                      <i class="ev-count__colon" aria-hidden="true"><b></b><b></b></i>
                      <div class="ev-count__unit ev-count__unit--sec">
                        <div class="ev-count__plate">
                          <b :key="`s-${countdown.secs}`">{{ pad2(countdown.secs) }}</b>
                        </div>
                        <span class="ev-count__cap">秒</span>
                      </div>
                    </div>
                    <p class="ev-count__until">活动截至 {{ promoState.endLabel }}（北京时间）</p>
                  </div>
                  <p v-else class="ev-count__open">
                    <span class="ev-eyebrow__dot" aria-hidden="true"></span> 活动进行中
                  </p>

                  <div class="ev-hero__cta">
                    <RouterLink class="ev-cta ev-cta--prism" to="/game/account/subscribe" data-ev-glow>
                      <span>{{ heroCtaText }}</span>
                      <ArrowRight :size="18" aria-hidden="true" />
                    </RouterLink>
                    <RouterLink class="ev-cta ev-cta--glass" to="/game/account/invite">
                      <UserPlus :size="17" aria-hidden="true" />
                      <span>邀好友 双方 +{{ promoState.inviteDays }} 天</span>
                    </RouterLink>
                  </div>
                </div>

                <!-- 跨年票根：算账钩子（价格只从真实套餐目录算，读不到就回落总天数） -->
                <aside class="ev-ticket" data-ev-glow aria-label="跨年加赠一览">
                  <div class="ev-ticket__top">
                    <span class="ev-ticket__tag"><Ticket :size="13" aria-hidden="true" /> CROSS-YEAR PASS</span>
                    <span class="ev-ticket__no">{{ yearFrom }} / {{ yearTo }}</span>
                  </div>
                  <div class="ev-ticket__hero">
                    <span class="ev-ticket__plus">+</span>
                    <span class="ev-ticket__num">{{ leadBonus.days }}</span>
                    <span class="ev-ticket__unit">天</span>
                  </div>
                  <p class="ev-ticket__cap">{{ leadBonus.cap }}</p>
                  <div class="ev-ticket__perf" aria-hidden="true"></div>
                  <dl class="ev-ticket__rows">
                    <div class="ev-ticket__row">
                      <dt>折合每天</dt>
                      <dd v-if="annualValue">低至 {{ annualValue.perDayText }}</dd>
                      <dd v-else>{{ annualTotalDays }} 天</dd>
                    </div>
                    <div v-if="annualValue" class="ev-ticket__row">
                      <dt>{{ annualValue.name }} 年卡</dt>
                      <dd>${{ moneyText(annualValue.annualPrice) }}</dd>
                    </div>
                    <div v-else class="ev-ticket__row">
                      <dt>年卡总天数</dt>
                      <dd>{{ annualTotalDays }} 天</dd>
                    </div>
                    <div class="ev-ticket__row">
                      <dt>回归续费礼</dt>
                      <dd>+{{ promoState.returnDays }} 天</dd>
                    </div>
                    <div class="ev-ticket__row">
                      <dt>邀请好友</dt>
                      <dd>双方 +{{ promoState.inviteDays }} 天</dd>
                    </div>
                  </dl>
                  <div class="ev-ticket__foot">
                    <p class="ev-ticket__fine">年卡按 11 个月价计费 · 年卡礼与回归礼不叠加，取高发放</p>
                    <div class="ev-ticket__code" aria-hidden="true"><i></i></div>
                  </div>
                </aside>
              </div>
            </section>

            <!-- 你的专属权益卡（千人千面，纯真实状态计算） -->
            <section class="ev-persona" :class="`ev-persona--${persona.kind}`" data-ev-glow aria-label="你的专属权益">
              <div class="ev-persona__top">
                <span class="ev-persona__badge">
                  <component :is="personaIcon" :size="14" aria-hidden="true" />
                  {{ personaCopy.tag }}
                </span>
                <span v-if="personaCopy.dateLabel && !showExpiryRail" class="ev-persona__date">
                  新到期日 <b>{{ personaCopy.dateLabel }}</b>
                </span>
              </div>
              <h2 class="ev-persona__title">{{ personaCopy.title }}</h2>
              <p class="ev-persona__line">{{ personaCopy.line }}</p>
              <p v-if="personaCopy.note" class="ev-persona__note">{{ personaCopy.note }}</p>

              <!-- 有有效会员且算出新到期日：把「现在 → 续年卡后」画成一条到期轨迹 -->
              <div v-if="showExpiryRail" class="ev-rail">
                <div class="ev-rail__node">
                  <span class="ev-rail__cap">当前有效期至</span>
                  <b class="ev-rail__date">{{ persona.activeEndLabel }}</b>
                </div>
                <div class="ev-rail__link" aria-hidden="true">
                  <i class="ev-rail__line"></i>
                  <span class="ev-rail__chip">+{{ 365 + promoState.annualDays }} 天</span>
                  <i class="ev-rail__line"></i>
                </div>
                <div class="ev-rail__node ev-rail__node--next">
                  <span class="ev-rail__cap">续年卡后新到期日</span>
                  <b class="ev-rail__date">{{ personaCopy.dateLabel }}</b>
                </div>
              </div>

              <div class="ev-persona__foot">
                <RouterLink class="ev-linkbtn" to="/game/account/subscribe">
                  <span>{{ personaCopy.cta }}</span>
                  <ArrowRight :size="15" aria-hidden="true" />
                </RouterLink>
                <span v-if="persona.kind === 'member' && persona.activeEndLabel && !showExpiryRail" class="ev-persona__until">
                  当前有效期至 {{ persona.activeEndLabel }}
                </span>
              </div>
            </section>

            <!-- 任务 / 奖励账本 Bento 矩阵 -->
            <div class="ev-grid">
              <!-- 跨年年卡礼 -->
              <article class="ev-card ev-card--annual" data-ev-glow>
                <div class="ev-card__head">
                  <span class="ev-card__icon ev-card__icon--gold"><CalendarDays :size="17" aria-hidden="true" /></span>
                  <span class="ev-card__chip ev-card__chip--live">
                    <i aria-hidden="true"></i> 活动进行中
                  </span>
                </div>
                <h3 class="ev-card__title">跨年年卡礼</h3>
                <p class="ev-card__value">年卡直加 <b>+{{ promoState.annualDays }}</b> 天</p>
                <p class="ev-card__desc">
                  12 个月年付额外加赠 {{ promoState.annualDays }} 天，年卡共 {{ annualTotalDays }} 天；年付按 11 个月价计费。
                </p>
                <p class="ev-card__meta">
                  <template v-if="annualValue">
                    {{ annualValue.name }} 年卡 ${{ moneyText(annualValue.annualPrice) }} ÷ {{ annualValue.totalDays }} 天 ≈
                    {{ annualValue.perDayText }}/天
                  </template>
                  <template v-else>共 {{ annualTotalDays }} 天（365 + {{ promoState.annualDays }}）</template>
                </p>
                <div class="ev-card__actions">
                  <RouterLink class="ev-pill ev-pill--prism" to="/game/account/subscribe">
                    <span>去看年卡</span>
                    <ArrowRight :size="15" aria-hidden="true" />
                  </RouterLink>
                  <span v-if="promoState.endLabel" class="ev-card__hint">截至 {{ promoState.endLabel }}</span>
                </div>
              </article>

              <!-- 回归续费礼 -->
              <article class="ev-card ev-card--return" :class="`ev-card--return-${persona.returnState}`" data-ev-glow>
                <div class="ev-card__head">
                  <span class="ev-card__icon ev-card__icon--coral"><RotateCcw :size="17" aria-hidden="true" /></span>
                  <span class="ev-card__chip" :class="returnChip.cls">{{ returnChip.text }}</span>
                </div>
                <h3 class="ev-card__title">回归续费礼</h3>
                <p class="ev-card__value">任意档 <b>+{{ promoState.returnDays }}</b> 天</p>
                <p class="ev-card__desc">{{ returnCopy }}</p>
                <p class="ev-card__meta">到期 30 天内续费有效 · 活动期每人仅 1 次 · 与年卡礼不叠加，取高发放</p>
              </article>

              <!-- 邀请好友礼 -->
              <article class="ev-card ev-card--invite" data-ev-glow>
                <div class="ev-card__head">
                  <span class="ev-card__icon ev-card__icon--cyan"><UserPlus :size="17" aria-hidden="true" /></span>
                  <span v-if="invitedCount > 0" class="ev-card__chip ev-card__chip--soft">已邀请 {{ invitedCount }} 位</span>
                  <span v-else class="ev-card__chip ev-card__chip--soft">邀好友同享</span>
                </div>
                <h3 class="ev-card__title">邀请好友礼</h3>
                <p class="ev-card__value">双方各 <b>+{{ promoState.inviteDays }}</b> 天</p>
                <p class="ev-card__desc">
                  好友通过你的邀请链接注册并首次付费开通，你和好友各得 {{ promoState.inviteDays }} 天；你若无有效订阅，会收到一张
                  {{ promoState.inviteDays }} 天兑换码。同一被邀请人只触发一次。
                </p>
                <p v-if="inviteCode" class="ev-card__meta">
                  邀请码 <b class="ev-mono">{{ inviteCode }}</b>
                  <template v-if="totalRebate > 0"> · 累计返利 ${{ totalRebate.toFixed(2) }}</template>
                </p>
                <div class="ev-card__actions">
                  <AxCopyButton
                    class="ev-pill ev-pill--prism"
                    :text="inviteLink"
                    label="邀请链接"
                    done-text="已复制"
                    :icon-size="15"
                    :disabled="!inviteLink"
                  >
                    <span>复制邀请链接</span>
                  </AxCopyButton>
                  <RouterLink class="ev-pill ev-pill--glass" to="/game/account/invite">
                    <span>邀请页</span>
                    <ArrowUpRight :size="15" aria-hidden="true" />
                  </RouterLink>
                </div>
              </article>

              <!-- 兑换码 / 充值加赠 -->
              <article class="ev-card ev-card--wallet" data-ev-glow>
                <div class="ev-card__head">
                  <span class="ev-card__icon ev-card__icon--violet"><Wallet :size="17" aria-hidden="true" /></span>
                  <span class="ev-card__chip ev-card__chip--soft">即时入账</span>
                </div>
                <h3 class="ev-card__title">兑换码 · 充值</h3>
                <p class="ev-card__value">{{ walletHeadline }}</p>
                <p class="ev-card__desc">
                  <template v-if="topupBonusPct > 0">
                    在线充值当前加赠 {{ topupBonusPct }}%；兑换码兑换后即时存入余额，可用于订阅与流量。
                  </template>
                  <template v-else>
                    好友分享的兑换码兑换后即时存入余额，可用于购买订阅与流量；余额也可做成礼品卡送人。
                  </template>
                </p>
                <div class="ev-card__actions">
                  <RouterLink class="ev-pill ev-pill--glass" to="/wallet">
                    <span>输入兑换码</span>
                    <ArrowRight :size="15" aria-hidden="true" />
                  </RouterLink>
                  <RouterLink class="ev-pill ev-pill--glass" to="/wallet">
                    <span>去充值</span>
                    <ArrowUpRight :size="15" aria-hidden="true" />
                  </RouterLink>
                </div>
              </article>
            </div>
          </template>

          <!-- ==================== 常驻福利中心（活动未开启 / 已结束） ==================== -->
          <template v-else>
            <section class="ev-hero ev-hero--calm" aria-label="福利中心">
              <div class="ev-hero__fx" aria-hidden="true">
                <i class="ev-curtain ev-curtain--r"></i>
                <i class="ev-grain"></i>
                <i class="ev-strip"></i>
              </div>
              <div class="ev-hero__grid">
                <div class="ev-hero__main">
                  <p class="ev-eyebrow">
                    <span class="ev-eyebrow__dot" aria-hidden="true"></span>
                    AETRIX · 福利中心
                  </p>
                  <h1 class="ev-title">每一份实惠，<br />都长期有效。</h1>
                  <p class="ev-sub">
                    当前没有进行中的限时活动。这里汇总你账户里随时可用的长期权益：邀请好友、兑换码与会员套餐。
                  </p>
                  <div class="ev-hero__cta">
                    <RouterLink class="ev-cta ev-cta--prism" to="/game/account/invite" data-ev-glow>
                      <span>邀请好友</span>
                      <ArrowRight :size="18" aria-hidden="true" />
                    </RouterLink>
                    <RouterLink class="ev-cta ev-cta--glass" to="/wallet">
                      <Wallet :size="17" aria-hidden="true" />
                      <span>我的钱包</span>
                    </RouterLink>
                  </div>
                </div>
                <aside class="ev-ticket ev-ticket--calm" data-ev-glow aria-label="长期权益一览">
                  <div class="ev-ticket__top">
                    <span class="ev-ticket__tag"><Sparkles :size="13" aria-hidden="true" /> ALWAYS ON</span>
                    <span class="ev-ticket__no">AETRIX</span>
                  </div>
                  <p class="ev-ticket__calm-title">长期权益</p>
                  <dl class="ev-ticket__rows">
                    <div class="ev-ticket__row">
                      <dt>邀请好友</dt>
                      <dd>{{ inviteRuleShort }}</dd>
                    </div>
                    <div class="ev-ticket__row">
                      <dt>兑换码 / 充值</dt>
                      <dd>即时入账，余额可购订阅与流量</dd>
                    </div>
                    <div class="ev-ticket__row">
                      <dt>会员套餐</dt>
                      <dd>按月或按年订阅，随时续费升级</dd>
                    </div>
                  </dl>
                  <div class="ev-ticket__foot">
                    <p class="ev-ticket__fine">限时活动开启后，本页会自动切换为活动主场</p>
                  </div>
                </aside>
              </div>
            </section>

            <div class="ev-grid ev-grid--calm">
              <article class="ev-card ev-card--invite" data-ev-glow>
                <div class="ev-card__head">
                  <span class="ev-card__icon ev-card__icon--cyan"><UserPlus :size="17" aria-hidden="true" /></span>
                  <span class="ev-card__chip ev-card__chip--soft">长期有效</span>
                </div>
                <h3 class="ev-card__title">邀请好友</h3>
                <p class="ev-card__value">{{ invitedCount > 0 ? `已邀请 ${invitedCount} 位好友` : '邀好友，享返利' }}</p>
                <p class="ev-card__desc">
                  <template v-if="rebatePercent > 0">
                    好友通过你的邀请链接注册并充值后，返利自动计入余额。<template v-if="welfareDays > 0">也可以生成试用邀请码，送好友 {{ welfareDays }} 天试用。</template>
                  </template>
                  <template v-else-if="welfareDays > 0">可以生成试用邀请码，送好友 {{ welfareDays }} 天试用。</template>
                  <template v-else>邀请返利当前未开启，去邀请页查看最新规则。</template>
                </p>
                <p v-if="inviteCode" class="ev-card__meta">
                  邀请码 <b class="ev-mono">{{ inviteCode }}</b>
                  <template v-if="totalRebate > 0"> · 累计返利 ${{ totalRebate.toFixed(2) }}</template>
                </p>
                <div class="ev-card__actions">
                  <AxCopyButton
                    class="ev-pill ev-pill--prism"
                    :text="inviteLink"
                    label="邀请链接"
                    done-text="已复制"
                    :icon-size="15"
                    :disabled="!inviteLink"
                  >
                    <span>复制邀请链接</span>
                  </AxCopyButton>
                  <RouterLink class="ev-pill ev-pill--glass" to="/game/account/invite">
                    <span>邀请页</span>
                    <ArrowUpRight :size="15" aria-hidden="true" />
                  </RouterLink>
                </div>
              </article>

              <article class="ev-card ev-card--wallet" data-ev-glow>
                <div class="ev-card__head">
                  <span class="ev-card__icon ev-card__icon--violet"><Wallet :size="17" aria-hidden="true" /></span>
                  <span class="ev-card__chip ev-card__chip--soft">长期有效</span>
                </div>
                <h3 class="ev-card__title">兑换码 · 钱包</h3>
                <p class="ev-card__value">{{ walletHeadline }}</p>
                <p class="ev-card__desc">
                  兑换码兑换后即时存入余额，可用于购买订阅与流量；余额也可做成礼品卡送人。
                  <template v-if="topupBonusPct > 0">在线充值当前另加赠 {{ topupBonusPct }}%。</template>
                </p>
                <div class="ev-card__actions">
                  <RouterLink class="ev-pill ev-pill--glass" to="/wallet">
                    <span>打开钱包</span>
                    <ArrowRight :size="15" aria-hidden="true" />
                  </RouterLink>
                </div>
              </article>

              <article class="ev-card ev-card--plans" data-ev-glow>
                <div class="ev-card__head">
                  <span class="ev-card__icon ev-card__icon--gold"><Crown :size="17" aria-hidden="true" /></span>
                  <span class="ev-card__chip ev-card__chip--soft">长期有效</span>
                </div>
                <h3 class="ev-card__title">会员套餐</h3>
                <p class="ev-card__value">{{ plansHeadline }}</p>
                <p class="ev-card__desc">按月或按年订阅，随时续费或升级；当前生效的订阅与有效期以账户概览为准。</p>
                <div class="ev-card__actions">
                  <RouterLink class="ev-pill ev-pill--glass" to="/game/account/subscribe">
                    <span>查看套餐</span>
                    <ArrowRight :size="15" aria-hidden="true" />
                  </RouterLink>
                </div>
              </article>
            </div>
          </template>

          <p class="ev-footnote">
            以上权益与加赠天数以支付完成后的实际订阅有效期为准；活动信息实时读取自服务端配置。
          </p>
        </template>
      </div>
    </div>
  </AxAccountShellGate>
</template>

<script setup lang="ts">
/**
 * 活动中心（/user/events）—— Aetrix 用户端跨年年卡季主场 + 常驻福利中心。
 *
 * 数据全部来自已有真实接口，零编造福利 / 零假数据：
 *  - GET /api/user/economy/payment/plans：promo（active / 三项加赠天数 / end）与
 *    plans（年卡每天折算：月价 × 11 ÷（365 + 加赠天数））；
 *  - GET /api/user/subscriptions（经 useSubscriptionStore）：身份判定与当前到期日；
 *  - GET /api/user/invite/my-code：邀请码、已邀请人数、累计返利；
 *  - GET /api/user/wallet：余额、充值加赠（topup.bonus_pct）。
 *
 * 活动未开启 / 窗口外 / 配置异常（resolvePromo fail-closed）→ 切换常驻福利中心：
 * 不出现倒计时、不出现任何限时加赠文案。
 * 倒计时每秒走一拍，走完即自动回落到福利中心；卸载时清掉定时器。
 */
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import {
  ArrowRight, ArrowUpRight, CalendarDays, CircleAlert, Clock, Crown, RotateCcw,
  Sparkles, Ticket, UserPlus, Wallet,
  type LucideIcon,
} from 'lucide-vue-next'
import AxAccountShellGate from '@/components/ax/AxAccountShellGate.vue'
import AxCopyButton from '@/components/ax/AxCopyButton.vue'
import { inviteApi, type MyInviteInfo } from '@/api/economy'
import { walletApi, type WalletInfo } from '@/api/wallet'
import { useSubscriptionStore } from '@/stores/subscription'
import { useEventsPromo } from '@/composables/useEventsPromo'
import {
  cheapestAnnualValue, countdownParts, derivePersona, extendExpiry, resolvePromo,
} from '@/utils/eventsPromo'

const subStore = useSubscriptionStore()
const { promo, plans, loaded, loadFailed, load } = useEventsPromo()

const nowMs = ref(Date.now())
let tick: ReturnType<typeof setInterval> | undefined

const inviteInfo = ref<MyInviteInfo | null>(null)
const wallet = ref<WalletInfo | null>(null)

/* ---------- 活动态（fail-closed） ---------- */
const promoState = computed(() => resolvePromo(promo.value, nowMs.value))
/** 活动真开启且至少有一项真实加赠（全 0 配置时不假装办活动） */
const promoLive = computed(
  () =>
    promoState.value.active &&
    (promoState.value.annualDays > 0 ||
      promoState.value.returnDays > 0 ||
      promoState.value.inviteDays > 0),
)
const countdown = computed(() =>
  promoLive.value ? countdownParts(promoState.value.endMs, nowMs.value) : null,
)

const ready = computed(() => loaded.value && subStore.loaded)
const showError = computed(() => !loaded.value && loadFailed.value)

function pad2(n: number): string {
  return String(n).padStart(2, '0')
}
function expiryAgoText(days: number | null): string {
  if (days == null || days <= 0) return '今天到期'
  return `第 ${days} 天`
}
function moneyText(n: number): string {
  return Number.isInteger(n) ? String(n) : n.toFixed(2)
}

/* 跨年文案的两个年份：取活动结束年（上海时间）与上一年；无结束时间时用当前年 */
const yearTo = computed(() => {
  const base = promoState.value.endMs ?? nowMs.value
  return new Date(base + 8 * 3600 * 1000).getUTCFullYear()
})
const yearFrom = computed(() => yearTo.value - 1)

/* ---------- 用户身份与专属权益 ---------- */
const persona = computed(() => derivePersona(subStore.subscriptions, nowMs.value))

const annualValue = computed(() => cheapestAnnualValue(plans.value, promoState.value.annualDays))
const annualTotalDays = computed(() => 365 + promoState.value.annualDays)
// 有效会员同档续费年卡：到期日顺延 365 天（年卡本金）+ 活动加赠天数（与后端
// grantSubscription 的 active.EndDate.AddDate(0,0,days) 同口径）
const newExpiry = computed(() =>
  persona.value.activeSub && promoState.value.annualDays > 0
    ? extendExpiry(persona.value.activeEndMs, 365 + promoState.value.annualDays)
    : null,
)

const personaIcon = computed<LucideIcon>(() => {
  if (persona.value.kind === 'member') return Crown
  if (persona.value.kind === 'return') return RotateCcw
  return Sparkles
})

interface PersonaCopy {
  tag: string
  title: string
  line: string
  note: string
  cta: string
  dateLabel: string
}

const personaCopy = computed<PersonaCopy>(() => {
  const p = persona.value
  const st = promoState.value
  const a = st.annualDays
  const r = st.returnDays
  const i = st.inviteDays
  const daysLeft = Number(p.activeSub?.days_left ?? 0)

  if (p.kind === 'member') {
    const end = p.activeEndLabel
    const newEnd = newExpiry.value?.label ?? ''
    if (p.expiringSoon) {
      return {
        tag: '会员即将到期',
        title: `到期前续年卡，多拿 ${a} 天`,
        line: `当前有效期至 ${end}（还剩 ${daysLeft} 天）${newEnd ? `；同档续费年卡（365 天 + 加赠 ${a} 天）后，新到期日延长至 ${newEnd}` : ''}。`,
        note: `到期后 30 天内续费任意档还可享回归礼 +${r} 天；年卡礼与回归礼不叠加，按较高一档发放（年卡 +${a} 天更优）；更换套餐从支付日起重新计算。`,
        cta: '续费年卡',
        dateLabel: newEnd,
      }
    }
    return {
      tag: '有效会员',
      title: `续年卡，多拿 ${a} 天`,
      line: `当前有效期至 ${end}${newEnd ? `；同档续费年卡（365 天 + 加赠 ${a} 天）后，新到期日延长至 ${newEnd}` : ''}。`,
      note: `年卡加赠与回归礼不叠加，按较高一档发放；你现在续费直接按年卡 +${a} 天，更换套餐从支付日起重新计算。`,
      cta: '续费年卡',
      dateLabel: newEnd,
    }
  }

  if (p.kind === 'return') {
    if (p.returnState === 'used') {
      return {
        tag: '回归礼遇 · 已使用',
        title: '回归礼已发放',
        line: '本次活动的回归续费礼已经使用过，活动期每人仅 1 次。',
        note: `年卡加赠 +${a} 天与回归礼不冲突，续年卡仍可享。`,
        cta: '查看年卡方案',
        dateLabel: '',
      }
    }
    return {
      tag: '回归礼遇 · 已解锁',
      title: `欢迎回来，续费多拿 ${r} 天`,
      line: `你的会员已于 ${p.lastEndLabel} 到期（${expiryAgoText(p.daysSinceExpiry)}），到期 30 天内续费任意档，额外加赠 ${r} 天。`,
      note: `续年卡更划算：直接加赠 ${a} 天（与回归礼不叠加，取高发放）；回归礼活动期仅 1 次。`,
      cta: '续费享回归礼',
      dateLabel: '',
    }
  }

  // 新朋友 / 过期超过 30 天的老朋友
  if (p.everSubscribed) {
    return {
      tag: '回归用户',
      title: `年卡直加 ${a} 天，随时重新出发`,
      line: `你的会员已于 ${p.lastEndLabel} 到期（${expiryAgoText(p.daysSinceExpiry)}）。`,
      note: `回归礼 +${r} 天要求到期后 30 天内续费，已超过窗口暂未满足；年卡 +${a} 天照常可享，邀好友首次付费双方再各得 ${i} 天。`,
      cta: '查看年卡方案',
      dateLabel: '',
    }
  }
  return {
    tag: '新朋友',
    title: `首开年卡，多送 ${a} 天`,
    line: `年卡共 ${annualTotalDays.value} 天${annualValue.value ? `，折合每天低至 ${annualValue.value.perDayText}` : ''}。`,
    note: `邀好友首次付费开通，你和好友各得 ${i} 天。`,
    cta: '查看年卡方案',
    dateLabel: '',
  }
})

/* ---------- 票根主数字：优先生年卡加赠；年卡配置为 0 时退回回归 / 邀请 ---------- */
const leadBonus = computed(() => {
  const st = promoState.value
  if (st.annualDays > 0) {
    return { days: st.annualDays, cap: `年卡额外加赠 · 年卡共 ${365 + st.annualDays} 天` }
  }
  if (st.returnDays > 0) {
    return { days: st.returnDays, cap: '回归续费额外加赠 · 到期 30 天内续费' }
  }
  return { days: st.inviteDays, cap: '邀请好友 · 好友首次付费开通双方各得' }
})

/* ---------- 主 CTA 文案随身份走 ---------- */
const heroCtaText = computed(() => {
  const p = persona.value
  if (p.kind === 'member') {
    return p.expiringSoon ? `续费年卡 · 多拿 ${promoState.value.annualDays} 天` : `续年卡 · 多拿 ${promoState.value.annualDays} 天`
  }
  if (p.kind === 'return') return `续费 · 多拿 ${promoState.value.returnDays} 天起`
  return `首开年卡 · 多送 ${promoState.value.annualDays} 天`
})

/** 有效会员且已算出新到期日：专属权益卡画「当前到期 → 续年卡后新到期」轨迹 */
const showExpiryRail = computed(
  () => persona.value.kind === 'member' && !!persona.value.activeEndLabel && !!personaCopy.value.dateLabel,
)

/* ---------- 指针跟随微流光（gradient-border-flashlight 口径） ----------
   一个页面级指针坐标驱动整组 [data-ev-glow] 面的 1px 描边高光与表面柔光：
   - 只在 pointermove 时按 rAF 合并，先统一读 rect 再统一写 CSS 变量（不读写交错）；
   - 触摸（pointerType === 'touch'，触屏没有悬停指针）与 reduced-motion 一律不启用；
   - 写的是全站已登记的运行态令牌 --mx / --my（ax-tokens.css §1.7），元件自带居中兜底；
   - 离开文档 / 窗口失焦即熄灭全部高光，不留残光。 */
const pageEl = ref<HTMLElement | null>(null)
const GLOW_RADIUS = 280
let glowRaf = 0
let glowX = 0
let glowY = 0
let glowSeen = false
let glowReduced = false

function updateGlow() {
  glowRaf = 0
  const root = pageEl.value
  if (!root) return
  const els = root.querySelectorAll<HTMLElement>('[data-ev-glow]')
  const rects: Array<[HTMLElement, DOMRect]> = []
  els.forEach((el) => rects.push([el, el.getBoundingClientRect()]))
  for (const [el, r] of rects) {
    const x = glowX - r.left
    const y = glowY - r.top
    const dx = Math.max(0, -x, x - r.width)
    const dy = Math.max(0, -y, y - r.height)
    if (Math.hypot(dx, dy) < GLOW_RADIUS) {
      const lit = el.classList.contains('is-lit')
      // 写未夹取的局部坐标：邻近卡片在投影边界处也能接到同一束光
      el.style.setProperty('--mx', `${Math.round(x)}px`)
      el.style.setProperty('--my', `${Math.round(y)}px`)
      if (!lit) el.classList.add('is-lit')
    } else if (el.classList.contains('is-lit')) {
      el.classList.remove('is-lit')
    }
  }
}
function scheduleGlow(x: number, y: number) {
  glowX = x
  glowY = y
  glowSeen = true
  if (!glowRaf) glowRaf = requestAnimationFrame(updateGlow)
}
function onGlowPointerMove(e: PointerEvent) {
  if (glowReduced || e.pointerType === 'touch') return
  scheduleGlow(e.clientX, e.clientY)
}
function onGlowScroll() {
  // 指针停住只滚动时按上一拍坐标重算（gradient-border-flashlight 的「滚动后重算」）
  if (glowSeen && !glowReduced) scheduleGlow(glowX, glowY)
}
function clearGlow() {
  if (glowRaf) cancelAnimationFrame(glowRaf)
  glowRaf = 0
  pageEl.value
    ?.querySelectorAll<HTMLElement>('[data-ev-glow].is-lit')
    .forEach((el) => el.classList.remove('is-lit'))
}
function onReducedChange(e: MediaQueryListEvent) {
  glowReduced = e.matches
  if (glowReduced) clearGlow()
}
/* ---------- 回归礼卡片状态 ---------- */
const returnChip = computed<{ text: string; cls: string }>(() => {
  switch (persona.value.returnState) {
    case 'unlocked':
      return { text: '已解锁', cls: 'ev-card__chip--ok' }
    case 'used':
      return { text: '已使用', cls: 'ev-card__chip--soft' }
    case 'expiring':
      return { text: '到期后可解锁', cls: 'ev-card__chip--warn' }
    case 'member':
      return { text: '已是会员', cls: 'ev-card__chip--soft' }
    default:
      return { text: '未满足条件', cls: 'ev-card__chip--muted' }
  }
})

const returnCopy = computed(() => {
  const p = persona.value
  const r = promoState.value.returnDays
  const a = promoState.value.annualDays
  if (p.returnState === 'unlocked') {
    return `你符合回归条件：会员已于 ${p.lastEndLabel} 到期（${expiryAgoText(p.daysSinceExpiry)}），活动期续费任意档额外加赠 ${r} 天。`
  }
  if (p.returnState === 'used') {
    return '本次活动的回归续费礼已使用，活动期每人仅 1 次；续年卡仍可享年卡加赠。'
  }
  if (p.returnState === 'expiring') {
    const d = p.activeSub?.days_left ?? 0
    return `你的会员还剩 ${d} 天到期；到期后 30 天内续费可解锁回归礼 +${r} 天（年卡 +${a} 天更优，现在续年卡直接享）。`
  }
  if (p.returnState === 'member') {
    return `回归礼面向到期后 30 天内回归的用户；你当前是有效会员，现在续年卡直接享 +${a} 天，无需等回归礼。`
  }
  if (p.everSubscribed) {
    return `你的会员已过期 ${p.daysSinceExpiry} 天，超过 30 天回归窗口，本次暂未满足条件；年卡 +${a} 天照常可享。`
  }
  return `需曾在会员到期后 30 天内续费才可解锁；新朋友可直接享年卡 +${a} 天。`
})

/* ---------- 邀请 / 钱包 / 套餐真实数据 ---------- */
const inviteCode = computed(() => inviteInfo.value?.code || '')
const inviteLink = computed(() =>
  inviteCode.value ? `${window.location.origin}/login?invite=${inviteCode.value}` : '',
)
const invitedCount = computed(() => inviteInfo.value?.invited_count ?? 0)
/** 真实返利比例 / 福利试用天数（常驻态文案按真实配置决定，不写死） */
const rebatePercent = computed(() => {
  const p = inviteInfo.value?.config?.rebate?.percent
  return typeof p === 'number' && p > 0 ? p : 0
})
const welfareDays = computed(() => {
  const w = inviteInfo.value?.welfare
  return w?.enabled && typeof w.days === 'number' && w.days > 0 ? w.days : 0
})
const inviteRuleShort = computed(() => {
  const parts: string[] = []
  if (rebatePercent.value > 0) parts.push('好友充值按规则返利至余额')
  if (welfareDays.value > 0) parts.push('可生成试用邀请码')
  return parts.length ? parts.join('，') : '前往邀请页查看当前规则'
})
const totalRebate = computed(
  () =>
    Number(inviteInfo.value?.rebate_totals?.credited || 0) +
    Number(inviteInfo.value?.rebate_totals?.pending || 0),
)

const walletEnabled = computed(() => !!wallet.value && wallet.value.wallet_enabled !== false)
const walletHeadline = computed(() => {
  if (walletEnabled.value && wallet.value?.balance != null) return `余额 $${wallet.value.balance}`
  return '兑换码即时入账'
})
const topupBonusPct = computed(() => {
  const t = wallet.value?.topup
  if (!t || t.enabled !== true) return 0
  return typeof t.bonus_pct === 'number' && t.bonus_pct > 0 ? t.bonus_pct : 0
})

/** 常驻态：真实套餐目录里的最低月价（读不到就不写价格） */
const lowestMonthly = computed(() => {
  let best: number | null = null
  for (const p of plans.value) {
    if (!p || p.purchase_enabled === false) continue
    const mp =
      typeof p.monthly_price === 'number' && p.monthly_price > 0
        ? p.monthly_price
        : typeof p.price === 'number' && p.base_months && p.base_months > 0
          ? p.price / p.base_months
          : null
    if (mp == null) continue
    if (best == null || mp < best) best = mp
  }
  return best
})
const plansHeadline = computed(() =>
  lowestMonthly.value != null
    ? `$${moneyText(Math.round(lowestMonthly.value * 100) / 100)}/月 起`
    : '按月或按年订阅',
)

/* ---------- 加载 ---------- */
async function loadInvite() {
  try {
    inviteInfo.value = await inviteApi.myCode()
  } catch {
    /* 拉不到邀请信息不阻断页面：邀请卡片仍可跳邀请页 */
  }
}
async function loadWallet() {
  try {
    wallet.value = await walletApi.get()
  } catch {
    /* 钱包信息拉不到时只显示入口，不显示余额 */
  }
}
function reload() {
  void load(true)
  void subStore.refresh()
  void loadInvite()
  void loadWallet()
}

let reducedMq: MediaQueryList | undefined

onMounted(() => {
  void load(true)
  void subStore.refresh()
  void loadInvite()
  void loadWallet()
  tick = setInterval(() => {
    nowMs.value = Date.now()
  }, 1000)

  reducedMq = window.matchMedia('(prefers-reduced-motion: reduce)')
  glowReduced = reducedMq.matches
  reducedMq.addEventListener('change', onReducedChange)
  pageEl.value?.addEventListener('pointermove', onGlowPointerMove, { passive: true })
  pageEl.value?.addEventListener('pointercancel', clearGlow, { passive: true })
  window.addEventListener('scroll', onGlowScroll, { passive: true })
  document.documentElement.addEventListener('pointerleave', clearGlow, { passive: true })
})
onBeforeUnmount(() => {
  if (tick) clearInterval(tick)
  if (glowRaf) cancelAnimationFrame(glowRaf)
  glowRaf = 0
  reducedMq?.removeEventListener('change', onReducedChange)
  pageEl.value?.removeEventListener('pointermove', onGlowPointerMove)
  pageEl.value?.removeEventListener('pointercancel', clearGlow)
  window.removeEventListener('scroll', onGlowScroll)
  document.documentElement.removeEventListener('pointerleave', clearGlow)
})
</script>

<style scoped>
/* ============================================================
   活动中心 · MengTo 技法打磨版（2026-12-26）
   视线轴：一颗电影票根（金箔边 + 指针流光）+ 一块翻牌时刻表（秒针翻牌）。
   - 光影：静态多层径向光池 + 静态胶片颗粒（SVG 噪声贴片），不再跑 3 颗
     blur(56px) 的漂移光斑与 conic 摆光束——手机端零持续滤镜开销；
   - 材质：票根 / 权益卡 / 账本卡共用一层「指针跟随」1px 描边高光 + 表面柔光
     （gradient-border-flashlight 口径；页面级 pointermove → rAF 合并 → 写全站
     已登记的运行态令牌 --mx / --my）；触摸 / 无 hover 设备 / reduced-motion 不启用；
   - 层次：中性多层柔影（beautiful-shadows 的分层思路）：1px 贴地影 + 中景 +
     大柔影逐层加深，不再单层大黑块；
   - 按压：主 CTA 与胶囊走「按下内凹 + 缩放 + 亮度」的玻璃按压反馈，保留
     focus-visible 焦点环。

   深色默认（与概览手机端同底 #050507），html[data-theme='light'] 时整套换浅
   （暖纸底 #f7f5f0）。本地只重定义已在外层样式表登记的令牌名（--ink / --ink2 /
   --line / --paper / --paper2 / --paper-card / --gold），不新增未登记令牌。
   ============================================================ */
.ev-page {
  --ink: #ffffff;
  --ink2: rgba(255, 255, 255, 0.66);
  --line: rgba(255, 255, 255, 0.1);
  --paper: #050507;
  --paper2: #121118;
  --paper-card: rgba(255, 255, 255, 0.045);
  --gold: #f2c06a;
  position: relative;
  min-height: 100dvh;
  background: var(--paper);
  color: var(--ink);
  font-family: var(--ax-font-sans);
  -webkit-font-smoothing: antialiased;
}
/* 页面顶部一层极淡的冷紫天光，把首屏和纯黑底之间垫出一点纵深（静态渐变，零滤镜） */
.ev-page::before {
  content: '';
  position: absolute;
  inset: 0 0 auto 0;
  height: 560px;
  background: radial-gradient(72% 100% at 46% 0%, rgba(111, 122, 216, 0.12) 0%, rgba(111, 122, 216, 0) 72%);
  pointer-events: none;
}
.ev-inner {
  position: relative;
  max-width: 1040px;
  margin: 0 auto;
  padding: 14px 16px 150px;
  box-sizing: border-box;
}
@media (min-width: 769px) {
  .ev-inner {
    max-width: 1000px;
    padding: 6px 0 48px;
  }
}

/* ---------- 加载 / 错误态 ---------- */
.ev-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 12px;
  min-height: 46vh;
  color: var(--ink2);
  text-align: center;
}
.ev-state__text {
  margin: 0;
  font-size: var(--ax-fs-body);
}
.ev-retry {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-height: 40px;
  padding: 0 20px;
  border: 1px solid var(--line);
  border-radius: 999px;
  background: var(--paper-card);
  color: var(--ink);
  font-family: inherit;
  font-size: var(--ax-fs-caption);
  font-weight: var(--ax-fw-semibold);
  cursor: pointer;
}
.ev-retry:focus-visible {
  outline: 2px solid #ffffff;
  outline-offset: 3px;
}

/* ============================================================
   主视觉：暗场影院（静态光池 + 胶片颗粒 + 右侧片孔条）
   ============================================================ */
.ev-hero {
  position: relative;
  isolation: isolate;
  overflow: hidden;
  padding: 26px 18px 22px;
  border-radius: 26px;
  border: 1px solid rgba(255, 255, 255, 0.09);
  background:
    radial-gradient(110% 85% at 0% 0%, rgba(232, 118, 111, 0.22) 0%, rgba(232, 118, 111, 0) 48%),
    radial-gradient(95% 80% at 100% 0%, rgba(60, 220, 231, 0.16) 0%, rgba(60, 220, 231, 0) 54%),
    radial-gradient(100% 75% at 58% 118%, rgba(111, 122, 216, 0.24) 0%, rgba(111, 122, 216, 0) 62%),
    linear-gradient(158deg, #0c0b15 0%, #11101d 46%, #07070c 100%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.1),
    inset 0 0 140px rgba(0, 0, 0, 0.5),
    0 1px 1px rgba(0, 0, 0, 0.3),
    0 10px 16px -8px rgba(0, 0, 0, 0.38),
    0 28px 48px -18px rgba(0, 0, 0, 0.58),
    0 48px 96px -44px rgba(0, 0, 0, 0.72);
}
/* 顶部一道棱镜发丝光（Hero 光束白名单位置）：只做 1px 收边，不抢正文 */
.ev-hero::after {
  content: '';
  position: absolute;
  top: 0;
  left: 12%;
  right: 12%;
  height: 1px;
  background: linear-gradient(90deg, transparent, rgba(164, 222, 145, 0.7), rgba(60, 220, 231, 0.8), rgba(232, 118, 111, 0.8), transparent);
  pointer-events: none;
}
.ev-hero--calm {
  background:
    radial-gradient(95% 80% at 100% 0%, rgba(60, 220, 231, 0.13) 0%, rgba(60, 220, 231, 0) 54%),
    radial-gradient(100% 75% at 22% 118%, rgba(111, 122, 216, 0.2) 0%, rgba(111, 122, 216, 0) 62%),
    linear-gradient(158deg, #0b0c12 0%, #10121b 48%, #08090d 100%);
}
.ev-hero__fx {
  position: absolute;
  inset: 0;
  z-index: -1;
  pointer-events: none;
  overflow: hidden;
}
/* 两束静态的幕布侧光（不用 blur 滤镜：纯线性渐变斜坡，合成成本固定） */
.ev-curtain {
  position: absolute;
  top: -24%;
  width: 58%;
  height: 150%;
  display: block;
}
.ev-curtain--l {
  left: -14%;
  background: linear-gradient(108deg, rgba(255, 255, 255, 0.055) 0%, rgba(255, 255, 255, 0) 44%);
  transform: skewX(-8deg);
}
.ev-curtain--r {
  right: -16%;
  background: linear-gradient(252deg, rgba(255, 255, 255, 0.045) 0%, rgba(255, 255, 255, 0) 42%);
  transform: skewX(8deg);
}
/* 胶片颗粒：一张 160px 的静态 SVG 噪声贴片（fractalNoise，只栅格化一次） */
.ev-grain {
  position: absolute;
  inset: 0;
  background-image: url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='160' height='160'%3E%3Cfilter id='n'%3E%3CfeTurbulence type='fractalNoise' baseFrequency='0.86' numOctaves='2' stitchTiles='stitch'/%3E%3C/filter%3E%3Crect width='160' height='160' filter='url(%23n)'/%3E%3C/svg%3E");
  background-size: 160px 160px;
  opacity: 0.16;
  mix-blend-mode: overlay;
}
/* 右侧 35mm 片孔条：上下淡出，只是提示「这是一格胶片」，不进入阅读区 */
.ev-strip {
  position: absolute;
  top: 22px;
  bottom: 22px;
  right: 7px;
  width: 5px;
  border-radius: 3px;
  background-image: repeating-linear-gradient(to bottom, rgba(255, 255, 255, 0.24) 0 6px, transparent 6px 16px);
  -webkit-mask-image: linear-gradient(to bottom, transparent 0%, #000 12%, #000 88%, transparent 100%);
  mask-image: linear-gradient(to bottom, transparent 0%, #000 12%, #000 88%, transparent 100%);
  opacity: 0.62;
}

.ev-hero__grid {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 20px;
}
.ev-hero__main {
  min-width: 0;
}

/* 眉题 */
.ev-eyebrow {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  margin: 0 0 14px;
  padding: 6px 12px;
  border-radius: 999px;
  border: 1px solid rgba(255, 255, 255, 0.14);
  background: rgba(255, 255, 255, 0.055);
  color: rgba(255, 255, 255, 0.78);
  font-size: 11.5px;
  font-weight: var(--ax-fw-semibold);
  letter-spacing: 0.12em;
  text-transform: uppercase;
  line-height: 1;
  backdrop-filter: blur(10px);
  -webkit-backdrop-filter: blur(10px);
}
.ev-eyebrow__dot {
  display: inline-block;
  width: 6px;
  height: 6px;
  flex: none;
  border-radius: 50%;
  background: #7ee0a0;
  box-shadow: 0 0 0 3px rgba(126, 224, 160, 0.2);
  animation: ev-pulse 2.2s ease-in-out infinite;
}
@keyframes ev-pulse {
  0%, 100% { box-shadow: 0 0 0 3px rgba(126, 224, 160, 0.18); }
  50% { box-shadow: 0 0 0 6px rgba(126, 224, 160, 0.04); }
}

/* 主标题：最终年份走暖金箔渐变（与票根同材质），彩虹只留给 CTA 边框 */
.ev-title {
  margin: 0;
  font-family: var(--ax-font-display);
  font-size: clamp(30px, 8.6vw, 38px);
  font-weight: var(--ax-fw-extrabold);
  line-height: 1.14;
  letter-spacing: -0.025em;
  color: #ffffff;
  text-wrap: balance;
}
.ev-title__year {
  color: rgba(255, 255, 255, 0.46);
  font-weight: var(--ax-fw-bold);
  font-variant-numeric: tabular-nums;
}
.ev-title__to {
  font-variant-numeric: tabular-nums;
  padding-right: 0.03em;
  background: linear-gradient(180deg, #fff6e2 6%, #f7d693 48%, #e0a047 100%);
  -webkit-background-clip: text;
  background-clip: text;
  color: transparent;
  -webkit-text-fill-color: transparent;
}
@supports not ((-webkit-background-clip: text) or (background-clip: text)) {
  .ev-title__to {
    color: #f6d79b;
    -webkit-text-fill-color: currentColor;
  }
}
.ev-sub {
  margin: 14px 0 0;
  max-width: 34em;
  font-size: 14px;
  line-height: 1.65;
  color: rgba(255, 255, 255, 0.66);
}
.ev-sub b {
  color: #fff;
  font-weight: var(--ax-fw-bold);
  font-variant-numeric: tabular-nums;
}

/* ============================================================
   倒计时：翻牌时刻表（天为主数字，时:分:秒 三组翻牌）
   ============================================================ */
.ev-count {
  position: relative;
  isolation: isolate;
  margin-top: 18px;
  padding: 14px 14px 12px;
  border-radius: 20px;
  border: 1px solid rgba(255, 255, 255, 0.1);
  background: rgba(7, 7, 12, 0.5);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.08),
    0 2px 4px -2px rgba(0, 0, 0, 0.5),
    0 14px 28px -18px rgba(0, 0, 0, 0.6);
  backdrop-filter: blur(12px);
  -webkit-backdrop-filter: blur(12px);
}
/* 指针跟随柔光（gradient-border-flashlight：表面一层极淡的径向光） */
.ev-count::after {
  content: '';
  position: absolute;
  inset: 0;
  border-radius: inherit;
  z-index: -1;
  pointer-events: none;
  background: radial-gradient(220px circle at var(--mx) var(--my), rgba(255, 255, 255, 0.075), rgba(255, 255, 255, 0) 70%);
  opacity: 0;
  transition: opacity var(--ax-dur-layout) var(--ax-ease-standard);
}
.ev-count.is-lit::after {
  opacity: 1;
}
.ev-count__label {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  margin: 0 0 10px;
  color: rgba(255, 255, 255, 0.62);
  font-size: 12px;
  font-weight: var(--ax-fw-semibold);
  letter-spacing: 0.08em;
}
.ev-count__row {
  display: flex;
  align-items: flex-start;
  justify-content: flex-start;
  gap: 4px;
  font-variant-numeric: tabular-nums;
}
.ev-count__unit {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 5px;
  min-width: 0;
}
.ev-count__plate {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  min-width: 46px;
  padding: 9px 6px 8px;
  box-sizing: border-box;
  border-radius: 11px;
  border: 1px solid rgba(255, 255, 255, 0.12);
  background: linear-gradient(180deg, #22212e 0%, #191824 49%, #11101a 51%, #0b0a12 100%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.14),
    inset 0 -1px 0 rgba(0, 0, 0, 0.5),
    0 4px 10px -4px rgba(0, 0, 0, 0.7);
  overflow: hidden;
  perspective: 320px;
}
/* 翻牌中缝：盖在数字之上，像真实翻页板的一片折缝 */
.ev-count__plate::before {
  content: '';
  position: absolute;
  left: 0;
  right: 0;
  top: 50%;
  height: 1px;
  z-index: 2;
  background: rgba(0, 0, 0, 0.55);
  box-shadow: 0 1px 0 rgba(255, 255, 255, 0.06);
  pointer-events: none;
}
.ev-count__plate b {
  position: relative;
  z-index: 1;
  font-family: var(--ax-font-display);
  font-size: 24px;
  font-weight: var(--ax-fw-extrabold);
  line-height: 1;
  letter-spacing: -0.01em;
  color: #ffffff;
  font-variant-numeric: tabular-nums;
  transform-origin: 50% 88%;
  animation: ev-flap 0.34s cubic-bezier(0.22, 1, 0.36, 1);
}
@keyframes ev-flap {
  from { transform: rotateX(-72deg); opacity: 0.4; }
  to { transform: rotateX(0deg); opacity: 1; }
}
.ev-count__unit--days .ev-count__plate {
  min-width: 58px;
  padding: 10px 8px 9px;
  border-color: rgba(242, 192, 106, 0.24);
}
.ev-count__unit--days .ev-count__plate b {
  font-size: 28px;
  color: #ffe7bd;
}
.ev-count__unit--sec .ev-count__plate b {
  color: #ffd9a0;
}
.ev-count__cap {
  font-size: 10.5px;
  letter-spacing: 0.1em;
  color: rgba(255, 255, 255, 0.48);
}
.ev-count__colon {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 5px;
  height: 42px;
  padding: 0 3px;
  flex: none;
}
.ev-count__colon b {
  width: 3px;
  height: 3px;
  border-radius: 50%;
  background: rgba(255, 255, 255, 0.34);
}
.ev-count__until {
  margin: 10px 0 0;
  font-size: 11.5px;
  color: rgba(255, 255, 255, 0.44);
  font-variant-numeric: tabular-nums;
}
.ev-count__open {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  margin: 18px 0 0;
  padding: 8px 13px;
  border-radius: 999px;
  border: 1px solid rgba(255, 255, 255, 0.12);
  background: rgba(255, 255, 255, 0.05);
  font-size: 12.5px;
  color: rgba(255, 255, 255, 0.75);
}

/* 主 CTA：七彩玻璃描边主按钮（深色走 border-area，避免 iOS 掉环的旧 mask） */
.ev-hero__cta {
  display: flex;
  flex-direction: column;
  gap: 10px;
  margin-top: 18px;
}
.ev-cta {
  position: relative;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  min-height: 50px;
  padding: 0 22px;
  border-radius: 999px;
  font-size: 15px;
  font-weight: var(--ax-fw-bold);
  letter-spacing: 0.01em;
  line-height: 1;
  text-decoration: none;
  white-space: nowrap;
  cursor: pointer;
  -webkit-tap-highlight-color: transparent;
  transition:
    transform var(--ax-press-dur) var(--ax-ease-spring),
    box-shadow var(--ax-dur-base) var(--ax-ease-standard),
    border-color var(--ax-dur-base) var(--ax-ease-standard);
}
.ev-cta:focus-visible {
  outline: 2px solid #ffffff;
  outline-offset: 3px;
}
.ev-cta--prism {
  z-index: 0;
  border: 0;
  color: #ffffff;
  background: transparent;
  box-shadow: var(--ax-shadow-sheet);
  backdrop-filter: var(--ax-glass-filter);
  -webkit-backdrop-filter: var(--ax-glass-filter);
}
.ev-cta--prism::before {
  content: '';
  position: absolute;
  inset: 0;
  border-radius: inherit;
  border: 2px solid transparent;
  background-image: var(--ax-rainbow-border-flow), var(--ax-rainbow);
  background-size: 200% 100%, 100% 100%;
  background-origin: border-box;
  background-repeat: no-repeat;
  /* 老内核兜底：mask 环切（长手写，避开简写重置 mask-composite 的坑） */
  -webkit-mask-image: linear-gradient(#000 0 0), linear-gradient(#000 0 0);
  -webkit-mask-clip: content-box, border-box;
  -webkit-mask-composite: xor;
  mask-image: linear-gradient(#000 0 0), linear-gradient(#000 0 0);
  mask-clip: content-box, border-box;
  mask-composite: exclude;
  z-index: -1;
  pointer-events: none;
  animation: ev-rainbow-flow 6s linear infinite;
}
/* 主路径：border-area 只画边框区（iOS 18.2+ / Chrome 150+） */
@supports (background-clip: border-area) {
  .ev-cta--prism::before {
    background-clip: border-area, border-area;
    -webkit-mask-image: none;
    mask-image: none;
  }
}
/* 玻璃盘：按下时内凹（inset 上缘阴影加深），指针靠近时带一小片跟随的镜面高光 */
.ev-cta--prism::after {
  content: '';
  position: absolute;
  inset: 2px;
  border-radius: inherit;
  background:
    radial-gradient(120% 160% at 0% 0%, rgba(245, 193, 101, 0.16) 0%, rgba(245, 193, 101, 0) 52%),
    linear-gradient(var(--ax-glass-btn-d), var(--ax-glass-btn-d));
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.22), inset 0 0 0 0 rgba(0, 0, 0, 0);
  z-index: -2;
  pointer-events: none;
  transition: box-shadow var(--ax-dur-micro) var(--ax-ease-standard);
}
.ev-cta--prism.is-lit::after {
  background:
    radial-gradient(84px circle at var(--mx) var(--my), rgba(255, 255, 255, 0.24), rgba(255, 255, 255, 0) 72%),
    radial-gradient(120% 160% at 0% 0%, rgba(245, 193, 101, 0.16) 0%, rgba(245, 193, 101, 0) 52%),
    linear-gradient(var(--ax-glass-btn-d), var(--ax-glass-btn-d));
}
.ev-cta--prism:active::after {
  box-shadow: inset 0 2px 6px rgba(0, 0, 0, 0.42), inset 0 1px 0 rgba(255, 255, 255, 0.1);
}
.ev-cta--prism:active {
  transform: scale(var(--ax-press-scale));
  filter: brightness(var(--ax-press-brightness));
}
@keyframes ev-rainbow-flow {
  from { background-position: 0% 0, 0 0; }
  to { background-position: 100% 0, 0 0; }
}
.ev-cta--glass {
  border: 1px solid rgba(255, 255, 255, 0.16);
  background:
    linear-gradient(180deg, rgba(255, 255, 255, 0.09) 0%, rgba(255, 255, 255, 0.035) 48%, rgba(255, 255, 255, 0.05) 100%);
  color: rgba(255, 255, 255, 0.92);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.12), 0 6px 14px -8px rgba(0, 0, 0, 0.5);
  backdrop-filter: blur(14px);
  -webkit-backdrop-filter: blur(14px);
}
.ev-cta--glass:active {
  transform: scale(var(--ax-press-scale)) translateY(1px);
  border-color: rgba(255, 255, 255, 0.24);
  box-shadow: inset 0 2px 6px rgba(0, 0, 0, 0.4), inset 0 1px 0 rgba(255, 255, 255, 0.08);
  filter: brightness(var(--ax-press-brightness));
}
@media (hover: hover) {
  .ev-cta--glass:hover {
    border-color: rgba(255, 255, 255, 0.26);
    background:
      linear-gradient(180deg, rgba(255, 255, 255, 0.12) 0%, rgba(255, 255, 255, 0.05) 48%, rgba(255, 255, 255, 0.07) 100%);
  }
  .ev-cta--prism:hover {
    transform: translateY(-1px);
    box-shadow:
      inset 0 1px 0 rgba(255, 255, 255, 0.22),
      0 4px 10px -6px rgba(0, 0, 0, 0.5),
      0 16px 32px -14px rgba(0, 0, 0, 0.6);
  }
  .ev-cta--prism:hover:active {
    transform: scale(var(--ax-press-scale)) translateY(0);
  }
}

/* ============================================================
   跨年票根（算账卡）：金箔细边 + 指针跟随边光 + 撕线 + 条码
   ============================================================ */
.ev-ticket {
  position: relative;
  isolation: isolate;
  display: flex;
  flex-direction: column;
  padding: 16px 16px 14px;
  border-radius: 22px;
  border: 0;
  background:
    radial-gradient(120% 100% at 100% 0%, rgba(245, 193, 101, 0.2) 0%, rgba(245, 193, 101, 0) 55%),
    linear-gradient(165deg, rgba(30, 27, 42, 0.95) 0%, rgba(13, 12, 19, 0.97) 100%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.12),
    0 1px 1px rgba(0, 0, 0, 0.3),
    0 10px 18px -8px rgba(0, 0, 0, 0.45),
    0 28px 56px -20px rgba(0, 0, 0, 0.62);
  overflow: hidden;
}
/* 静置金箔细边（1px mask 环）；指针靠近时同一圈边框被点亮，像液态金属边反光 */
.ev-ticket::before {
  content: '';
  position: absolute;
  inset: 0;
  border-radius: inherit;
  padding: 1px;
  z-index: 1;
  pointer-events: none;
  background: linear-gradient(135deg, rgba(255, 228, 176, 0.72) 0%, rgba(242, 192, 106, 0.16) 26%, rgba(255, 255, 255, 0.1) 50%, rgba(242, 192, 106, 0.22) 76%, rgba(255, 228, 176, 0.56) 100%);
  -webkit-mask-image: linear-gradient(#000 0 0), linear-gradient(#000 0 0);
  -webkit-mask-clip: content-box, border-box;
  -webkit-mask-composite: xor;
  mask-image: linear-gradient(#000 0 0), linear-gradient(#000 0 0);
  mask-clip: content-box, border-box;
  mask-composite: exclude;
  transition: opacity var(--ax-dur-layout) var(--ax-ease-standard);
}
.ev-ticket.is-lit::before {
  background:
    radial-gradient(180px circle at var(--mx) var(--my), rgba(255, 246, 226, 0.95) 0%, rgba(255, 246, 226, 0) 70%),
    linear-gradient(135deg, rgba(255, 228, 176, 0.72) 0%, rgba(242, 192, 106, 0.16) 26%, rgba(255, 255, 255, 0.1) 50%, rgba(242, 192, 106, 0.22) 76%, rgba(255, 228, 176, 0.56) 100%);
}
.ev-ticket__top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}
.ev-ticket__tag {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  color: #f6d79b;
  font-family: var(--ax-font-display);
  font-size: 10.5px;
  font-weight: var(--ax-fw-bold);
  letter-spacing: 0.16em;
}
.ev-ticket__no {
  font-family: var(--ax-font-mono);
  font-size: 10.5px;
  letter-spacing: 0.1em;
  color: rgba(255, 255, 255, 0.42);
  font-variant-numeric: tabular-nums;
}
.ev-ticket__hero {
  display: flex;
  align-items: baseline;
  gap: 4px;
  margin-top: 12px;
  line-height: 0.92;
  color: #ffffff;
  font-family: var(--ax-font-display);
  font-variant-numeric: tabular-nums;
}
.ev-ticket__plus {
  font-size: 26px;
  font-weight: var(--ax-fw-bold);
  color: #f2c06a;
  transform: translateY(-10px);
}
.ev-ticket__num {
  font-size: 68px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.04em;
  background: linear-gradient(180deg, #ffffff 0%, #ffe7bd 100%);
  -webkit-background-clip: text;
  background-clip: text;
  color: transparent;
  -webkit-text-fill-color: transparent;
}
.ev-ticket__unit {
  margin-left: 2px;
  font-size: 18px;
  font-weight: var(--ax-fw-bold);
  color: rgba(255, 255, 255, 0.7);
}
.ev-ticket__cap {
  margin: 8px 0 0;
  font-size: 12.5px;
  color: rgba(255, 255, 255, 0.7);
}
/* 票根撕线：虚线 + 两侧半圆缺口 */
.ev-ticket__perf {
  position: relative;
  height: 1px;
  margin: 14px -16px 12px;
  background-image: repeating-linear-gradient(to right, rgba(255, 255, 255, 0.22) 0 5px, transparent 5px 11px);
}
.ev-ticket__perf::before,
.ev-ticket__perf::after {
  content: '';
  position: absolute;
  top: 50%;
  width: 16px;
  height: 16px;
  border-radius: 50%;
  background: #0a0a10;
  transform: translateY(-50%);
  box-shadow: inset 0 0 0 1px rgba(255, 255, 255, 0.08);
}
.ev-ticket__perf::before { left: -8px; }
.ev-ticket__perf::after { right: -8px; }
.ev-ticket__rows {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 9px;
}
.ev-ticket__row {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 12px;
  font-size: 13px;
}
.ev-ticket__row dt {
  flex: none;
  color: rgba(255, 255, 255, 0.52);
}
.ev-ticket__row dd {
  margin: 0;
  font-weight: var(--ax-fw-bold);
  color: #ffffff;
  text-align: right;
  font-variant-numeric: tabular-nums;
}
.ev-ticket__foot {
  margin-top: 14px;
}
.ev-ticket__fine {
  margin: 0;
  padding-top: 12px;
  border-top: 1px solid rgba(255, 255, 255, 0.07);
  font-size: 11px;
  line-height: 1.5;
  color: rgba(255, 255, 255, 0.4);
}
/* 票根底部条码条：仅作票券形态的收尾，不是数据 */
.ev-ticket__code {
  display: flex;
  margin-top: 12px;
  opacity: 0.4;
}
.ev-ticket__code i {
  flex: 1;
  height: 18px;
  border-radius: 2px;
  background-image: repeating-linear-gradient(
    90deg,
    rgba(255, 255, 255, 0.9) 0 2px,
    transparent 2px 5px,
    rgba(255, 255, 255, 0.9) 5px 6px,
    transparent 6px 10px,
    rgba(255, 255, 255, 0.9) 10px 13px,
    transparent 13px 15px,
    rgba(255, 255, 255, 0.9) 15px 16px,
    transparent 16px 21px
  );
  background-size: 21px 100%;
}
.ev-ticket__calm-title {
  margin: 12px 0 12px;
  font-family: var(--ax-font-display);
  font-size: 26px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.01em;
  color: #ffffff;
}
.ev-ticket--calm::before {
  background: linear-gradient(135deg, rgba(255, 255, 255, 0.34) 0%, rgba(255, 255, 255, 0.06) 30%, rgba(255, 255, 255, 0.03) 55%, rgba(255, 255, 255, 0.1) 78%, rgba(255, 255, 255, 0.28) 100%);
}
.ev-ticket--calm.is-lit::before {
  background:
    radial-gradient(180px circle at var(--mx) var(--my), rgba(255, 255, 255, 0.8) 0%, rgba(255, 255, 255, 0) 70%),
    linear-gradient(135deg, rgba(255, 255, 255, 0.34) 0%, rgba(255, 255, 255, 0.06) 30%, rgba(255, 255, 255, 0.03) 55%, rgba(255, 255, 255, 0.1) 78%, rgba(255, 255, 255, 0.28) 100%);
}
.ev-ticket--calm .ev-ticket__row dd {
  font-weight: var(--ax-fw-medium);
  color: rgba(255, 255, 255, 0.78);
}

/* ============================================================
   专属权益卡（千人千面）+ 到期轨迹
   ============================================================ */
.ev-persona {
  position: relative;
  isolation: isolate;
  margin-top: 14px;
  padding: 18px 18px 16px;
  border-radius: 24px;
  border: 1px solid rgba(255, 255, 255, 0.1);
  background:
    linear-gradient(180deg, rgba(242, 192, 106, 0) 0%, rgba(242, 192, 106, 0.9) 16%, rgba(242, 192, 106, 0.9) 84%, rgba(242, 192, 106, 0) 100%) left top / 3px 100% no-repeat,
    radial-gradient(110% 130% at 100% 0%, rgba(111, 122, 216, 0.18) 0%, rgba(111, 122, 216, 0) 55%),
    linear-gradient(160deg, rgba(24, 23, 34, 0.94) 0%, rgba(13, 13, 19, 0.95) 100%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.08),
    0 1px 1px rgba(0, 0, 0, 0.24),
    0 10px 16px -8px rgba(0, 0, 0, 0.36),
    0 24px 44px -20px rgba(0, 0, 0, 0.5);
  overflow: hidden;
  transition: border-color var(--ax-dur-base) var(--ax-ease-standard);
}
.ev-persona--return {
  background:
    linear-gradient(180deg, rgba(242, 192, 106, 0) 0%, rgba(242, 192, 106, 0.9) 16%, rgba(242, 192, 106, 0.9) 84%, rgba(242, 192, 106, 0) 100%) left top / 3px 100% no-repeat,
    radial-gradient(110% 130% at 100% 0%, rgba(232, 168, 74, 0.2) 0%, rgba(232, 168, 74, 0) 55%),
    linear-gradient(160deg, rgba(26, 23, 31, 0.94) 0%, rgba(14, 13, 18, 0.95) 100%);
}
.ev-persona--member {
  background:
    linear-gradient(180deg, rgba(60, 220, 231, 0) 0%, rgba(60, 220, 231, 0.85) 16%, rgba(60, 220, 231, 0.85) 84%, rgba(60, 220, 231, 0) 100%) left top / 3px 100% no-repeat,
    radial-gradient(110% 130% at 100% 0%, rgba(60, 220, 231, 0.14) 0%, rgba(60, 220, 231, 0) 55%),
    linear-gradient(160deg, rgba(20, 24, 32, 0.94) 0%, rgba(12, 13, 19, 0.95) 100%);
}
.ev-persona--new {
  background:
    linear-gradient(180deg, rgba(165, 173, 255, 0) 0%, rgba(165, 173, 255, 0.85) 16%, rgba(165, 173, 255, 0.85) 84%, rgba(165, 173, 255, 0) 100%) left top / 3px 100% no-repeat,
    radial-gradient(110% 130% at 100% 0%, rgba(111, 122, 216, 0.18) 0%, rgba(111, 122, 216, 0) 55%),
    linear-gradient(160deg, rgba(24, 23, 34, 0.94) 0%, rgba(13, 13, 19, 0.95) 100%);
}
/* 指针跟随：表面柔光（::after，垫在内容下）+ 1px 描边高光（::before 环切） */
.ev-persona::after,
.ev-card::after {
  content: '';
  position: absolute;
  inset: 0;
  border-radius: inherit;
  z-index: -1;
  pointer-events: none;
  background: radial-gradient(240px circle at var(--mx) var(--my), rgba(255, 255, 255, 0.085), rgba(255, 255, 255, 0) 70%);
  opacity: 0;
  transition: opacity var(--ax-dur-layout) var(--ax-ease-standard);
}
.ev-persona.is-lit::after,
.ev-card.is-lit::after {
  opacity: 1;
}
.ev-persona::before,
.ev-card::before {
  content: '';
  position: absolute;
  inset: 0;
  border-radius: inherit;
  padding: 1px;
  z-index: 1;
  pointer-events: none;
  background: radial-gradient(200px circle at var(--mx) var(--my), rgba(255, 255, 255, 0.6) 0%, rgba(255, 255, 255, 0) 72%);
  -webkit-mask-image: linear-gradient(#000 0 0), linear-gradient(#000 0 0);
  -webkit-mask-clip: content-box, border-box;
  -webkit-mask-composite: xor;
  mask-image: linear-gradient(#000 0 0), linear-gradient(#000 0 0);
  mask-clip: content-box, border-box;
  mask-composite: exclude;
  opacity: 0;
  transition: opacity var(--ax-dur-layout) var(--ax-ease-standard);
}
.ev-persona.is-lit::before,
.ev-card.is-lit::before {
  opacity: 1;
}
.ev-persona__top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
}
.ev-persona__badge {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 5px 10px;
  border-radius: 999px;
  border: 1px solid rgba(255, 255, 255, 0.14);
  background: rgba(255, 255, 255, 0.06);
  color: #f6d79b;
  font-size: 11.5px;
  font-weight: var(--ax-fw-bold);
  letter-spacing: 0.04em;
  line-height: 1;
}
.ev-persona--member .ev-persona__badge {
  color: #9fe8ee;
}
.ev-persona--new .ev-persona__badge {
  color: #c3c9ff;
}
.ev-persona__date {
  font-size: 12px;
  color: rgba(255, 255, 255, 0.55);
  font-variant-numeric: tabular-nums;
}
.ev-persona__date b {
  margin-left: 4px;
  font-family: var(--ax-font-display);
  font-size: 15px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: 0.01em;
  color: #ffffff;
}
.ev-persona__title {
  margin: 12px 0 0;
  font-family: var(--ax-font-display);
  font-size: 23px;
  font-weight: var(--ax-fw-extrabold);
  line-height: 1.25;
  letter-spacing: -0.01em;
  color: #ffffff;
  text-wrap: balance;
}
.ev-persona__line {
  margin: 10px 0 0;
  font-size: 14px;
  line-height: 1.65;
  color: rgba(255, 255, 255, 0.74);
  font-variant-numeric: tabular-nums;
}
.ev-persona__note {
  margin: 8px 0 0;
  font-size: 12.5px;
  line-height: 1.6;
  color: rgba(255, 255, 255, 0.5);
}

/* 到期轨迹：当前有效期 → +N 天 → 续年卡后新到期日（仅有效会员且算得出新到期日时出现） */
.ev-rail {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 14px;
  padding: 12px;
  border-radius: 16px;
  border: 1px solid rgba(255, 255, 255, 0.08);
  background: rgba(5, 5, 9, 0.42);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.05);
}
.ev-rail__node {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
  flex: none;
}
.ev-rail__cap {
  font-size: 10.5px;
  letter-spacing: 0.04em;
  color: rgba(255, 255, 255, 0.46);
  white-space: nowrap;
}
.ev-rail__date {
  font-family: var(--ax-font-display);
  font-size: 15px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: 0.01em;
  color: rgba(255, 255, 255, 0.72);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}
.ev-rail__node--next .ev-rail__date {
  color: #ffe7bd;
}
.ev-rail__link {
  display: flex;
  align-items: center;
  gap: 6px;
  flex: 1;
  min-width: 0;
  padding-top: 14px;
}
.ev-rail__line {
  flex: 1;
  height: 1px;
  min-width: 6px;
  background: linear-gradient(90deg, rgba(255, 255, 255, 0.08), rgba(242, 192, 106, 0.55));
}
.ev-rail__link .ev-rail__line:last-child {
  transform: scaleX(-1);
}
.ev-rail__chip {
  flex: none;
  padding: 4px 8px;
  border-radius: 999px;
  border: 1px solid rgba(242, 192, 106, 0.34);
  background: rgba(242, 192, 106, 0.12);
  color: #ffe7bd;
  font-size: 11.5px;
  font-weight: var(--ax-fw-bold);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
  line-height: 1;
}

.ev-persona__foot {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  margin-top: 14px;
}
.ev-linkbtn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-height: 38px;
  padding: 0 16px;
  border-radius: 999px;
  border: 1px solid rgba(255, 255, 255, 0.18);
  background:
    linear-gradient(180deg, rgba(255, 255, 255, 0.12) 0%, rgba(255, 255, 255, 0.05) 52%, rgba(255, 255, 255, 0.07) 100%);
  color: #ffffff;
  font-size: 13.5px;
  font-weight: var(--ax-fw-bold);
  text-decoration: none;
  white-space: nowrap;
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.12), 0 6px 14px -8px rgba(0, 0, 0, 0.45);
  -webkit-tap-highlight-color: transparent;
  transition: transform var(--ax-press-dur) var(--ax-ease-spring), border-color var(--ax-dur-base) var(--ax-ease-standard);
}
.ev-linkbtn:focus-visible {
  outline: 2px solid #ffffff;
  outline-offset: 3px;
}
.ev-linkbtn:active {
  transform: scale(var(--ax-press-scale)) translateY(1px);
  border-color: rgba(255, 255, 255, 0.3);
  filter: brightness(var(--ax-press-brightness));
}
@media (hover: hover) {
  .ev-linkbtn:hover {
    border-color: rgba(255, 255, 255, 0.32);
  }
}
.ev-persona__until {
  font-size: 12px;
  color: rgba(255, 255, 255, 0.46);
  font-variant-numeric: tabular-nums;
}

/* ============================================================
   Bento 账本矩阵
   ============================================================ */
.ev-grid {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 12px;
  margin-top: 14px;
}
.ev-card {
  position: relative;
  isolation: isolate;
  display: flex;
  flex-direction: column;
  min-width: 0;
  padding: 16px 16px 15px;
  border-radius: 22px;
  border: 1px solid rgba(255, 255, 255, 0.085);
  background:
    radial-gradient(130% 110% at 0% 0%, rgba(255, 255, 255, 0.055) 0%, rgba(255, 255, 255, 0) 55%),
    var(--paper-card);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.06),
    0 1px 1px rgba(0, 0, 0, 0.22),
    0 6px 10px -6px rgba(0, 0, 0, 0.3),
    0 18px 32px -16px rgba(0, 0, 0, 0.38);
  overflow: hidden;
  transition: border-color var(--ax-dur-base) var(--ax-ease-standard);
}
/* 四类权益各自的冷暖底光（让账本不是四张同模卡） */
.ev-card--annual {
  background:
    radial-gradient(130% 120% at 0% 0%, rgba(242, 192, 106, 0.14) 0%, rgba(242, 192, 106, 0) 56%),
    var(--paper-card);
}
.ev-card--return {
  background:
    radial-gradient(130% 120% at 0% 0%, rgba(232, 118, 111, 0.12) 0%, rgba(232, 118, 111, 0) 56%),
    var(--paper-card);
}
.ev-card--invite {
  background:
    radial-gradient(130% 120% at 0% 0%, rgba(60, 220, 231, 0.11) 0%, rgba(60, 220, 231, 0) 56%),
    var(--paper-card);
}
.ev-card--wallet {
  background:
    radial-gradient(130% 120% at 0% 0%, rgba(111, 122, 216, 0.14) 0%, rgba(111, 122, 216, 0) 56%),
    var(--paper-card);
}
.ev-card--plans {
  background:
    radial-gradient(130% 120% at 0% 0%, rgba(242, 192, 106, 0.12) 0%, rgba(242, 192, 106, 0) 56%),
    var(--paper-card);
}
.ev-card__head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}
.ev-card__icon {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 32px;
  flex: none;
  border-radius: 10px;
  border: 1px solid rgba(255, 255, 255, 0.1);
  background: rgba(255, 255, 255, 0.05);
}
.ev-card__icon--gold {
  color: #f2c06a;
  border-color: rgba(242, 192, 106, 0.26);
  background: linear-gradient(180deg, rgba(242, 192, 106, 0.18), rgba(242, 192, 106, 0.05));
}
.ev-card__icon--coral {
  color: #ff9d8f;
  border-color: rgba(232, 118, 111, 0.26);
  background: linear-gradient(180deg, rgba(232, 118, 111, 0.18), rgba(232, 118, 111, 0.05));
}
.ev-card__icon--cyan {
  color: #6fe2ea;
  border-color: rgba(60, 220, 231, 0.24);
  background: linear-gradient(180deg, rgba(60, 220, 231, 0.16), rgba(60, 220, 231, 0.04));
}
.ev-card__icon--violet {
  color: #a5adff;
  border-color: rgba(111, 122, 216, 0.28);
  background: linear-gradient(180deg, rgba(111, 122, 216, 0.2), rgba(111, 122, 216, 0.05));
}
.ev-card__chip {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  flex: none;
  padding: 4px 9px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: var(--ax-fw-semibold);
  line-height: 1.1;
  letter-spacing: 0.02em;
  white-space: nowrap;
  border: 1px solid rgba(255, 255, 255, 0.1);
  background: rgba(255, 255, 255, 0.05);
  color: rgba(255, 255, 255, 0.7);
}
.ev-card__chip--live {
  border-color: rgba(126, 224, 160, 0.28);
  background: rgba(126, 224, 160, 0.1);
  color: #9be9b8;
}
.ev-card__chip--live i {
  width: 5px;
  height: 5px;
  border-radius: 50%;
  background: #7ee0a0;
  animation: ev-pulse 2.2s ease-in-out infinite;
}
.ev-card__chip--ok {
  border-color: rgba(126, 224, 160, 0.32);
  background: rgba(126, 224, 160, 0.12);
  color: #9be9b8;
}
.ev-card__chip--warn {
  border-color: rgba(242, 192, 106, 0.32);
  background: rgba(242, 192, 106, 0.12);
  color: #f6d79b;
}
.ev-card__chip--muted {
  color: rgba(255, 255, 255, 0.48);
}
.ev-card__chip--soft {
  color: rgba(255, 255, 255, 0.66);
}
/* 层级倒转：小字是标签，大数字才是主角 */
.ev-card__title {
  margin: 12px 0 0;
  font-size: 13px;
  font-weight: var(--ax-fw-semibold);
  letter-spacing: 0.05em;
  color: rgba(255, 255, 255, 0.56);
}
.ev-card__value {
  margin: 5px 0 0;
  font-family: var(--ax-font-display);
  font-size: 25px;
  font-weight: var(--ax-fw-extrabold);
  line-height: 1.2;
  letter-spacing: -0.012em;
  color: #ffffff;
  font-variant-numeric: tabular-nums;
}
.ev-card__value b {
  font-weight: var(--ax-fw-extrabold);
  color: #f6d79b;
}
.ev-card--return .ev-card__value b {
  color: #ffb4a8;
}
.ev-card--invite .ev-card__value b {
  color: #8beaf2;
}
.ev-card__desc {
  margin: 9px 0 0;
  font-size: 13px;
  line-height: 1.65;
  color: rgba(255, 255, 255, 0.62);
}
.ev-card__meta {
  margin: 10px 0 0;
  padding-top: 10px;
  border-top: 1px solid rgba(255, 255, 255, 0.07);
  font-size: 12px;
  line-height: 1.6;
  color: rgba(255, 255, 255, 0.46);
  font-variant-numeric: tabular-nums;
}
.ev-card__meta b {
  color: rgba(255, 255, 255, 0.8);
  font-weight: var(--ax-fw-semibold);
}
.ev-mono {
  font-family: var(--ax-font-mono);
  letter-spacing: 0.06em;
}
.ev-card__actions {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  margin-top: auto;
  padding-top: 14px;
}
.ev-card__hint {
  font-size: 11.5px;
  color: rgba(255, 255, 255, 0.4);
  font-variant-numeric: tabular-nums;
}

/* 小胶囊按钮（复制邀请链接 / 页内跳转） */
.ev-pill {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  min-height: 38px;
  padding: 0 14px;
  border-radius: 999px;
  border: 1px solid rgba(255, 255, 255, 0.14);
  background: rgba(255, 255, 255, 0.055);
  color: rgba(255, 255, 255, 0.92);
  font-family: var(--ax-font-sans);
  font-size: 12.5px;
  font-weight: var(--ax-fw-semibold);
  line-height: 1;
  text-decoration: none;
  white-space: nowrap;
  cursor: pointer;
  -webkit-tap-highlight-color: transparent;
  transition: transform var(--ax-press-dur) var(--ax-ease-spring), border-color var(--ax-dur-base) var(--ax-ease-standard), opacity var(--ax-dur-micro) var(--ax-ease-standard);
}
.ev-pill:focus-visible {
  outline: 2px solid #ffffff;
  outline-offset: 3px;
}
.ev-pill--prism {
  border: 1.5px solid transparent;
  background:
    linear-gradient(rgba(24, 22, 31, 0.95), rgba(24, 22, 31, 0.95)) padding-box,
    var(--ax-rainbow-border-flow) border-box,
    var(--ax-rainbow) border-box;
  background-size: 100% 100%, 200% 100%, 100% 100%;
  color: #ffffff;
  animation: ev-pill-flow 7s linear infinite;
}
@keyframes ev-pill-flow {
  from { background-position: 0 0, 0% 0, 0 0; }
  to { background-position: 0 0, 100% 0, 0 0; }
}
.ev-pill:active {
  transform: scale(var(--ax-press-scale));
  filter: brightness(var(--ax-press-brightness));
}
@media (hover: hover) {
  .ev-pill--glass:hover {
    border-color: rgba(255, 255, 255, 0.3);
    background: rgba(255, 255, 255, 0.09);
  }
}

.ev-footnote {
  margin: 18px 2px 0;
  font-size: 11.5px;
  line-height: 1.6;
  color: rgba(255, 255, 255, 0.36);
  text-align: center;
}

/* ============================================================
   桌面布局（≥769px 壳内；≥900px 双栏主视觉 + 12 栏 Bento）
   ============================================================ */
@media (min-width: 600px) {
  .ev-hero__cta {
    flex-direction: row;
    flex-wrap: wrap;
  }
  .ev-cta {
    padding: 0 26px;
  }
  .ev-count {
    max-width: 480px;
  }
  .ev-rail {
    max-width: 520px;
  }
}
@media (min-width: 900px) {
  .ev-hero {
    padding: 36px 34px 34px;
    border-radius: 30px;
  }
  .ev-hero__grid {
    grid-template-columns: minmax(0, 1.36fr) minmax(270px, 0.82fr);
    gap: 30px;
    align-items: stretch;
  }
  .ev-title {
    font-size: 50px;
    line-height: 1.1;
  }
  .ev-sub {
    font-size: 15px;
    margin-top: 16px;
  }
  .ev-eyebrow {
    margin-bottom: 18px;
  }
  .ev-count {
    margin-top: 24px;
    padding: 16px 18px 14px;
    max-width: 480px;
  }
  .ev-count__row {
    gap: 6px;
  }
  .ev-count__plate {
    min-width: 58px;
    padding: 12px 8px 11px;
  }
  .ev-count__plate b {
    font-size: 30px;
  }
  .ev-count__unit--days .ev-count__plate {
    min-width: 72px;
    padding: 13px 10px 12px;
  }
  .ev-count__unit--days .ev-count__plate b {
    font-size: 34px;
  }
  .ev-count__colon {
    height: 52px;
    padding: 0 5px;
  }
  .ev-count__cap {
    font-size: 11.5px;
  }
  .ev-hero__cta {
    margin-top: 24px;
  }
  .ev-cta {
    min-height: 54px;
    font-size: 15.5px;
  }
  .ev-ticket {
    padding: 20px 20px 18px;
    border-radius: 24px;
    /* 桌面票根随主栏等高：各段之间均匀留白，不再把空白全堆在票尾之前 */
    justify-content: space-between;
  }
  .ev-ticket__num {
    font-size: 82px;
  }
  .ev-ticket__perf {
    margin: 18px -20px 14px;
  }
  .ev-persona {
    margin-top: 16px;
    padding: 24px 26px 22px;
    border-radius: 26px;
  }
  .ev-persona__title {
    font-size: 28px;
  }
  .ev-persona__line {
    font-size: 15px;
  }
  .ev-persona__note {
    font-size: 13px;
  }
  .ev-rail {
    padding: 14px 16px;
  }
  .ev-rail__date {
    font-size: 17px;
  }
  .ev-grid {
    grid-template-columns: repeat(12, minmax(0, 1fr));
    gap: 14px;
    margin-top: 16px;
  }
  .ev-card {
    padding: 20px 20px 18px;
    border-radius: 24px;
  }
  @media (hover: hover) {
    .ev-card:hover {
      border-color: rgba(255, 255, 255, 0.18);
    }
  }
  .ev-card--annual,
  .ev-card--invite {
    grid-column: span 7;
  }
  .ev-card--return,
  .ev-card--wallet {
    grid-column: span 5;
  }
  .ev-grid--calm .ev-card--invite,
  .ev-grid--calm .ev-card--wallet,
  .ev-grid--calm .ev-card--plans {
    grid-column: span 4;
  }
  .ev-card__title {
    font-size: 13.5px;
  }
  .ev-card__value {
    font-size: 29px;
  }
  .ev-card__desc {
    font-size: 13.5px;
  }
}

/* 超窄屏（≤359px）：翻牌再收一档，保证 4 组不换行、不横向溢出 */
@media (max-width: 359px) {
  .ev-count {
    padding: 12px 10px 10px;
  }
  .ev-count__row {
    gap: 2px;
  }
  .ev-count__plate {
    min-width: 38px;
    padding: 8px 4px 7px;
  }
  .ev-count__plate b {
    font-size: 20px;
  }
  .ev-count__unit--days .ev-count__plate {
    min-width: 48px;
    padding: 8px 5px 7px;
  }
  .ev-count__unit--days .ev-count__plate b {
    font-size: 23px;
  }
  .ev-count__colon {
    padding: 0 1px;
    height: 36px;
  }
  .ev-rail {
    padding: 10px 8px;
    gap: 5px;
  }
  .ev-rail__date {
    font-size: 13px;
  }
  .ev-rail__chip {
    padding: 3px 6px;
    font-size: 10.5px;
  }
}

/* ============================================================
   浅色主题（html[data-theme='light']）：暖纸底 + 白卡 + 深金箔
   ============================================================ */
html[data-theme='light'] .ev-page {
  --ink: #17140f;
  --ink2: #5d554a;
  --line: #e7e0d5;
  --paper: #f7f5f0;
  --paper2: #efeae1;
  --paper-card: #ffffff;
  --gold: #9a6520;
}
html[data-theme='light'] .ev-page::before {
  background: radial-gradient(72% 100% at 46% 0%, rgba(245, 193, 101, 0.16) 0%, rgba(245, 193, 101, 0) 72%);
}
html[data-theme='light'] .ev-retry:focus-visible,
html[data-theme='light'] .ev-cta:focus-visible,
html[data-theme='light'] .ev-linkbtn:focus-visible,
html[data-theme='light'] .ev-pill:focus-visible {
  outline-color: #17140f;
}
html[data-theme='light'] .ev-hero {
  border-color: #e8e1d5;
  background:
    radial-gradient(110% 85% at 0% 0%, rgba(255, 196, 150, 0.5) 0%, rgba(255, 196, 150, 0) 48%),
    radial-gradient(95% 80% at 100% 0%, rgba(167, 243, 208, 0.44) 0%, rgba(167, 243, 208, 0) 52%),
    radial-gradient(100% 75% at 58% 118%, rgba(214, 207, 255, 0.55) 0%, rgba(214, 207, 255, 0) 62%),
    linear-gradient(158deg, #fffdf9 0%, #f8f3ea 52%, #f2ede4 100%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.85),
    0 1px 1px rgba(40, 30, 15, 0.05),
    0 6px 12px -8px rgba(90, 70, 40, 0.14),
    0 22px 40px -22px rgba(90, 70, 40, 0.28);
}
html[data-theme='light'] .ev-hero--calm {
  background:
    radial-gradient(95% 80% at 100% 0%, rgba(167, 243, 208, 0.32) 0%, rgba(167, 243, 208, 0) 52%),
    radial-gradient(100% 75% at 22% 118%, rgba(214, 207, 255, 0.4) 0%, rgba(214, 207, 255, 0) 62%),
    linear-gradient(158deg, #fffdf9 0%, #f5f2ec 52%, #efebe3 100%);
}
html[data-theme='light'] .ev-curtain {
  display: none;
}
html[data-theme='light'] .ev-grain {
  opacity: 0.1;
  mix-blend-mode: multiply;
}
html[data-theme='light'] .ev-strip {
  background-image: repeating-linear-gradient(to bottom, rgba(23, 20, 15, 0.22) 0 6px, transparent 6px 16px);
  opacity: 0.6;
}
html[data-theme='light'] .ev-eyebrow {
  border-color: rgba(23, 20, 15, 0.13);
  background: rgba(255, 255, 255, 0.66);
  color: #5a4d3d;
}
html[data-theme='light'] .ev-eyebrow__dot {
  background: #16a34a;
  box-shadow: 0 0 0 3px rgba(22, 163, 74, 0.16);
}
html[data-theme='light'] .ev-title {
  color: #16130e;
}
html[data-theme='light'] .ev-title__year {
  color: rgba(23, 20, 15, 0.42);
}
html[data-theme='light'] .ev-title__to {
  background: linear-gradient(180deg, #1c1710 0%, #8a4d0c 100%);
  -webkit-background-clip: text;
  background-clip: text;
  color: transparent;
  -webkit-text-fill-color: transparent;
}
html[data-theme='light'] .ev-sub {
  color: #5d554a;
}
html[data-theme='light'] .ev-sub b {
  color: #16130e;
}
html[data-theme='light'] .ev-count {
  border-color: #e9e2d7;
  background: rgba(255, 255, 255, 0.72);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.8), 0 10px 30px rgba(90, 70, 40, 0.06);
}
html[data-theme='light'] .ev-count::after {
  background: radial-gradient(220px circle at var(--mx) var(--my), rgba(245, 193, 101, 0.22), rgba(245, 193, 101, 0) 70%);
}
html[data-theme='light'] .ev-count__label {
  color: #6b6052;
}
html[data-theme='light'] .ev-count__plate {
  border-color: #e6ded2;
  background: linear-gradient(180deg, #ffffff 0%, #fbf8f3 49%, #f3eee5 51%, #ece6db 100%);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.95), inset 0 -1px 0 rgba(120, 100, 70, 0.12), 0 4px 10px -5px rgba(90, 70, 40, 0.22);
}
html[data-theme='light'] .ev-count__plate::before {
  background: rgba(70, 55, 35, 0.2);
  box-shadow: 0 1px 0 rgba(255, 255, 255, 0.85);
}
html[data-theme='light'] .ev-count__plate b {
  color: #16130e;
}
html[data-theme='light'] .ev-count__unit--days .ev-count__plate {
  border-color: rgba(180, 83, 9, 0.26);
}
html[data-theme='light'] .ev-count__unit--days .ev-count__plate b {
  color: #9a4a08;
}
html[data-theme='light'] .ev-count__unit--sec .ev-count__plate b {
  color: #b45309;
}
html[data-theme='light'] .ev-count__cap {
  color: #8a7f70;
}
html[data-theme='light'] .ev-count__colon b {
  background: rgba(23, 20, 15, 0.3);
}
html[data-theme='light'] .ev-count__until {
  color: #8a7f70;
}
html[data-theme='light'] .ev-count__open {
  border-color: #e6dfd3;
  background: rgba(255, 255, 255, 0.7);
  color: #5d554a;
}
/* 主 CTA 浅色：白玻璃底 + border-box 彩虹环（与 AxButton 浅色主钮同机制） */
html[data-theme='light'] .ev-cta--prism {
  border: 2px solid transparent;
  color: #17140f;
  background:
    linear-gradient(#fffdf9, #fffdf9) padding-box,
    var(--ax-rainbow-border-flow) border-box,
    var(--ax-rainbow) border-box;
  background-size: 100% 100%, 200% 100%, 100% 100%;
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.7), var(--ax-shadow-card-l);
  backdrop-filter: none;
  -webkit-backdrop-filter: none;
  animation: ev-pill-flow 7s linear infinite;
}
html[data-theme='light'] .ev-cta--prism::before,
html[data-theme='light'] .ev-cta--prism::after {
  display: none;
}
html[data-theme='light'] .ev-cta--prism:active {
  filter: none;
  box-shadow: inset 0 2px 6px rgba(90, 70, 40, 0.22), inset 0 1px 0 rgba(255, 255, 255, 0.5);
}
html[data-theme='light'] .ev-cta--glass {
  border-color: #e2dbcf;
  background: linear-gradient(180deg, rgba(255, 255, 255, 0.9) 0%, rgba(252, 249, 243, 0.82) 100%);
  color: #2a241d;
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.9), 0 4px 10px -6px rgba(90, 70, 40, 0.22);
}
html[data-theme='light'] .ev-cta--glass:active {
  box-shadow: inset 0 2px 6px rgba(90, 70, 40, 0.2);
  border-color: #d6cec1;
}
@media (hover: hover) {
  html[data-theme='light'] .ev-cta--prism:hover {
    box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.7), var(--ax-shadow-card-l-hover);
  }
  html[data-theme='light'] .ev-cta--glass:hover {
    border-color: #cfc6b7;
    background: linear-gradient(180deg, #ffffff 0%, #fbf8f2 100%);
  }
}
html[data-theme='light'] .ev-ticket {
  background:
    radial-gradient(120% 100% at 100% 0%, rgba(245, 193, 101, 0.22) 0%, rgba(245, 193, 101, 0) 55%),
    linear-gradient(165deg, #ffffff 0%, #fbf8f2 100%);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.9),
    0 1px 1px rgba(40, 30, 15, 0.05),
    0 8px 14px -8px rgba(90, 70, 40, 0.16),
    0 22px 40px -22px rgba(90, 70, 40, 0.26);
}
html[data-theme='light'] .ev-ticket::before {
  background: linear-gradient(135deg, rgba(180, 110, 30, 0.65) 0%, rgba(180, 110, 30, 0.14) 26%, rgba(23, 20, 15, 0.06) 50%, rgba(180, 110, 30, 0.2) 76%, rgba(180, 110, 30, 0.5) 100%);
}
html[data-theme='light'] .ev-ticket.is-lit::before {
  background:
    radial-gradient(180px circle at var(--mx) var(--my), rgba(210, 140, 40, 0.75) 0%, rgba(210, 140, 40, 0) 70%),
    linear-gradient(135deg, rgba(180, 110, 30, 0.65) 0%, rgba(180, 110, 30, 0.14) 26%, rgba(23, 20, 15, 0.06) 50%, rgba(180, 110, 30, 0.2) 76%, rgba(180, 110, 30, 0.5) 100%);
}
html[data-theme='light'] .ev-ticket--calm::before {
  background: linear-gradient(135deg, rgba(23, 20, 15, 0.26) 0%, rgba(23, 20, 15, 0.05) 30%, rgba(23, 20, 15, 0.03) 55%, rgba(23, 20, 15, 0.08) 78%, rgba(23, 20, 15, 0.22) 100%);
}
html[data-theme='light'] .ev-ticket--calm.is-lit::before {
  background:
    radial-gradient(180px circle at var(--mx) var(--my), rgba(23, 20, 15, 0.5) 0%, rgba(23, 20, 15, 0) 70%),
    linear-gradient(135deg, rgba(23, 20, 15, 0.26) 0%, rgba(23, 20, 15, 0.05) 30%, rgba(23, 20, 15, 0.03) 55%, rgba(23, 20, 15, 0.08) 78%, rgba(23, 20, 15, 0.22) 100%);
}
html[data-theme='light'] .ev-ticket__tag {
  color: #9a6520;
}
html[data-theme='light'] .ev-ticket__no {
  color: #9a8f80;
}
html[data-theme='light'] .ev-ticket__hero {
  color: #16130e;
}
html[data-theme='light'] .ev-ticket__plus {
  color: #b45309;
}
html[data-theme='light'] .ev-ticket__num {
  background: linear-gradient(180deg, #1c1710 0%, #8a4d0c 100%);
  -webkit-background-clip: text;
  background-clip: text;
  color: transparent;
  -webkit-text-fill-color: transparent;
}
html[data-theme='light'] .ev-ticket__unit {
  color: #6b6052;
}
html[data-theme='light'] .ev-ticket__cap {
  color: #5d554a;
}
html[data-theme='light'] .ev-ticket__perf {
  background-image: repeating-linear-gradient(to right, rgba(23, 20, 15, 0.22) 0 5px, transparent 5px 11px);
}
html[data-theme='light'] .ev-ticket__perf::before,
html[data-theme='light'] .ev-ticket__perf::after {
  background: #f7f5f0;
  box-shadow: inset 0 0 0 1px #e8e1d5;
}
html[data-theme='light'] .ev-ticket__row dt {
  color: #7a6f60;
}
html[data-theme='light'] .ev-ticket__row dd {
  color: #17140f;
}
html[data-theme='light'] .ev-ticket--calm .ev-ticket__row dd {
  color: #3a332b;
}
html[data-theme='light'] .ev-ticket__fine {
  border-top-color: #efe8dd;
  color: #938878;
}
html[data-theme='light'] .ev-ticket__code {
  opacity: 0.32;
}
html[data-theme='light'] .ev-ticket__code i {
  background-image: repeating-linear-gradient(
    90deg,
    rgba(23, 20, 15, 0.9) 0 2px,
    transparent 2px 5px,
    rgba(23, 20, 15, 0.9) 5px 6px,
    transparent 6px 10px,
    rgba(23, 20, 15, 0.9) 10px 13px,
    transparent 13px 15px,
    rgba(23, 20, 15, 0.9) 15px 16px,
    transparent 16px 21px
  );
}
html[data-theme='light'] .ev-ticket__calm-title {
  color: #17140f;
}
html[data-theme='light'] .ev-persona {
  border-color: #e8e1d5;
  background:
    radial-gradient(110% 130% at 100% 0%, rgba(221, 214, 254, 0.5) 0%, rgba(221, 214, 254, 0) 55%),
    linear-gradient(160deg, #ffffff 0%, #fbf8f2 100%);
  box-shadow: var(--ax-shadow-card-l);
}
html[data-theme='light'] .ev-persona--return {
  background:
    radial-gradient(110% 130% at 100% 0%, rgba(253, 211, 158, 0.55) 0%, rgba(253, 211, 158, 0) 55%),
    linear-gradient(160deg, #fffdf9 0%, #fbf5ec 100%);
}
html[data-theme='light'] .ev-persona--member {
  background:
    radial-gradient(110% 130% at 100% 0%, rgba(187, 247, 208, 0.5) 0%, rgba(187, 247, 208, 0) 55%),
    linear-gradient(160deg, #ffffff 0%, #f7faf8 100%);
}
html[data-theme='light'] .ev-persona--new {
  background:
    radial-gradient(110% 130% at 100% 0%, rgba(199, 210, 254, 0.5) 0%, rgba(199, 210, 254, 0) 55%),
    linear-gradient(160deg, #ffffff 0%, #f8f7fd 100%);
}
html[data-theme='light'] .ev-persona::after,
html[data-theme='light'] .ev-card::after {
  background: radial-gradient(240px circle at var(--mx) var(--my), rgba(245, 193, 101, 0.26), rgba(245, 193, 101, 0) 70%);
}
html[data-theme='light'] .ev-persona::before,
html[data-theme='light'] .ev-card::before {
  background: radial-gradient(200px circle at var(--mx) var(--my), rgba(180, 110, 30, 0.55) 0%, rgba(180, 110, 30, 0) 72%);
}
html[data-theme='light'] .ev-persona__badge {
  border-color: #e8e0d3;
  background: rgba(255, 255, 255, 0.8);
  color: #9a6520;
}
html[data-theme='light'] .ev-persona--member .ev-persona__badge {
  color: #0e7490;
}
html[data-theme='light'] .ev-persona--new .ev-persona__badge {
  color: #4f46e5;
}
html[data-theme='light'] .ev-persona__date {
  color: #7a6f60;
}
html[data-theme='light'] .ev-persona__date b {
  color: #17140f;
}
html[data-theme='light'] .ev-persona__title {
  color: #16130e;
}
html[data-theme='light'] .ev-persona__line {
  color: #4a4238;
}
html[data-theme='light'] .ev-persona__note {
  color: #7a6f60;
}
html[data-theme='light'] .ev-rail {
  border-color: #e9e2d7;
  background: rgba(255, 253, 249, 0.85);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.8);
}
html[data-theme='light'] .ev-rail__cap {
  color: #8a7f70;
}
html[data-theme='light'] .ev-rail__date {
  color: #5d554a;
}
html[data-theme='light'] .ev-rail__node--next .ev-rail__date {
  color: #8a4d0c;
}
html[data-theme='light'] .ev-rail__line {
  background: linear-gradient(90deg, rgba(23, 20, 15, 0.08), rgba(180, 110, 30, 0.55));
}
html[data-theme='light'] .ev-rail__chip {
  border-color: rgba(180, 83, 9, 0.3);
  background: rgba(245, 193, 101, 0.22);
  color: #8a4d0c;
}
html[data-theme='light'] .ev-linkbtn {
  border-color: #ddd5c8;
  background: linear-gradient(180deg, #ffffff 0%, #faf7f1 100%);
  color: #17140f;
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.9), var(--ax-shadow-card-l);
}
html[data-theme='light'] .ev-linkbtn:active {
  border-color: #cfc6b7;
  box-shadow: inset 0 2px 6px rgba(90, 70, 40, 0.2);
}
html[data-theme='light'] .ev-persona__until {
  color: #7a6f60;
}
html[data-theme='light'] .ev-card {
  border-color: #e8e1d5;
  background:
    radial-gradient(130% 120% at 0% 0%, rgba(245, 193, 101, 0.1) 0%, rgba(255, 255, 255, 0) 55%),
    #ffffff;
  box-shadow: var(--ax-shadow-card-l);
}
html[data-theme='light'] .ev-card--annual {
  background:
    radial-gradient(130% 120% at 0% 0%, rgba(245, 193, 101, 0.2) 0%, rgba(255, 255, 255, 0) 56%),
    #ffffff;
}
html[data-theme='light'] .ev-card--return {
  background:
    radial-gradient(130% 120% at 0% 0%, rgba(253, 186, 176, 0.24) 0%, rgba(255, 255, 255, 0) 56%),
    #ffffff;
}
html[data-theme='light'] .ev-card--invite {
  background:
    radial-gradient(130% 120% at 0% 0%, rgba(165, 243, 252, 0.32) 0%, rgba(255, 255, 255, 0) 56%),
    #ffffff;
}
html[data-theme='light'] .ev-card--wallet {
  background:
    radial-gradient(130% 120% at 0% 0%, rgba(199, 210, 254, 0.36) 0%, rgba(255, 255, 255, 0) 56%),
    #ffffff;
}
html[data-theme='light'] .ev-card--plans {
  background:
    radial-gradient(130% 120% at 0% 0%, rgba(245, 193, 101, 0.18) 0%, rgba(255, 255, 255, 0) 56%),
    #ffffff;
}
@media (min-width: 900px) {
  @media (hover: hover) {
    html[data-theme='light'] .ev-card:hover {
      border-color: #d6cec1;
    }
  }
}
html[data-theme='light'] .ev-card__icon {
  border-color: #ece4d8;
  background: #faf6ee;
}
html[data-theme='light'] .ev-card__icon--gold {
  color: #b45309;
  border-color: rgba(180, 83, 9, 0.22);
  background: linear-gradient(180deg, rgba(245, 193, 101, 0.28), rgba(245, 193, 101, 0.08));
}
html[data-theme='light'] .ev-card__icon--coral {
  color: #c2410c;
  border-color: rgba(194, 65, 12, 0.2);
  background: linear-gradient(180deg, rgba(253, 186, 176, 0.4), rgba(253, 186, 176, 0.1));
}
html[data-theme='light'] .ev-card__icon--cyan {
  color: #0e7490;
  border-color: rgba(14, 116, 144, 0.2);
  background: linear-gradient(180deg, rgba(165, 243, 252, 0.45), rgba(165, 243, 252, 0.12));
}
html[data-theme='light'] .ev-card__icon--violet {
  color: #5b5bd6;
  border-color: rgba(91, 91, 214, 0.22);
  background: linear-gradient(180deg, rgba(199, 210, 254, 0.5), rgba(199, 210, 254, 0.14));
}
html[data-theme='light'] .ev-card__chip {
  border-color: #e9e1d5;
  background: #faf7f1;
  color: #6b6052;
}
html[data-theme='light'] .ev-card__chip--live,
html[data-theme='light'] .ev-card__chip--ok {
  border-color: rgba(22, 163, 74, 0.26);
  background: rgba(22, 163, 74, 0.09);
  color: #15803d;
}
html[data-theme='light'] .ev-card__chip--warn {
  border-color: rgba(180, 83, 9, 0.25);
  background: rgba(245, 193, 101, 0.2);
  color: #9a4a08;
}
html[data-theme='light'] .ev-card__chip--muted {
  color: #938878;
}
html[data-theme='light'] .ev-card__chip--soft {
  color: #6b6052;
}
html[data-theme='light'] .ev-card__title {
  color: #7a6f60;
}
html[data-theme='light'] .ev-card__value {
  color: #17140f;
}
html[data-theme='light'] .ev-card__value b {
  color: #b45309;
}
html[data-theme='light'] .ev-card--return .ev-card__value b {
  color: #c2410c;
}
html[data-theme='light'] .ev-card--invite .ev-card__value b {
  color: #0e7490;
}
html[data-theme='light'] .ev-card__desc {
  color: #5d554a;
}
html[data-theme='light'] .ev-card__meta {
  border-top-color: #efe8dd;
  color: #8a7f70;
}
html[data-theme='light'] .ev-card__meta b {
  color: #2a241d;
}
html[data-theme='light'] .ev-card__hint {
  color: #938878;
}
html[data-theme='light'] .ev-pill {
  border-color: #e2dbcf;
  background: linear-gradient(180deg, #ffffff 0%, #fbf8f3 100%);
  color: #2a241d;
}
@media (hover: hover) {
  html[data-theme='light'] .ev-pill--glass:hover {
    border-color: #cfc6b7;
    background: #ffffff;
  }
}
html[data-theme='light'] .ev-pill--prism {
  border: 1.5px solid transparent;
  background:
    linear-gradient(#fffdf9, #fffdf9) padding-box,
    var(--ax-rainbow-border-flow) border-box,
    var(--ax-rainbow) border-box;
  background-size: 100% 100%, 200% 100%, 100% 100%;
  color: #17140f;
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.7);
}
html[data-theme='light'] .ev-footnote {
  color: #938878;
}
html[data-theme='light'] .ev-retry {
  border-color: #e2dbcf;
  background: #ffffff;
  color: #17140f;
}

/* 强制配色（Windows 高对比等）：指针流光层没有语义，直接撤掉 */
@media (forced-colors: active) {
  .ev-card::after,
  .ev-card::before,
  .ev-persona::after,
  .ev-persona::before,
  .ev-ticket::after,
  .ev-ticket::before,
  .ev-count::after {
    display: none;
  }
  .ev-card,
  .ev-ticket,
  .ev-persona {
    border: 1px solid CanvasText;
  }
}

@media (prefers-reduced-motion: reduce) {
  .ev-eyebrow__dot,
  .ev-card__chip--live i,
  .ev-cta--prism,
  .ev-cta--prism::before,
  .ev-pill--prism,
  .ev-count__plate b {
    animation: none;
  }
  .ev-card::before,
  .ev-card::after,
  .ev-persona::before,
  .ev-persona::after,
  .ev-ticket::before,
  .ev-count::after {
    transition: none;
  }
}
</style>
