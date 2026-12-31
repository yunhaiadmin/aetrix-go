<template>
  <!-- 桌面并壳（2026-11-14 统一壳单）：≥769px 经闸门进用户中心壳；手机原样 -->
  <AxAccountShellGate>
  <div class="sub-page">
    <header class="sub-head">
      <button type="button" class="sub-back" aria-label="返回" @click="goBack">
        <ChevronLeft :size="24" aria-hidden="true" />
      </button>
      <div class="sub-head__text">
        <h1 class="sub-title">订阅服务</h1>
        <p class="sub-sub">升级套餐，解锁更多流量、设备与子账户。</p>
      </div>
      <!-- 移动端顶栏右钮（2026-12-08 移动端全量 pass 第一批 P3）：
           本页手机端不再叠全局 AxTopBar 标志行（见 App.vue），
           页头自带返回＋标题＋前往流媒体，与友站顶栏同形；桌面端隐藏 -->
      <AxWatchPill class="sub-head__watch" />
    </header>

    <main class="sub-body">
      <!-- 加载态（2026-12-08 移动端全量 pass 第一批 P3 补遗 2）：
           进场加载中只出转圈＋「正在加载…」（站内统一加载态口径，
           见 ax-tokens.css ax-spin／AxTable）；此前初值 plans=[] 会
           直接落入下方的「套餐暂未上架」错误分支，进场每次必闪一次
           错误态（f0023 实证），套餐明明已上架时这句文案本身就是错的。
           错误态只在加载完成后真无套餐／真失败时出。
           注：本页 2026-11-18 曾按用户口径删全页加载层，此处转圈是
           本次修单明令恢复的加载态（友站 f0015 同位置就是转圈）。 -->
      <div v-if="loading" class="sub-loading" role="status" aria-label="正在加载套餐">
        <span class="sub-loading__spin" aria-hidden="true"></span>
        <span>正在加载…</span>
      </div>

      <div v-else-if="loadError" class="sub-state">
        <p>订阅加载失败，请稍后重试</p>
        <button type="button" class="sub-retry" @click="loadAll">重试</button>
      </div>

      <div v-else-if="!plansEnabled && !walletEnabled" class="sub-state">
        <p>订阅购买暂未开启，稍后再来看看</p>
        <button type="button" class="sub-retry" @click="loadAll">刷新看看</button>
      </div>

      <div v-else-if="plans.length === 0" class="sub-state">
        <p>套餐暂未上架，稍后再来看看</p>
        <button type="button" class="sub-retry" @click="loadAll">刷新看看</button>
      </div>

      <div v-else class="sub-layout">
        <div class="sub-main">
        <!-- 线路切换（照友站订阅页形态，2026-12-30 用户亲令补国内移动直连）：
             分段 = 账号卡真实下发的线路大类（国内直连 / 国际线路），
             权益分开、只含所选大类，套餐随切换改名改价，切换改
             说明文案与套餐卡「包含线路」；线路接口拿不到时回退套餐
             line_name 一组，不虚构不存在的线路 -->
        <div class="sub-line-head">
          <div ref="realmSegRef" class="sub-seg" role="tablist" aria-label="选择线路">
            <!-- 滑动指示器（微动效线 B）：独立胶囊，弹性跟随选中段 -->
            <span
              class="sub-seg__thumb"
              :class="{ 'sub-seg__thumb--ready': realmThumbReady }"
              :style="{
                width: `${realmThumbWidth}px`,
                height: `${realmThumbHeight}px`,
                transform: `translate3d(${realmThumbX}px, ${realmThumbY}px, 0)`,
              }"
              aria-hidden="true"
            ></span>
            <button
              v-for="opt in lineOptions"
              :key="opt.value"
              type="button"
              role="tab"
              class="sub-seg__item"
              :class="{ 'sub-seg__item--on': opt.value === selectedLine }"
              :aria-selected="opt.value === selectedLine"
              @click="selectedLine = opt.value"
            >{{ opt.label }}</button>
          </div>
          <p v-if="lineDesc" class="sub-line-desc">{{ lineDesc }}</p>
        </div>

        <!-- 桌面端两列对照表（2026-12-08 批 B 第 10 项，≥769px 显示）：
             列头“套餐/价格”＋对比行（复用 compareRows）＋每列底部按钮
             （升级 / 当前套餐禁用）；移动端保留纵向卡片列表 -->
        <section class="sub-compare" aria-label="套餐对比">
          <div class="sub-compare__table">
            <div class="sub-compare__row sub-compare__row--head">
              <span class="sub-compare__label">套餐</span>
              <div v-for="plan in realmPlans" :key="plan.id" class="sub-compare__cell">
                <span class="sub-compare__name">{{ displayName(plan) }}</span>
                <span class="sub-compare__price">${{ fmtPrice(monthlyOf(plan)) }}<small> / 月</small></span>
                <span class="sub-compare__annual">年付 ${{ fmtPrice(listPriceFor(plan, 12)) }}</span>
              </div>
            </div>
            <div v-for="row in compareRows" :key="row.label" class="sub-compare__row">
              <span class="sub-compare__label">{{ row.label }}</span>
              <span v-for="(cell, ci) in row.cells" :key="ci" class="sub-compare__cell">{{ cell }}</span>
            </div>
            <div class="sub-compare__row sub-compare__row--foot">
              <span class="sub-compare__label"></span>
              <div v-for="plan in realmPlans" :key="plan.id" class="sub-compare__cell">
                <button
                  v-if="isCurrent(plan)"
                  type="button"
                  class="sub-btn"
                  disabled
                >当前套餐</button>
                <button
                  v-else
                  type="button"
                  class="sub-btn sub-btn--primary"
                  :disabled="orderBusy || !walletEnabled || plan.purchase_enabled === false"
                  @click="buyPlan(plan)"
                >{{ crossLineFor(plan) ? '切换线路' : '升级' }}</button>
              </div>
            </div>
          </div>
        </section>

        <!-- 套餐纵向全宽卡片列表（照友站 f039/f036）：一档一卡；
             选中档白卡＋轻阴影，未选档无卡底；卡头单选圈＋档名＋右侧价格，
             分隔线下规格逐行（标签灰小字／值中黑） -->
        <section class="plan-list" aria-label="选择套餐">
          <article
            v-for="(plan, pi) in realmPlans"
            :key="plan.id"
            class="plan-card"
            :class="{ 'plan-card--on': plan.id === selectedPlanId }"
            @click="selectedPlanId = plan.id"
          >
            <div class="plan-card__head">
              <span class="plan-radio" :class="{ 'plan-radio--on': plan.id === selectedPlanId }" aria-hidden="true"></span>
              <span class="plan-card__name">{{ displayName(plan) }}</span>
              <span class="plan-badges">
                <span class="plan-badge">{{ planBadge(plan) }}</span>
                <span v-if="isCurrent(plan)" class="plan-badge plan-badge--on">当前</span>
                <span v-else-if="plan.id === selectedPlanId" class="plan-badge plan-badge--on">已选</span>
              </span>
            </div>
            <!-- 价格块（照友站 2026-12-30 录屏）：USD 小字＋大字月价在
                 档名下方左对齐，年付行带「比月付少」差额（年付＝11×月价，
                 差额即一个月月价，前端同口径展示） -->
            <div class="plan-card__pricebox">
              <span class="plan-card__price">
                <span class="plan-card__usd">USD</span>
                <span class="plan-card__amount">{{ trimPrice(monthlyOf(plan)) }}</span>
                <small> / 月</small>
              </span>
              <span class="plan-card__annual">年付 USD {{ trimPrice(listPriceFor(plan, 12)) }} · 比月付少 ${{ trimPrice(monthlyOf(plan)) }}</span>
            </div>
            <div class="plan-specs">
              <div v-for="row in compareRows" :key="row.label" class="plan-spec">
                <span class="plan-spec__label">{{ row.label }}</span>
                <span class="plan-spec__value">{{ specValue(row, plan, pi) }}</span>
              </div>
            </div>
          </article>
        </section>

        <!-- 订阅时长（照友站 f036）：页内平铺——滑杆 1–12 个月＋1/3/6/年付分段；
             3/6 个月无折扣，仅年付＝11×月价（现行计价口径不变） -->
        <section class="sub-dur" aria-label="订阅时长">
          <div class="sub-dur__head">
            <span class="sub-dur__label">订阅时长</span>
            <span class="sub-dur__value"><b :key="months" class="sub-dur__num">{{ months }}</b> 个月{{ months === 12 ? '（年付）' : '' }}</span>
          </div>
          <!-- 月数滑杆（微动效线 B）：自定义弹性拇指 + 跟随数值气泡；
               原生 range 保留键盘/触控/无障碍语义，只把拇指与轨道视觉交给外层 -->
          <div
            ref="sliderWrapRef"
            class="sub-slider-wrap"
            :class="{ 'sub-slider-wrap--active': sliderActive, 'sub-slider-wrap--dragging': sliderDragging }"
          >
            <span class="sub-slider__bubble" :style="{ transform: `translate3d(${bubbleX}px, 0, 0)` }" aria-hidden="true">
              <span ref="sliderBubbleRef" class="sub-slider__bubble-in">{{ sliderBubbleText }}</span>
            </span>
            <input
              type="range"
              min="1"
              max="12"
              step="1"
              :value="months"
              class="sub-slider"
              :style="{ '--fill': sliderFill }"
              aria-label="选择订阅时长（月）"
              :aria-valuetext="`${months} 个月`"
              @input="onMonthsSlider"
              @pointerdown="onSliderDown"
              @pointerup="onSliderRelease"
              @pointercancel="onSliderRelease"
              @keydown="onSliderKeydown"
              @blur="onSliderRelease"
            />
            <span
              class="sub-slider__thumb"
              :class="{ 'sub-slider__thumb--ready': sliderReady }"
              :style="{ transform: `translate3d(${sliderThumbX}px, 0, 0)` }"
              aria-hidden="true"
            >
              <i class="sub-slider__knob"></i>
            </span>
          </div>
          <div ref="capsRef" class="sub-dur__caps" role="group" aria-label="订阅时长快捷选择">
            <span
              class="sub-cap__thumb"
              :class="{ 'sub-cap__thumb--ready': capsThumbReady }"
              :style="{
                width: `${capsThumbWidth}px`,
                height: `${capsThumbHeight}px`,
                transform: `translate3d(${capsThumbX}px, ${capsThumbY}px, 0)`,
              }"
              aria-hidden="true"
            ></span>
            <button
              v-for="cap in MONTH_CAPS"
              :key="cap.months"
              type="button"
              class="sub-cap"
              :class="{ 'sub-cap--on': months === cap.months }"
              :aria-pressed="months === cap.months"
              @click="months = cap.months"
            >{{ cap.label }}</button>
          </div>
          <p class="sub-dur__hint">年付按 11 个月计价，等于送 1 个月<template v-if="promo?.active">；跨年活动期年卡再送 {{ promo.annual_bonus_days }} 天</template></p>
        </section>

        <!-- 不退款提示（照友站订阅页橙色提示条，2026-12-30 补齐） -->
        <p class="sub-norefund" role="note">
          <ShieldAlert :size="16" aria-hidden="true" />
          <span>会员开通后不支持退款，首次使用建议先按月体验。</span>
        </p>

        <!-- 优惠码（照友站页内形态）：接现有 coupon 试算口，与下单同一套口径 -->
        <div v-if="couponEnabled" class="sub-coupon">
          <p class="sub-coupon__label">优惠码（可选）</p>
          <div class="sub-coupon__row">
            <label class="sub-coupon__box">
              <Tag :size="16" aria-hidden="true" />
              <input
                v-model="couponInput"
                class="sub-coupon__input"
                type="text"
                placeholder="输入优惠码，预览时核对"
                aria-label="优惠码（可选）"
                maxlength="64"
                autocomplete="off"
                :disabled="!!appliedCoupon"
                @keydown.enter.prevent="applyCoupon"
              />
            </label>
            <button
              v-if="!appliedCoupon"
              type="button"
              class="sub-coupon__apply"
              :disabled="!couponInput.trim() || couponApplying || !selectedPlan"
              @click="applyCoupon"
            >{{ couponApplying ? '验券中…' : '应用' }}</button>
            <button
              v-else
              type="button"
              class="sub-coupon__apply"
              aria-label="移除优惠券"
              @click="clearCoupon"
            >移除</button>
          </div>
          <p v-if="appliedCoupon" class="sub-coupon__ok">优惠券 <b>{{ appliedCoupon }}</b> 已应用，下单自动抵扣</p>
          <p v-else-if="couponError" class="sub-coupon__err">{{ couponError }}</p>
        </div>

        <!-- 所有线路与套餐均包含（照友站订阅页下半段，2026-12-30 补齐；
             文案按我方定版：第三方客户端弹幕由用户自填 API，服务端不供） -->
        <section class="sub-included" aria-label="所有线路与套餐均包含">
          <h2 class="sub-included__title">所有线路与套餐均包含</h2>
          <p class="sub-included__sub">全系核心功能完整开放，不按档位区分；价格以美元计。</p>
          <div class="sub-included__list">
            <article v-for="item in INCLUDED_ITEMS" :key="item.title" class="sub-included__card">
              <span class="sub-included__icon" aria-hidden="true">
                <component :is="item.icon" :size="20" />
              </span>
              <span class="sub-included__text">
                <b>{{ item.title }}</b>
                <span>{{ item.body }}</span>
              </span>
            </article>
          </div>
        </section>

        </div>

        <!-- 独立结算卡（2026-12-08 批 B 第 10 项）：订单概要＋结算明细＋主钮；
             桌面端为右侧栏（吸底栏隐藏），移动端为内容末尾的卡片
             （卡内主钮隐藏，仍走吸底栏） -->
        <aside class="sub-side">
          <section class="sub-order" aria-label="订单概要">
            <h2 class="sub-order__title">订单概要</h2>
            <p v-if="selectedPlan" class="sub-order__line">
              {{ displayName(selectedPlan) }} · {{ months }} 个月 {{ moneyText(payableTotal) }} {{ cycleText }} · {{ selectedLine }}
            </p>
            <!-- 结算明细（周期／抵扣／余额；原页内小字行，移入结算卡） -->
            <section v-if="selectedPlan" class="sub-summary" aria-label="结算明细">
              <div class="sum-row">
                <span>续费周期</span>
                <b>{{ cycleText }}</b>
              </div>
              <div v-if="couponCut > 0" class="sum-row sum-row--cut">
                <span>{{ couponCutLabel }}</span>
                <b>−{{ moneyText(couponCut) }}</b>
              </div>
              <div v-if="switchCredit > 0" class="sum-row sum-row--cut">
                <span>旧套餐已抵扣</span>
                <b>−{{ moneyText(switchCredit) }}</b>
              </div>
              <div class="sum-row">
                <span>钱包余额</span>
                <b>{{ moneyText(walletBalance) }}</b>
              </div>
              <p v-if="selectedPlan && selectedPlan.purchase_enabled === false" class="sum-note" role="alert">该套餐暂未开放购买</p>
              <p v-if="!walletEnabled" class="sum-note">钱包暂未开启，暂时无法购买</p>
              <p v-else-if="balanceShortfall > 0" class="sum-note" role="alert">
                钱包余额不足，还差 ${{ fmtPrice(balanceShortfall) }}，充值后即可购买
              </p>
            </section>
            <button
              type="button"
              class="sub-sticky__cta sub-order__cta"
              :disabled="ctaDisabled"
              @click="openConfirm"
            >{{ ctaText }}</button>
          </section>
        </aside>
      </div>

      <!-- 团队方案提示条（照友站订阅页底部第二入口，2026-11-18 团队批 2）：
           起订量读团队配置、不写死；团队接口不可用时整条不渲染 -->
      <p v-if="!loading && teamHintMinGb != null" class="sub-team-hint">
        需要更多流量或子账户？团体方案起订 {{ formatGb(teamHintMinGb) }} 流量，
        子账户数量按流量自动计算，适合家庭、工作室或团队共享。
        <button type="button" class="sub-team-hint__link" @click="goTeam">了解团体方案</button>
      </p>
    </main>

    <!-- 吸底结算栏（照友站 f039/f036）：常驻底部——左已选套餐·时长＋总价，
         右彩虹主钮；点主钮仍先弹确认弹窗算明细账（业务口径不变） -->
    <footer v-if="!loading && selectedPlan && realmPlans.length" class="sub-sticky">
      <div class="sub-sticky__inner">
        <div class="sub-sticky__left">
          <span class="sub-sticky__name">{{ displayName(selectedPlan) }} · {{ months }} 个月</span>
          <span class="sub-sticky__total"><span :key="String(payableTotal)" class="sub-sticky__amount">{{ moneyText(payableTotal) }}</span><s v-if="savedTotal > 0">{{ moneyText(listTotal) }}</s>
          <!-- 人民币换算（照友站吸底栏同行小字）：汇率取钱包接口下发的
               生效汇率 topup.usd2cny，取不到不渲染、不编数 -->
          <span v-if="cnyLine" class="sub-sticky__cny">{{ cnyLine }}</span></span>
        </div>
        <button
          type="button"
          class="sub-sticky__cta"
          :disabled="ctaDisabled"
          @click="openConfirm"
        >{{ ctaText }}</button>
      </div>
    </footer>

    <!-- 确认弹窗（照友站）：先算明细账，确认才扣钱包余额 -->
    <AxModal v-model="confirmOpen" :title="selectedPlan ? `订阅 ${displayName(selectedPlan)}` : '订阅'" :width="420">
      <div v-if="selectedPlan" class="cfm">
        <div class="cfm-row">
          <span>流量限额</span>
          <b>{{ trafficText(selectedPlan) }}</b>
        </div>
        <div class="cfm-row">
          <span>包含线路</span>
          <!-- 跨线路同档：原线路 → 新线路 明标，不让用户以为只是续费 -->
          <b v-if="crossLineFrom" class="cfm-line-switch">
            <span class="cfm-line-switch__from">{{ crossLineFrom }}</span>
            <span class="cfm-line-switch__arrow" aria-hidden="true">→</span>
            <span class="cfm-line-switch__to">{{ selectedLine }}{{ selectedLine === '国内直连' ? '（仅中国移动网络可用）' : '' }}</span>
          </b>
          <b v-else>{{ selectedLine }}{{ selectedLine === '国内直连' ? '（仅中国移动网络可用）' : '' }}</b>
        </div>
        <div class="cfm-row">
          <span>切换类型</span>
          <b>{{ switchTypeText }}</b>
        </div>
        <p v-if="crossLineFrom" class="cfm-line-note" role="note">
          确认后订阅线路将由「{{ crossLineFrom }}」切换为「{{ selectedLine }}」{{ selectedLine === '国内直连' ? '（仅中国移动网络可用）' : '' }}。
        </p>
        <div class="cfm-row">
          <span>当前账户余额</span>
          <b>{{ moneyText(walletBalance) }}</b>
        </div>
        <div class="cfm-row">
          <span>新套餐金额</span>
          <b>{{ moneyText(listTotal) }}</b>
        </div>
        <div v-if="couponCut > 0" class="cfm-row cfm-row--cut">
          <span>{{ couponCutLabel }}</span>
          <b>−{{ moneyText(couponCut) }}</b>
        </div>
        <div v-if="switchCredit > 0" class="cfm-row cfm-row--cut">
          <span>旧套餐已抵扣</span>
          <b>−{{ moneyText(switchCredit) }}</b>
        </div>
        <div class="cfm-row cfm-row--total">
          <span>本次需支付</span>
          <b>{{ moneyText(payableTotal) }}</b>
        </div>
        <div class="cfm-row">
          <span>购买后结余</span>
          <b :class="{ 'cfm-neg': balanceAfter < 0 }">{{ moneyText(balanceAfter) }}</b>
        </div>
        <p v-if="balanceAfter < 0" class="cfm-warn" role="alert">余额不足，还差 ${{ fmtPrice(-balanceAfter) }}</p>
        <p v-if="confirmError" class="cfm-warn" role="alert">{{ confirmError }}</p>
        <p class="sub-norefund sub-norefund--modal" role="note">
          <ShieldAlert :size="16" aria-hidden="true" />
          <span>会员开通后不支持退款。</span>
        </p>
      </div>
      <template #footer>
        <button type="button" class="cfm-btn cfm-btn--ghost" :disabled="orderBusy" @click="confirmOpen = false">返回修改</button>
        <AxButton
          v-if="balanceAfter < 0"
          variant="primary"
          size="sm"
          :dark="themeResolved === 'dark'"
          @click="goRecharge"
        >前往充值</AxButton>
        <AxButton
          v-else
          variant="primary"
          size="sm"
          :dark="themeResolved === 'dark'"
          :disabled="orderBusy || !selectedPlan"
          :aria-busy="orderBusy"
          @click="confirmBuy"
        >{{ orderBusy ? '处理中…' : '确认支付' }}</AxButton>
      </template>
    </AxModal>
  </div>
  </AxAccountShellGate>
</template>

<script setup lang="ts">
/**
 * 订阅服务（/game/account/subscribe）——2026-11-14 照友站
 * 实测形态重做（用户 22:03 亲令，四处口径全部按友站）：
 * - 时长：滑杆选 1–12 个月＋分段「1 个月/3 个月/6 个月/年付」双
 *   控件联动；3/6 个月无折扣，仅年付＝11×月价。我方套餐仍以
 *   (总价, 总天数) 存储，月价＝总价÷基准月数由后端下发
 *   （2026-11-15 起目录为友站国际线路两档：Global 国际版 $1.2/月、
 *   Global 家庭版 $3.6/月），前端不自算口径；
 * - 套餐呈现：纵向全宽卡片列表（2026-11-15 照友站录屏 f039/f036 重做，
 *   取代三列对比表——手机上第三档曾被挤出屏要横滑）；选中档白卡、
 *   未选档无卡底；线路（服）分段切换，有几组显示几组、一组不显示；
 *   套餐名与价格用我方数据；
 * - 结算：吸底结算栏常驻（已选套餐·时长＋总价＋彩虹主钮），明细行
 *   （续费周期/抵扣/余额）与优惠码在页内；点主钮先弹确认
 *   弹窗算明细账（余额/新套餐金额/旧套餐已抵扣/本需支付/购买后
 *   结余），确认才扣钱包余额——本站购买走钱包单轨（友站同形），
 *   网关下单口与充值链路不在本页；
 * - 换套餐抵扣：计价口 _price_subscription_purchase 按「旧订阅
 *   实付金额×剩余时长/总时长」真抵扣，试算口同口径下发
 *   switch_credit，前后端逐分一致；
 * - 子账号行：本站套餐没有子账号维度的数据源，整行如实显示「—」，
 *   不编造数字。
 */
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import {
  ChevronLeft, Tag, ShieldAlert, Sparkles, MessagesSquare,
  MonitorSmartphone, Gauge,
} from 'lucide-vue-next'
import AxAccountShellGate from '@/components/ax/AxAccountShellGate.vue'
import AxButton from '@/components/ax/AxButton.vue'
import AxModal from '@/components/ax/AxModal.vue'
import AxWatchPill from '@/components/ax/AxWatchPill.vue'
import { useToast } from '@/composables/useToast'
import { useSegSlider } from '@/composables/useSegSlider'
import { useTheme } from '@/composables/useTheme'
import { humanizeError } from '@/composables/usePanelApi'
import {
  couponApi,
  paymentApi,
  type CouponQuote,
  type SubscriptionPlan, type PromoInfo,
} from '@/api/economy'
import { formatBytes } from '@/api/traffic'
import { walletApi, newWalletKey, type WalletTopupInfo } from '@/api/wallet'
import { mobileSpecValue, planDisplayName, trimPrice, usdToCnyText } from '@/utils/subscriptionDisplay'
import { teamsApi, formatGb } from '@/api/team'
import { subscriptionApi, type MySubscription } from '@/api'
import { refreshEmbyAccessCard } from '@/api/emby'
import { useUserStore } from '@/stores/user'
import { useSubscriptionStore } from '@/stores/subscription'
import { loadPlayLines } from '@/composables/usePlayLines'

/** 「所有线路与套餐均包含」四卡（文案按我方定版，弹幕第三方口径：
    服务端不向第三方供弹幕，用户在用户中心取专属 API 自行接入） */
const INCLUDED_ITEMS = [
  {
    icon: Sparkles,
    title: '4K · HDR · 杜比视界',
    body: '全平台无广告高画质直出，支持网页端在线播放及 Emby / Infuse 等第三方客户端。',
  },
  {
    icon: MessagesSquare,
    title: '弹幕 & 弹幕 API',
    body: '网页播放器支持弹幕；订阅后可在用户中心获取专属弹幕 API，接入支持弹幕的第三方播放器自行设置。',
  },
  {
    icon: MonitorSmartphone,
    title: '多设备登录与云端同步',
    body: '支持多台设备登录，电视、电脑、平板与手机间实时同步片单与播放进度。',
  },
  {
    icon: Gauge,
    title: '线路测速与社区支持',
    body: '内置多节点测速工具辅助选线，配套 Telegram 社区与工单客服支持。',
  },
]

const toast = useToast()
const router = useRouter()
const { resolved: themeResolved } = useTheme()

const loading = ref(true)
const loadError = ref(false)
const plans = ref<SubscriptionPlan[]>([])
const promo = ref<PromoInfo | null>(null)
const plansEnabled = ref(true)
const walletEnabled = ref(false)
const deviceLimit = ref(0)
const downloadAllowed = ref(true)
const walletBalance = ref(0)
/** 充值信息（含生效汇率 topup.usd2cny）：吸底栏人民币换算行用；取不到不显示 */
const topupInfo = ref<WalletTopupInfo | null>(null)
const mySubs = ref<MySubscription[]>([])
const couponEnabled = ref(true)
const orderBusy = ref(false)

/* ---------- 展示工具 ---------- */
function fmtPrice(n: number | null | undefined): string {
  if (n == null || !Number.isFinite(n)) return '–'
  return Number.isInteger(n) ? n.toLocaleString() : n.toFixed(2)
}
function moneyText(v: number | null | undefined): string {
  if (v == null) return '–'
  return `$${fmtPrice(v)}`
}
function round2(n: number): number {
  return Math.round(n * 100) / 100
}

// === subscriptionLineLogic 开始 ===
/**
 * 订阅线路/当前状态纯逻辑（node 单测按标记段抽取真执行，见
 * tests/subscriptionLineState.test.mjs）。只放纯函数、不摸 DOM、不引
 * 外部标识符；口径：
 * - 有效订阅只认 status === 'active'（到期前最后 24 小时后端 days_left
 *   归 0，但订阅仍在有效期内，不能再拿 days_left > 0 当门槛）；
 * - 订阅行线路大类空值按「国际线路」规范化（与后端
 *   GET /api/user/subscriptions 口径一致）；
 * - 「当前」= 档名 + 服 + 线路大类三重一致（防止国内直连/国际线路
 *   两个 Tab 同时给同档套餐标「当前」，2026-12-30 用户真机截图）；
 * - 跨线路同档 = 同档名同服但线路大类不同 → 主钮「切换到{目标线路}」、
 *   确认弹窗「切换线路」并标原线路 → 新线路。 */
interface SubLineLike {
  plan_name?: string | null
  realm_id?: number | null
  line_category?: string | null
  status?: string | null
  end_date?: string | null
}
interface PlanLineLike {
  name?: string | null
  realm_id?: number | null
}
/** 订阅行线路大类（空值/纯空白回「国际线路」） */
function normLineCategory(line?: string | null): string {
  const t = (line ?? '').trim()
  return t || '国际线路'
}
/** 有效订阅：只认 status === 'active'（days_left 归 0 仍有效） */
function isLiveSub(s: SubLineLike | null | undefined): boolean {
  return !!s && s.status === 'active'
}
/** 多条有效订阅里取 end_date 最新的一条；无有效订阅返回 null */
function latestActiveSubscription<T extends SubLineLike>(subs: T[]): T | null {
  const live = (subs || []).filter((s) => isLiveSub(s))
  if (!live.length) return null
  const sorted = [...live].sort((a, b) =>
    String(b.end_date || '').localeCompare(String(a.end_date || '')))
  return sorted[0]
}
/** 有效订阅（多条时优先所选线路，其次 end_date 最新）；无则 null */
function pickActiveSubscription<T extends SubLineLike>(
  subs: T[],
  selectedLine?: string | null,
): T | null {
  const live = (subs || []).filter((s) => isLiveSub(s))
  if (!live.length) return null
  const want = normLineCategory(selectedLine)
  const sorted = [...live].sort((a, b) =>
    String(b.end_date || '').localeCompare(String(a.end_date || '')))
  return sorted.find((s) => normLineCategory(s.line_category) === want) ?? sorted[0]
}
/** 同档名 + 同服（任一 realm_id 缺省不拦） */
function samePlanRealm(
  sub: SubLineLike | null | undefined,
  plan: PlanLineLike | null | undefined,
): boolean {
  if (!sub || !plan) return false
  if (sub.plan_name !== plan.name) return false
  if (sub.realm_id != null && plan.realm_id != null && sub.realm_id !== plan.realm_id) return false
  return true
}
/** 套餐是否为所选线路下的「当前订阅」：档名 + 服 + 线路大类三重一致 */
function isCurrentPlan(
  sub: SubLineLike | null | undefined,
  plan: PlanLineLike | null | undefined,
  selectedLine?: string | null,
): boolean {
  if (!samePlanRealm(sub, plan)) return false
  return normLineCategory(sub?.line_category) === normLineCategory(selectedLine)
}
/** 跨线路同档（同档名同服、线路大类不同）→ 目标线路名；否则 null */
function crossLineTarget(
  sub: SubLineLike | null | undefined,
  plan: PlanLineLike | null | undefined,
  selectedLine?: string | null,
): string | null {
  if (!samePlanRealm(sub, plan)) return null
  const to = normLineCategory(selectedLine)
  return normLineCategory(sub?.line_category) !== to ? to : null
}
/** 确认弹窗「切换类型」：跨线路同档恒为切换线路；quote 未回显示「计算中…」不猜升级 */
function switchKindLabel(opts: {
  quoteLoaded: boolean
  quoteFailed?: boolean
  switchType?: string | null
  crossLine?: boolean
  hasActive?: boolean
}): string {
  if (opts.crossLine) return '切换线路'
  if (!opts.quoteLoaded) return opts.quoteFailed ? '—' : '计算中…'
  const t = (opts.switchType || '').trim()
  if (t === 'renew') return '续费'
  if (t === 'line_switch' || t === 'switch_line' || t === 'line') return '切换线路'
  if (t === 'switch') return '升级套餐'
  if (t === 'new') return '新开通'
  return opts.hasActive ? '—' : '新开通'
}
// === subscriptionLineLogic 结束 ===

/* ---------- 线路切换与套餐选择（2026-12-30 国内移动直连补齐） ----------
   分段 = 可购买线路大类（plans 接口 line_categories 为真源，回退
   loadPlayLines 账号卡 / 套餐 line_name 一组，不虚构不存在的线路）：
   国内直连（移动直连）/ 国际线路（主线路）。
   一条订阅只含所选大类（linegate 校验）：同档套餐本体不变，显示名
   随大类改名（移动直连版/移动家庭版）、价格随大类倍率
   （line_categories.price_multiplier，国内直连 1.5）变；默认选现行
   订阅大类（续费不误切线），无订阅选国际线路。 */
const lineGroups = ref<string[]>([])
const lineNamesByGroup = ref<Record<string, string>>({})
/** 大类价格倍率（plans 接口下发，服务端计价为准；国内直连 1.5） */
const lineMultipliers = ref<Record<string, number>>({})
const lineMultiplier = computed(() => lineMultipliers.value[selectedLine.value] ?? 1)
function lineLabel(p: SubscriptionPlan): string {
  return p.line_name || p.realm_name || '默认'
}
const lineOptions = computed(() => {
  const groups = lineGroups.value.length
    ? [...lineGroups.value]
    : [...new Set(plans.value.map((p) => lineLabel(p)))]
  // 照友站分段顺序：国内直连在左、国际线路在右，其余大类按数据序跟后
  const rank = (g: string) => (g === '国内直连' ? 0 : g === '国际线路' ? 1 : 2)
  groups.sort((a, b) => rank(a) - rank(b))
  return groups.map((n) => ({ value: n, label: n }))
})
const selectedLine = ref('')
watch(lineOptions, (opts) => {
  if (!opts.some((o) => o.value === selectedLine.value)) {
    // 默认选现行订阅大类（续费不误切线）：多条 active 取 end_date 最新；
    // 无订阅选套餐声明线路（国际线路优先），都没有回落首个分段
    const cur = latestActiveSubscription(mySubs.value)
    const planLine = cur?.line_category
      || (plans.value[0] ? lineLabel(plans.value[0]) : '')
    const target = normLineCategory(planLine)
    selectedLine.value =
      opts.find((o) => o.value === target)?.value
      ?? opts.find((o) => o.value === '国际线路')?.value
      ?? opts[0]?.value
      ?? ''
  }
}, { immediate: true })
/** 线路说明（按我方实际写；未知大类不编文案，整行不渲染） */
const lineDesc = computed(() => {
  const name = lineNamesByGroup.value[selectedLine.value]
  if (selectedLine.value === '国内直连') {
    return `仅中国移动网络可用${name ? `，${name}入口` : ''}直连服务器，不用挂梯子。电信、联通用户请选国际线路，不要购买移动直连版。`
  }
  if (selectedLine.value === '国际线路') {
    return '面向全球访问，海外与电信、联通网络推荐使用。'
  }
  return ''
})
/** 套餐列表不随线路切换变化（同两档，显示名与价格随大类走） */
const realmPlans = computed(() =>
  [...plans.value].sort(
    (a, b) => a.duration_days - b.duration_days || a.price - b.price,
  ),
)
/** 套餐显示名随线路切换（国内直连下叫移动直连版/移动家庭版，
 *  国际线路下原名；口径见 utils/subscriptionDisplay.planDisplayName）。
 *  卡片/对比表/订单概要/吸底栏/确认弹窗标题统一走这里，
 *  下单与计价仍用套餐本体、不受影响。 */
function displayName(plan: SubscriptionPlan): string {
  return planDisplayName(
    plan.name,
    selectedLine.value,
    plan.entitlements?.sub_account_limit,
  )
}
/** 套餐卡徽标：有子账号权益 = 家庭共享，否则个人方案（数据驱动） */
function planBadge(plan: SubscriptionPlan): string {
  const raw = plan.entitlements?.sub_account_limit
  return typeof raw === 'number' && raw > 0 ? '家庭共享' : '个人方案'
}
const selectedPlanId = ref<number | null>(null)
const selectedPlan = computed(
  () => realmPlans.value.find((p) => p.id === selectedPlanId.value) ?? null,
)

/* ---------- 当前订阅 ----------
   有效订阅只认 status === 'active'（到期前最后 24 小时 days_left 归 0
   仍有效，2026-12-30 #3/#14）；多条 active 时优先所选线路、其次
   end_date 最新。当前 / 跨线路判定走 subscriptionLineLogic 纯逻辑段。 */
const activeSub = computed<MySubscription | null>(
  () => pickActiveSubscription(mySubs.value, selectedLine.value),
)
function isCurrent(plan: SubscriptionPlan): boolean {
  return isCurrentPlan(activeSub.value, plan, selectedLine.value)
}
/** 跨线路同档时的目标线路名（同档名同服、线路大类不同）；非跨线路为 null */
function crossLineFor(plan: SubscriptionPlan | null): string | null {
  return crossLineTarget(activeSub.value, plan, selectedLine.value)
}
/** 当前所选套餐的跨线路目标线路（空串＝非跨线路） */
const crossLineTargetLine = computed(() => crossLineFor(selectedPlan.value) ?? '')
/** 跨线路切换时的原线路（activeSub 所属大类）；非跨线路为空串 */
const crossLineFrom = computed(() =>
  crossLineTargetLine.value ? normLineCategory(activeSub.value?.line_category) : '')
watch(realmPlans, (list) => {
  if (!list.some((p) => p.id === selectedPlanId.value)) {
    const cur = list.find((p) => isCurrent(p))
    const popular = list.find((p) => p.is_popular)
    selectedPlanId.value = cur?.id ?? popular?.id ?? list[0]?.id ?? null
  }
}, { immediate: true })

/* ---------- 时长：滑杆＋分段联动（1–12 个月） ---------- */
const MONTH_CAPS = [
  { months: 1, label: '1 个月' },
  { months: 3, label: '3 个月' },
  { months: 6, label: '6 个月' },
  { months: 12, label: '年付' },
]
const months = ref(1)
/** 切套餐时时长回到该套餐的基准月数（它的现售卖时长） */
watch(selectedPlanId, () => {
  const p = selectedPlan.value
  if (p) months.value = Math.min(12, Math.max(1, p.base_months ?? 1))
})
const sliderFill = computed(() => `${((months.value - 1) / 11) * 100}%`)
function onMonthsSlider(e: Event) {
  const v = Number((e.target as HTMLInputElement).value)
  if (Number.isFinite(v)) months.value = Math.min(12, Math.max(1, Math.round(v)))
  if (sliderDragging.value) {
    sliderActive.value = true
  } else {
    // 键盘/点按轨道：气泡浮现，稍后自动收回
    sliderActive.value = true
    scheduleSliderHide(900)
  }
}

/* ---------- 分段滑块与弹性滑杆（微动效线 B，2026-12-27） ----------
   线路分段 / 时长快捷段：独立弹性胶囊，由 useSegSlider 测量选中项
   位置与尺寸，transform + width/height 驱动；月数滑杆：外层自定义
   拇指（CSS 变量 --ratio 定位）+ 拖动放大回弹 + 跟随数值气泡。
   业务口径（计价/试算/下单）一字不动。 */
const realmSegRef = ref<HTMLElement | null>(null)
const {
  x: realmThumbX,
  y: realmThumbY,
  width: realmThumbWidth,
  height: realmThumbHeight,
  ready: realmThumbReady,
} = useSegSlider(realmSegRef, () => selectedLine.value, '[aria-selected="true"]')
const capsRef = ref<HTMLElement | null>(null)
const {
  x: capsThumbX,
  y: capsThumbY,
  width: capsThumbWidth,
  height: capsThumbHeight,
  ready: capsThumbReady,
} = useSegSlider(capsRef, () => months.value, '[aria-pressed="true"]')

const SLIDER_THUMB = 22
const sliderWrapRef = ref<HTMLElement | null>(null)
const sliderBubbleRef = ref<HTMLElement | null>(null)
const sliderWrapW = ref(0)
const sliderBubbleW = ref(0)
let sliderRO: ResizeObserver | null = null
let sliderObservedWrap: HTMLElement | null = null
let sliderObservedBubble: HTMLElement | null = null

function syncSliderRO(): void {
  if (sliderRO) {
    if (sliderObservedWrap !== sliderWrapRef.value) {
      if (sliderObservedWrap) sliderRO.unobserve(sliderObservedWrap)
      sliderObservedWrap = sliderWrapRef.value
      if (sliderObservedWrap) sliderRO.observe(sliderObservedWrap)
    }
    if (sliderObservedBubble !== sliderBubbleRef.value) {
      if (sliderObservedBubble) sliderRO.unobserve(sliderObservedBubble)
      sliderObservedBubble = sliderBubbleRef.value
      if (sliderObservedBubble) sliderRO.observe(sliderObservedBubble)
    }
  }
  sliderWrapW.value = sliderWrapRef.value?.clientWidth ?? 0
  sliderBubbleW.value = sliderBubbleRef.value?.offsetWidth ?? 0
}

const sliderRatio = computed(() => (months.value - 1) / 11)
/** 自定义拇指中心 x（px）：原生 range 拇指行程 = 轨道宽 − 拇指宽 */
const sliderThumbX = computed(() => {
  const w = sliderWrapW.value
  if (w <= 0) return 0
  return SLIDER_THUMB / 2 + (w - SLIDER_THUMB) * sliderRatio.value
})
const sliderReady = computed(() => sliderWrapW.value > 0)
/** 数值气泡 x：跟随拇指并夹在轨道内，1 个月/12 个月时不溢出容器 */
const bubbleX = computed(() => {
  const w = sliderWrapW.value
  const bw = sliderBubbleW.value
  if (w <= 0) return 0
  const center = sliderThumbX.value
  if (bw <= 0) return center
  const half = bw / 2
  if (w <= bw) return w / 2
  return Math.min(Math.max(center, half), w - half)
})
/** 气泡文案：实际文案（年卡＋活动加赠天数取接口 promo，期外不编造） */
const sliderBubbleText = computed(() => {
  if (months.value === 12) {
    const bonusDays = promo.value?.active && promo.value.annual_bonus_days > 0
      ? ` +${promo.value.annual_bonus_days} 天`
      : ''
    return `12 个月 · 年卡${bonusDays}`
  }
  return `${months.value} 个月`
})
const sliderActive = ref(false)
const sliderDragging = ref(false)
let sliderHideTimer = 0
let sliderReleaseHandler: (() => void) | null = null

function clearSliderHide(): void {
  if (sliderHideTimer) {
    window.clearTimeout(sliderHideTimer)
    sliderHideTimer = 0
  }
}
function scheduleSliderHide(ms: number): void {
  clearSliderHide()
  sliderHideTimer = window.setTimeout(() => {
    sliderActive.value = false
    sliderHideTimer = 0
  }, ms)
}
function onSliderDown(): void {
  clearSliderHide()
  sliderDragging.value = true
  sliderActive.value = true
  if (sliderReleaseHandler) window.removeEventListener('pointerup', sliderReleaseHandler)
  sliderReleaseHandler = () => {
    if (sliderReleaseHandler) window.removeEventListener('pointerup', sliderReleaseHandler)
    sliderReleaseHandler = null
    onSliderRelease()
  }
  window.addEventListener('pointerup', sliderReleaseHandler)
}
function onSliderRelease(): void {
  if (sliderReleaseHandler) {
    window.removeEventListener('pointerup', sliderReleaseHandler)
    sliderReleaseHandler = null
  }
  if (!sliderDragging.value) return
  sliderDragging.value = false
  scheduleSliderHide(520)
}
function onSliderKeydown(e: KeyboardEvent): void {
  if (!['ArrowLeft', 'ArrowRight', 'ArrowUp', 'ArrowDown', 'Home', 'End', 'PageUp', 'PageDown'].includes(e.key)) return
  clearSliderHide()
  sliderActive.value = true
  scheduleSliderHide(900)
}

watch([sliderWrapRef, sliderBubbleRef], syncSliderRO, { flush: 'post' })

/* ---------- 按月计价（月价后端下发，前端只做同口径展示） ---------- */
function monthlyOf(plan: SubscriptionPlan): number {
  const base = plan.monthly_price != null
    ? plan.monthly_price
    : round2(plan.price / (plan.base_months ?? Math.max(1, Math.round(plan.duration_days * 12 / 365))))
  // 线路大类倍率（国内直连 1.5，服务端计价为准、此处同口径展示）
  return round2(base * lineMultiplier.value)
}
function listPriceFor(plan: SubscriptionPlan, m: number): number {
  const mo = monthlyOf(plan)
  return round2(m === 12 ? mo * 11 : mo * m)
}
function trafficText(plan: SubscriptionPlan): string {
  // entitlements 含字符串键（line_category），数字键读取先窄化类型
  const raw = plan.entitlements?.monthly_traffic_bytes
  const b = typeof raw === 'number' ? raw : null
  return b ? `${formatBytes(b)} / 月` : '—'
}

/* ---------- 对比表（行口径照友站，值全部来自真实数据） ---------- */
// 移动端卡片规格行（2026-12-08 移动端全量 pass 第一批 P3）：
// 家庭版流量补 " 共享"、子账号 "无" 改 "—"，桌面端对照表仍用 compareRows 原值。
function subAccountLimitOf(plan: SubscriptionPlan): number | null {
  const raw = plan.entitlements?.sub_account_limit
  return typeof raw === 'number' ? raw : null
}
function specValue(
  row: { label: string; cells: string[] },
  plan: SubscriptionPlan,
  pi: number,
): string {
  return mobileSpecValue(row.label, row.cells[pi], subAccountLimitOf(plan))
}
const compareRows = computed(() => {
  const list = realmPlans.value
  return [
    { label: '月流量', cells: list.map((p) => trafficText(p)) },
    // 适用人数：读套餐权益 sub_account_limit；声明 N>0 显示
    // 「主账号 + N 个子账号」、声明 0 显示「个人独享」、未声明「—」
    {
      label: '适用人数',
      cells: list.map((p) => {
        const n = subAccountLimitOf(p)
        return n == null ? '—' : n > 0 ? `主账号 + ${n} 个子账号` : '个人独享'
      }),
    },
    {
      label: '登录设备',
      cells: list.map(() => (deviceLimit.value > 0 ? `${deviceLimit.value} 台` : '不限')),
    },
    { label: '离线下载', cells: list.map(() => (downloadAllowed.value ? '支持' : '不支持')) },
    // 包含线路随顶部线路切换走（权益分开：只含所选大类一条）
    {
      label: '包含线路',
      cells: list.map((p) => {
        const line = selectedLine.value || p.line_name || p.realm_name || '标准线路'
        return line === '国内直连' ? '国内直连（仅中国移动网络可用）' : line
      }),
    },
  ]
})

/* ---------- 试算（与下单同一口径，带 months） ---------- */
const quote = ref<CouponQuote | null>(null)
/** 最近一次试算失败（回包前「计算中…」，失败后显示「—」不再假装还在算） */
const quoteFailed = ref(false)
const couponInput = ref('')
const appliedCoupon = ref('')
const couponError = ref('')
const couponApplying = ref(false)
let quoteToken = 0

async function refreshQuote() {
  const plan = selectedPlan.value
  if (!plan) {
    quote.value = null
    return
  }
  const token = ++quoteToken
  quoteFailed.value = false
  try {
    const q = await couponApi.quote({
      code: appliedCoupon.value,
      kind: 'subscription',
      item_id: plan.id,
      months: months.value,
      line_category: selectedLine.value || undefined,
    })
    if (token !== quoteToken) return
    quote.value = q
    quoteFailed.value = false
  } catch (err) {
    if (token !== quoteToken) return
    quote.value = null
    quoteFailed.value = true
    if (appliedCoupon.value) {
      appliedCoupon.value = ''
      couponError.value = '这张券不适用于当前选择，已移除'
    } else {
      couponError.value = ''
      void err
    }
  }
}

async function applyCoupon() {
  const code = couponInput.value.trim()
  const plan = selectedPlan.value
  if (!code || !plan || couponApplying.value) return
  couponApplying.value = true
  couponError.value = ''
  try {
    const q = await couponApi.quote({
      code,
      kind: 'subscription',
      item_id: plan.id,
      months: months.value,
      line_category: selectedLine.value || undefined,
    })
    if (!q.valid) {
      couponError.value = '这张券用不上，换一张试试'
      return
    }
    appliedCoupon.value = q.code || code
    quote.value = q
    quoteFailed.value = false
    couponInput.value = ''
    toast.success('优惠券已应用，下单自动抵扣')
  } catch (err) {
    couponError.value = humanizeError(err)
  } finally {
    couponApplying.value = false
  }
}

function clearCoupon() {
  appliedCoupon.value = ''
  couponError.value = ''
  void refreshQuote()
}

watch([selectedPlanId, months, selectedLine], () => {
  couponError.value = ''
  // 换档/换月数/换线路后旧试算（切换类型、抵扣额）不再适用：清空等待
  // 新回包，确认弹窗在回包前显示「计算中…」（不拿旧值、不猜「升级套餐」）
  quote.value = null
  quoteFailed.value = false
  void refreshQuote()
})

const listTotal = computed<number | null>(() => {
  const plan = selectedPlan.value
  if (!plan) return null
  if (quote.value) return quote.value.list_price
  return listPriceFor(plan, months.value)
})
const couponCut = computed(() => Math.max(0, quote.value?.discount_amount ?? 0))
const couponCutLabel = computed(() => {
  if (appliedCoupon.value) return `优惠券 ${appliedCoupon.value}`
  if (quote.value?.exchange_discount_pct) return '折扣权益'
  return '优惠'
})
const switchCredit = computed(() => Math.max(0, quote.value?.switch_credit ?? 0))
const payableTotal = computed<number | null>(() => {
  if (quote.value?.payable_amount != null) return quote.value.payable_amount
  if (quote.value) return quote.value.paid_amount
  return listTotal.value
})
const savedTotal = computed(() =>
  listTotal.value != null && payableTotal.value != null
    ? Math.max(0, round2(listTotal.value - payableTotal.value))
    : 0,
)
/** 吸底栏人民币换算行（2026-12-08 移动端全量 pass 第一批 P3）：
    应付总价 × 生效汇率；汇率取不到时为空、模板整行不渲染 */
const cnyLine = computed(() =>
  usdToCnyText(payableTotal.value, topupInfo.value?.usd2cny ?? null),
)
const cycleText = computed(() => {
  if (months.value === 1) return '按月续费'
  if (months.value === 12) return '按年续费'
  return `每 ${months.value} 个月续费`
})
const balanceShortfall = computed(() => {
  if (payableTotal.value == null) return 0
  return Math.max(0, round2(payableTotal.value - walletBalance.value))
})
const balanceAfter = computed(() =>
  payableTotal.value == null ? 0 : round2(walletBalance.value - payableTotal.value),
)
const switchTypeText = computed(() => switchKindLabel({
  quoteLoaded: !!quote.value,
  quoteFailed: quoteFailed.value,
  switchType: quote.value?.switch_type,
  crossLine: !!crossLineTargetLine.value,
  hasActive: !!activeSub.value,
}))
/** 所选套餐所属服的购买开关（后端逐项下发）：未下发按可购处理（兼容旧后端/夹具） */
const planPurchasable = computed(
  () => selectedPlan.value?.purchase_enabled !== false,
)
const ctaText = computed(() => {
  if (!planPurchasable.value) return '暂未开放购买'
  const plan = selectedPlan.value
  if (!plan || !activeSub.value) return '开通'
  if (isCurrent(plan)) return '续费'
  // 跨线路同档（同档名、线路大类不同）：不是续费也不是升级，明确写切换到哪条线
  const target = crossLineFor(plan)
  if (target) return `切换到${target}`
  if (plan.name.includes('家庭')) return '升级至家庭版'
  return '升级'
})
const ctaDisabled = computed(
  () => orderBusy.value || !selectedPlan.value || !walletEnabled.value || !planPurchasable.value,
)

/* ---------- 确认弹窗与下单（确认才扣钱包余额） ---------- */
const confirmOpen = ref(false)
const confirmError = ref('')
/** 本次弹窗会话的幂等键：开弹窗时生成，确认/重试共用，防重复扣款 */
const confirmKey = ref('')

function openConfirm() {
  if (ctaDisabled.value) return
  confirmError.value = ''
  confirmKey.value = newWalletKey()
  void refreshQuote()
  confirmOpen.value = true
}

/** 对照表列底“升级”钮：选中该档并打开确认弹窗（与吸底主钮同一口径） */
function buyPlan(plan: SubscriptionPlan) {
  selectedPlanId.value = plan.id
  openConfirm()
}

function goRecharge() {
  confirmOpen.value = false
  void router.push('/wallet')
}

async function confirmBuy() {
  const plan = selectedPlan.value
  if (!plan || orderBusy.value) return
  orderBusy.value = true
  confirmError.value = ''
  try {
    const res = await walletApi.paySubscription({
      plan_id: plan.id,
      months: months.value,
      coupon_code: appliedCoupon.value ? appliedCoupon.value : undefined,
      line_category: selectedLine.value || undefined,
      idempotency_key: confirmKey.value,
    })
    toast.success(
      res.replayed
        ? '这次购买已经生效过了，没有重复扣款'
        : `已开通「${planDisplayName(res.plan_name, selectedLine.value, plan.entitlements?.sub_account_limit)}」，到期 ${res.end_date ? res.end_date.slice(0, 10) : ''}`,
    )
    confirmOpen.value = false
    /* 开通后立刻刷新片库访问态/登录用户信息/订阅 store：回到片库面时门禁
       与概览「已开通」当场生效，不再拿购买前的 denied 缓存把人拦在门外 */
    void refreshEmbyAccessCard()
    void useUserStore().fetchUser().catch(() => {})
    void useSubscriptionStore().refresh()
    await router.push('/game/account/subscription-records')
  } catch (err) {
    confirmError.value = humanizeError(err)
  } finally {
    orderBusy.value = false
  }
}

function goBack() {
  if (window.history.length > 1) router.back()
  else void router.push('/game/account/subscription-records')
}

/* ---------- 加载 ---------- */
async function loadAll() {
  if (import.meta.env.VITE_FIXTURE === '1') {
    // QA 慢加载：?slowload 时先停在中性加载态，便于拍加载首帧（仅夹具环境）
    if (new URLSearchParams(location.search).has('slowload')) {
      await new Promise((r) => setTimeout(r, 1800))
    }
    plans.value = [
      { id: 1, name: 'Global 国际版', description: null, price: 1.2, duration_days: 30, monthly_price: 1.2, base_months: 1, features: null, entitlements: { monthly_traffic_bytes: 500 * 1024 ** 3, sub_account_limit: 0 }, is_popular: false, realm_name: '默认服', line_name: '国际线路' },
      { id: 2, name: 'Global 家庭版', description: null, price: 3.6, duration_days: 30, monthly_price: 3.6, base_months: 1, features: null, entitlements: { monthly_traffic_bytes: 1536 * 1024 ** 3, sub_account_limit: 2 }, is_popular: false, realm_name: '默认服', line_name: '国际线路' },
    ]
    lineGroups.value = ['国际线路', '国内直连']
    lineNamesByGroup.value = { '国际线路': '主线路', '国内直连': '移动直连' }
    lineMultipliers.value = { '国际线路': 1, '国内直连': 1.5 }
    plansEnabled.value = true
    walletEnabled.value = true
    couponEnabled.value = true
    deviceLimit.value = 10
    downloadAllowed.value = true
    walletBalance.value = 0
    topupInfo.value = { usd2cny: '6.68' } as WalletTopupInfo
    loading.value = false
    return
  }
  loading.value = true
  loadError.value = false
  const [pls, subs, cpCfg, wal, playLines] = await Promise.allSettled([
    paymentApi.plans(0),
    subscriptionApi.getMine(),
    couponApi.config(),
    walletApi.get(),
    // 线路分段真源：账号卡下发的线路大类（国内直连/国际线路）
    loadPlayLines(),
  ])
  if (playLines.status === 'fulfilled') {
    const groups: string[] = []
    const names: Record<string, string> = {}
    for (const l of playLines.value.lines) {
      if (!l.group) continue
      if (!groups.includes(l.group)) groups.push(l.group)
      if (!names[l.group]) names[l.group] = l.name
    }
    lineGroups.value = groups
    lineNamesByGroup.value = names
  }
  if (pls.status === 'fulfilled') {
    // 线路分段真源改 plans 接口 line_categories（可购买大类全量，
    // 只含启用线路——国内直连停用期间分段自动消失）；账号卡线路
    // 已按权益过滤，只作旧后端回退。
    const cats = pls.value.line_categories ?? []
    if (cats.length) {
      lineGroups.value = cats.map((c) => c.category)
      lineNamesByGroup.value = Object.fromEntries(cats.map((c) => [c.category, c.name]))
      lineMultipliers.value = Object.fromEntries(
        cats.map((c) => [c.category, c.price_multiplier ?? 1]))
    }
    plans.value = pls.value.plans || []
    promo.value = pls.value.promo ?? null
    plansEnabled.value = pls.value.enabled !== false
    walletEnabled.value = pls.value.wallet_purchase_enabled === true
    deviceLimit.value = pls.value.device_limit ?? 0
    downloadAllowed.value = pls.value.download_allowed !== false
  } else {
    loadError.value = true
  }
  if (wal.status === 'fulfilled') {
    walletBalance.value = Number(wal.value.balance) || 0
    topupInfo.value = wal.value.topup ?? null
    if (wal.value.wallet_enabled === false) walletEnabled.value = false
  } else {
    walletEnabled.value = false
  }
  if (subs.status === 'fulfilled') mySubs.value = subs.value
  if (cpCfg.status === 'fulfilled') couponEnabled.value = cpCfg.value.enabled !== false
  loading.value = false
  void refreshQuote()
}

/* ---------- 团队方案提示条（底部第二入口） ---------- */
const teamHintMinGb = ref<number | null>(null)
async function loadTeamHint() {
  try {
    const d = await teamsApi.detail()
    teamHintMinGb.value = d.config.team_global_min_traffic_gb
  } catch { /* 团队接口不可用（批 1 未上线等）时不渲染提示条 */ }
}
function goTeam() {
  void router.push('/game/account/team')
}

onMounted(() => {
  void loadAll()
  void loadTeamHint()
  sliderRO = new ResizeObserver(syncSliderRO)
  syncSliderRO()
  window.addEventListener('resize', syncSliderRO)
})

onBeforeUnmount(() => {
  clearSliderHide()
  if (sliderReleaseHandler) window.removeEventListener('pointerup', sliderReleaseHandler)
  window.removeEventListener('resize', syncSliderRO)
  sliderRO?.disconnect()
  sliderRO = null
})
</script>

<style scoped>
/* ============ 订阅服务页（2026-11-15 照友站录屏 f033–f042 形态）
   纵向卡片列表＋页内时长/优惠码＋吸底结算栏；字号按友站小尺度：
   页标题 19 / 档名 19 / 价格 29 / 规格标签 13·值 14 / 分段 14 /
   吸底栏名 12.5·总价 19·主钮 16。桌面同结构居中收窄，不另做一套。 ============ */
.sub-page {
  min-height: 100dvh;
  background: var(--ax-l-bg);
  color: var(--ax-l-text);
  font-family: var(--ax-font-sans);
  -webkit-font-smoothing: antialiased;
}
/* 页头吸顶（2026-12-30 #4）：手机端本页不挂全局顶栏（App.vue is-subscribe），
   此前 .sub-head 非 sticky，下滑时段胶囊与说明文字直接撞进 iPhone 状态栏。
   现改为 sticky 贴顶＋顶部安全区垫高＋苹果风毛玻璃（与全站 AxTopBar 同款
   rgba 底＋blur(18px) saturate(170%)），玻璃底色跟深浅两态，内容从下面
   滑过也不撞状态栏，返回钮随时可点。 */
.sub-head {
  position: sticky;
  top: 0;
  z-index: 50;
  max-width: 760px;
  margin: 0 auto;
  padding: calc(8px + env(safe-area-inset-top, 0px)) 16px 8px;
  display: flex;
  align-items: center;
  gap: 10px;
  background: rgba(248, 248, 248, 0.82);
  backdrop-filter: blur(18px) saturate(170%);
  -webkit-backdrop-filter: blur(18px) saturate(170%);
  border-bottom: 1px solid var(--ax-l-divider);
}
html:not([data-theme='light']) .sub-head { background: rgba(9, 9, 11, 0.8); }
.sub-back {
  flex: 0 0 auto;
  width: 38px;
  height: 38px;
  margin-left: -8px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  border: none;
  border-radius: 999px;
  background: transparent;
  color: var(--ax-l-text);
  cursor: pointer;
}
.sub-back:active { background: rgba(17, 17, 20, 0.06); }
.sub-title {
  flex: 1 1 auto;
  margin: 0;
  font-size: 19px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.01em;
  color: var(--ax-l-text);
}
.sub-body {
  max-width: 760px;
  margin: 0 auto;
  padding: 12px 16px 132px;
}
.sub-layout {
  display: flex;
  flex-direction: column;
  gap: 22px;
  min-width: 0;
}

.sub-state {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 12px;
  padding: 24px 20px;
  border-radius: 20px;
  background: var(--ax-l-surface);
  border: 1px solid var(--ax-l-border);
  color: var(--ax-l-text-2);
  font-size: 14px;
}
.sub-state p { margin: 0; }

/* 加载态（2026-12-08 移动端全量 pass 第一批 P3 补遗 2）：
   转圈＋「正在加载…」灰字，站内统一口径（AxTable／ActiveSessionsPanel
   同款，ax-spin 在 ax-tokens.css 全局定义）；骨架屏禁用。
   本规则不分断点：错误态闪现是全断点 bug（桌面进场同样先落
   「套餐暂未上架」分支），加载分支修的是文案时序、不是样式。 */
.sub-loading {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 18px 0;
  font-size: 13px;
  color: var(--ax-l-text-2);
}
.sub-loading__spin {
  width: 18px;
  height: 18px;
  flex: none;
  border-radius: 50%;
  border: 2px solid var(--ax-l-divider);
  border-top-color: var(--ax-l-text-2);
  animation: ax-spin 0.8s linear infinite;
}
.sub-retry {
  padding: 8px 16px;
  border-radius: 999px;
  border: 1px solid var(--ax-l-border);
  background: transparent;
  color: var(--ax-l-text);
  font-size: 13px;
  cursor: pointer;
}

/* 团队方案提示条（订阅页底部第二入口） */
.sub-team-hint {
  margin: 28px 0 0;
  color: var(--ax-l-text-2);
  font-size: 13px;
  line-height: 1.55;
}
.sub-team-hint__link {
  border: none;
  background: transparent;
  padding: 0;
  color: var(--ax-l-link);
  font-size: 13px;
  font-weight: 600;
  cursor: pointer;
  white-space: nowrap;
}

/* 线路分段（友站 f039：浅灰胶囊高约 40（含 3px 内边距）、段高 34、选中白底轻阴影） */
.sub-line-head { display: flex; flex-direction: column; align-items: flex-start; }
.sub-line-desc {
  margin: 10px 2px 0;
  font-size: 14px;
  line-height: 1.5;
  color: var(--ax-l-text-2);
}
.sub-seg {
  position: relative;
  display: flex;
  gap: 2px;
  padding: 3px;
  border-radius: 999px;
  background: var(--ax-l-seg-bg);
  max-width: 100%;
  overflow-x: auto;
  overscroll-behavior-x: contain;
  isolation: isolate;
}
/* 滑动指示器（微动效线 B）：独立胶囊，transform + 实测尺寸驱动，
   spring-soft 轻微过冲回弹；未量到选中项前不可见，避免首帧从 0 滑入 */
.sub-seg__thumb {
  position: absolute;
  left: 0;
  top: 0;
  z-index: 0;
  border-radius: 999px;
  background: #ffffff;
  box-shadow: var(--ax-shadow-soft);
  pointer-events: none;
  opacity: 0;
  /* 流畅度（2027-01-01）：width 不可合成，will-change 只留 transform，免无谓占合成层内存 */
  will-change: transform;
  transition:
    transform 0.36s var(--ax-ease-spring-soft),
    width 0.36s var(--ax-ease-spring-soft),
    height 0.2s ease,
    opacity 0.16s ease;
}
.sub-seg__thumb--ready { opacity: 1; }
.sub-seg__item {
  position: relative;
  z-index: 1;
  flex: 0 0 auto;
  border: none;
  background: transparent;
  color: var(--ax-l-text-2);
  border-radius: 999px;
  height: 36px;
  min-height: 36px; /* 压过全站移动端 button{min-height:44px}，照友站胶囊高 */
  padding: 0 20px;
  font-size: 14px;
  font-weight: 500;
  cursor: pointer;
  white-space: nowrap;
  transition: color 0.18s ease, transform 0.2s var(--ax-ease-spring);
}
.sub-seg__item:active { transform: scale(0.95); }
.sub-seg__item--on {
  color: var(--ax-l-text);
  font-weight: 600;
}

/* 套餐卡片列表（友站 f039：选中白卡圆角 20/内边距 17/轻阴影；未选无卡底） */
.plan-list {
  display: flex;
  flex-direction: column;
  gap: 14px;
}
.plan-card {
  border-radius: 20px;
  padding: 18px 18px 8px;
  cursor: pointer;
  border: 1px solid transparent;
  /* 照友站 2026-12-30 录屏：选中白卡＋发丝边，未选浅灰卡底 */
  background: var(--ax-l-seg-bg);
  /* 微动效线 B：按压弹性回弹 + 选中档价格淡入滚动感 */
  transition: transform 0.26s var(--ax-ease-spring), box-shadow 0.22s ease;
}
.plan-card:active { transform: scale(0.985); }
.plan-card--on {
  background: var(--ax-l-surface);
  border-color: var(--ax-l-border);
  box-shadow: var(--ax-shadow-card-l);
}
.plan-card--on .plan-card__price {
  animation: sub-price-in 0.34s var(--ax-ease-pop) both;
}
@keyframes sub-price-in {
  from { opacity: 0.35; transform: translateY(4px); }
  to { opacity: 1; transform: translateY(0); }
}
.plan-card__head {
  display: flex;
  align-items: flex-start;
  gap: 9px;
}
.plan-radio {
  flex: 0 0 auto;
  width: 20px;
  height: 20px;
  margin-top: 3px;
  border-radius: 50%;
  border: 2px solid #c9c9cf;
  background: transparent;
  position: relative;
  transition: border-color 0.2s ease, background-color 0.2s ease;
}
.plan-radio::after {
  content: '';
  position: absolute;
  inset: 4px;
  border-radius: 50%;
  background: #ffffff;
  transform: scale(0);
  transition: transform 0.3s var(--ax-ease-spring);
}
.plan-radio--on {
  border-color: var(--ax-l-text);
  background: var(--ax-l-text);
  animation: sub-radio-pop 0.36s var(--ax-ease-spring);
}
.plan-radio--on::after { transform: scale(1); }
@keyframes sub-radio-pop {
  0% { transform: scale(0.86); }
  55% { transform: scale(1.12); }
  100% { transform: scale(1); }
}
.plan-card__name {
  flex: 1 1 auto;
  min-width: 0;
  font-size: 19px;
  font-weight: 700;
  letter-spacing: -0.01em;
  color: var(--ax-l-text);
  line-height: 1.3;
}
.plan-badges {
  flex: 0 0 auto;
  display: inline-flex;
  gap: 6px;
  margin-top: 1px;
}
.plan-badge {
  font-size: 12px;
  font-weight: 500;
  line-height: 1;
  padding: 5px 10px;
  border-radius: 999px;
  border: 1px solid var(--ax-l-border);
  color: var(--ax-l-text-2);
  white-space: nowrap;
}
.plan-badge--on {
  background: var(--ax-l-seg-bg);
  color: var(--ax-l-text);
  font-weight: 600;
}
.plan-card__pricebox {
  display: flex;
  flex-direction: column;
  gap: 3px;
  margin-top: 10px;
}
.plan-card__price {
  display: flex;
  align-items: baseline;
  gap: 6px;
  color: var(--ax-l-text);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}
.plan-card__usd {
  font-size: 13px;
  font-weight: 700;
  letter-spacing: 0.01em;
}
.plan-card__amount {
  font-size: 40px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.03em;
  line-height: 1.05;
}
.plan-card__price small {
  font-size: 14px;
  font-weight: 500;
  color: var(--ax-l-text-3);
}
.plan-card__annual {
  font-size: 13px;
  color: var(--ax-l-text-3);
  font-variant-numeric: tabular-nums;
}
/* 页头前往流媒体钮只在移动端显示（同批 P3 第 6 项）：默认隐藏，
   ≤768px 才出现；桌面端顶栏与页头一字不动 */
.sub-head__watch { display: none; }
.plan-specs {
  margin-top: 14px;
  display: flex;
  flex-direction: column;
}
.plan-spec {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 12px;
  padding: 11px 0;
  border-top: 1px solid var(--ax-l-divider);
}
.plan-spec__label {
  flex: 0 0 auto;
  font-size: 14px;
  color: var(--ax-l-text-2);
}
.plan-spec__value {
  font-size: 15px;
  font-weight: 600;
  color: var(--ax-l-text);
  text-align: right;
}

/* 时长（友站 f036：页内平铺；滑杆浅灰轨＋白拇指黑描边，禁止黑轨） */
.sub-dur { padding: 2px 2px 0; }
.sub-dur__head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  margin-bottom: 2px;
}
.sub-dur__label { font-size: 14px; color: var(--ax-l-text-2); }
.sub-dur__value { font-size: 14px; color: var(--ax-l-text-2); }
.sub-dur__value b { font-size: 18px; color: var(--ax-l-text); }
.sub-dur__num {
  display: inline-block;
  font-variant-numeric: tabular-nums;
  animation: sub-num-in 0.28s var(--ax-ease-spring) both;
}
@keyframes sub-num-in {
  from { opacity: 0.4; transform: translateY(3px) scale(0.92); }
  to { opacity: 1; transform: translateY(0) scale(1); }
}

/* 月数滑杆（微动效线 B）：外层预留气泡高度（26px）避免气泡出现时
   顶开页面；原生 input 只保留透明轨道与交互命中，视觉拇指由
   .sub-slider__thumb 覆盖，位移走 transform、圆点缩放走 spring 回弹 */
.sub-slider-wrap {
  position: relative;
  padding-top: 26px;
}
.sub-slider__bubble {
  position: absolute;
  top: 0;
  left: 0;
  width: 0;
  height: 24px;
  z-index: 3;
  pointer-events: none;
  will-change: transform;
}
.sub-slider__bubble-in {
  position: absolute;
  top: 0;
  left: 0;
  display: block;
  white-space: nowrap;
  padding: 3px 10px 4px;
  border-radius: 999px;
  background: #111111;
  color: #ffffff;
  font-size: 12px;
  font-weight: 600;
  line-height: 17px;
  letter-spacing: -0.01em;
  font-variant-numeric: tabular-nums;
  box-shadow: 0 6px 18px rgba(17, 17, 20, 0.22);
  opacity: 0;
  transform: translate3d(-50%, 4px, 0) scale(0.84);
  transform-origin: 50% 100%;
  transition: transform 0.28s var(--ax-ease-spring), opacity 0.16s ease;
  pointer-events: none;
}
.sub-slider__bubble-in::after {
  content: '';
  position: absolute;
  left: 50%;
  bottom: -3px;
  width: 8px;
  height: 8px;
  border-radius: 1px;
  background: inherit;
  transform: translateX(-50%) rotate(45deg);
}
.sub-slider-wrap--active .sub-slider__bubble-in {
  opacity: 1;
  transform: translate3d(-50%, 0, 0) scale(1);
}
.sub-slider {
  position: relative;
  z-index: 1;
  display: block;
  width: 100%;
  appearance: none;
  -webkit-appearance: none;
  height: 22px; /* 命中区 22，轨道只画中间 6px（全局 input 内边距必须清零，否则轨道被撑厚） */
  padding: 0;
  margin: 0;
  border: none;
  border-radius: 999px;
  background: linear-gradient(to right, var(--ax-l-text-3) var(--fill, 0%), var(--ax-l-border) var(--fill, 0%)) center / 100% 6px no-repeat;
  outline: none;
  cursor: pointer;
}
.sub-slider::-webkit-slider-thumb {
  -webkit-appearance: none;
  width: 22px;
  height: 22px;
  border-radius: 50%;
  background: transparent;
  border: none;
  opacity: 0;
  cursor: grab;
}
.sub-slider::-moz-range-thumb {
  width: 22px;
  height: 22px;
  border-radius: 50%;
  background: transparent;
  border: none;
  opacity: 0;
  cursor: grab;
}
.sub-slider::-moz-range-track { background: transparent; }
.sub-slider:active { cursor: grabbing; }
.sub-slider__thumb {
  position: absolute;
  top: 26px;
  left: 0;
  z-index: 2;
  width: 22px;
  height: 22px;
  margin-left: -11px;
  pointer-events: none;
  opacity: 0;
  will-change: transform;
  transition: transform 0.32s var(--ax-ease-spring-soft), opacity 0.16s ease;
}
.sub-slider__thumb--ready { opacity: 1; }
.sub-slider__knob {
  display: block;
  width: 22px;
  height: 22px;
  box-sizing: border-box;
  border-radius: 50%;
  background: #ffffff;
  border: 2px solid var(--ax-l-text);
  box-shadow: var(--ax-shadow-thumb);
  transform: scale(1);
  will-change: transform;
  transition: transform 0.3s var(--ax-ease-spring), box-shadow 0.24s ease, border-color 0.2s ease;
}
/* 拖动中：拇指放大回弹；松手后回弹以 spring 阻尼落位。
   拖动中关闭位移过渡，确保拇指紧跟手指不拖尾 */
.sub-slider-wrap--dragging .sub-slider__thumb { transition: opacity 0.16s ease; }
.sub-slider-wrap--dragging .sub-slider__knob,
.sub-slider:active + .sub-slider__thumb .sub-slider__knob {
  transform: scale(1.16);
  box-shadow: 0 5px 16px rgba(17, 17, 20, 0.24);
}
.sub-slider:focus-visible + .sub-slider__thumb .sub-slider__knob {
  box-shadow: 0 0 0 4px rgba(17, 17, 20, 0.14), var(--ax-shadow-thumb);
}

/* 时长快捷段（微动效线 B）：独立弹性底色胶囊在按钮之下滑动，
   按钮保持透明底（浅/深色页面底色差仅 2% 量级，不改胶囊外形），
   选中态颜色延迟 120ms 再转白：滑块抵达的同时文字亮起 */
.sub-dur__caps {
  position: relative;
  display: flex;
  gap: 8px;
  margin-top: 14px;
  isolation: isolate;
}
.sub-cap__thumb {
  position: absolute;
  left: 0;
  top: 0;
  z-index: 0;
  border-radius: 999px;
  background: var(--ax-l-text);
  pointer-events: none;
  opacity: 0;
  /* 流畅度（2027-01-01）：width 不可合成，will-change 只留 transform，免无谓占合成层内存 */
  will-change: transform;
  transition:
    transform 0.34s var(--ax-ease-spring),
    width 0.34s var(--ax-ease-spring-soft),
    height 0.2s ease,
    opacity 0.16s ease;
}
.sub-cap__thumb--ready { opacity: 1; }
.sub-cap {
  position: relative;
  z-index: 1;
  flex: 1;
  height: 38px;
  min-height: 38px; /* 同上：压过全站 44px 触控下限，照友站分段高 */
  border-radius: 999px;
  border: 1px solid var(--ax-l-border);
  background: transparent;
  color: var(--ax-l-text-2);
  font-size: 14px;
  font-weight: 500;
  cursor: pointer;
  transition:
    color 0.16s ease,
    border-color 0.2s ease,
    transform 0.22s var(--ax-ease-spring);
}
.sub-cap:active { transform: scale(0.94); }
.sub-cap--on {
  border-color: transparent;
  color: #ffffff;
  font-weight: 600;
  transition: color 0.18s ease 0.12s, border-color 0.2s ease, transform 0.22s var(--ax-ease-spring);
}
.sub-dur__hint {
  margin: 10px 0 0;
  font-size: 12.5px;
  color: var(--ax-l-text-3);
}

/* 不退款橙色提示条（照友站订阅页） */
.sub-norefund {
  display: flex;
  align-items: center;
  gap: 8px;
  margin: 0;
  padding: 12px 14px;
  border-radius: 14px;
  border: 1px solid rgba(224, 123, 57, 0.35);
  background: rgba(224, 123, 57, 0.1);
  color: #a85a10;
  font-size: 13.5px;
  line-height: 1.5;
}
.sub-norefund svg { flex: 0 0 auto; }
.sub-norefund--modal { margin-top: 6px; }

/* 所有线路与套餐均包含（照友站订阅页下半段四卡） */
.sub-included__title {
  margin: 0;
  font-size: 20px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.01em;
  color: var(--ax-l-text);
}
.sub-included__sub {
  margin: 6px 0 0;
  font-size: 14px;
  line-height: 1.55;
  color: var(--ax-l-text-2);
}
.sub-included__list {
  display: flex;
  flex-direction: column;
  gap: 12px;
  margin-top: 16px;
}
.sub-included__card {
  display: flex;
  gap: 14px;
  padding: 16px;
  border-radius: 18px;
  background: var(--ax-l-seg-bg);
}
.sub-included__icon {
  flex: 0 0 auto;
  width: 42px;
  height: 42px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  border-radius: 50%;
  background: var(--ax-l-surface);
  color: var(--ax-l-text);
}
.sub-included__text {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
}
.sub-included__text b {
  font-size: 16px;
  font-weight: 700;
  color: var(--ax-l-text);
}
.sub-included__text span {
  font-size: 14px;
  line-height: 1.55;
  color: var(--ax-l-text-2);
}

/* 优惠码（友站页内形态：标签＋圆角输入框＋应用钮同行） */
.sub-coupon__label {
  margin: 0 0 8px;
  font-size: 14px;
  color: var(--ax-l-text-2);
}
.sub-coupon__row { display: flex; gap: 8px; }
.sub-coupon__box {
  flex: 1;
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 0 14px;
  height: 46px;
  border-radius: 14px;
  border: 1px solid var(--ax-l-border);
  background: #ffffff;
  color: var(--ax-l-text-3);
  min-width: 0;
}
.sub-coupon__input {
  flex: 1;
  min-width: 0;
  border: none;
  background: transparent;
  color: var(--ax-l-text);
  font-size: 14px;
  outline: none;
}
.sub-coupon__apply {
  flex: 0 0 auto;
  padding: 0 18px;
  border-radius: 14px;
  border: 1px solid var(--ax-l-border);
  background: #ffffff;
  color: var(--ax-l-text);
  font-size: 14px;
  font-weight: 600;
  cursor: pointer;
}
.sub-coupon__apply:disabled { opacity: 0.45; cursor: not-allowed; }
.sub-coupon__ok { margin: 8px 0 0; font-size: 12.5px; color: var(--ax-l-text-2); }
.sub-coupon__err { margin: 8px 0 0; font-size: 12.5px; color: #d92d20; }

/* 结算明细（页内小字） */
.sub-summary {
  border-top: 1px solid var(--ax-l-divider);
  padding-top: 14px;
  display: flex;
  flex-direction: column;
  gap: 9px;
}
.sum-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  font-size: 13px;
  color: var(--ax-l-text-2);
}
.sum-row b { color: var(--ax-l-text); font-weight: 600; }
.sum-row--cut b { color: #e07b39; }
.sum-note { margin: 0; font-size: 12.5px; color: #e07b39; }

/* 吸底结算栏（友站 f039/f036：白/半透底＋顶发丝线；左名·时长＋总价，右彩虹胶囊钮高 46） */
.sub-sticky {
  position: fixed;
  left: 0;
  right: 0;
  bottom: 0;
  z-index: 40;
  background: rgba(255, 255, 255, 0.92);
  backdrop-filter: blur(14px) saturate(1.4);
  -webkit-backdrop-filter: blur(14px) saturate(1.4);
  border-top: 1px solid var(--ax-l-divider);
  padding-bottom: env(safe-area-inset-bottom);
}
.sub-sticky__inner {
  max-width: 760px;
  margin: 0 auto;
  min-height: 68px;
  padding: 10px 16px;
  display: flex;
  align-items: center;
  gap: 14px;
}
.sub-sticky__left {
  flex: 1 1 auto;
  display: flex;
  flex-direction: column;
  gap: 1px;
  min-width: 0;
}
.sub-sticky__name {
  font-size: 12.5px;
  color: var(--ax-l-text-2);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.sub-sticky__total {
  display: flex;
  align-items: baseline;
  gap: 8px;
  font-size: 19px;
  font-weight: var(--ax-fw-extrabold);
  color: var(--ax-l-text);
  font-variant-numeric: tabular-nums;
}
.sub-sticky__amount {
  display: inline-block;
  font-variant-numeric: tabular-nums;
  animation: sub-num-in 0.3s var(--ax-ease-pop) both;
}
.sub-sticky__total s { font-size: 12.5px; font-weight: 500; color: var(--ax-l-text-3); }
.sub-sticky__cny {
  font-size: 12.5px;
  font-weight: 500;
  color: var(--ax-l-text-2);
  font-variant-numeric: tabular-nums;
}
.sub-sticky__cta {
  flex: 0 0 auto;
  height: 46px;
  padding: 0 34px;
  border-radius: 999px;
  border: 1.5px solid transparent;
  background: var(--ax-rainbow-soft) padding-box, var(--ax-rainbow) border-box;
  color: #111111;
  font-size: 16px;
  font-weight: 600;
  white-space: nowrap;
  cursor: pointer;
  transition: transform var(--ax-press-dur) var(--ax-ease-spring), opacity 0.12s ease;
}
.sub-sticky__cta:active:not(:disabled) { transform: scale(var(--ax-press-scale)); }
.sub-sticky__cta:disabled { opacity: 0.45; cursor: not-allowed; }

/* ── 桌面端两列对照表＋独立结算卡（2026-12-08 批 B 第 10 项）── */
.sub-main {
  display: flex;
  flex-direction: column;
  gap: 22px;
  min-width: 0;
}
.sub-compare { display: none; }
.sub-head__text { flex: 1 1 auto; min-width: 0; }
.sub-sub { display: none; }
@media (min-width: 769px) {
  .sub-head, .sub-body { max-width: 1000px; }
  /* 桌面在用户中心壳内（全局顶栏 sticky 高 --utb-h），页头不吸顶不再叠玻璃；
     粘住会钻到顶栏底下。手机端吸顶玻璃不在此断点生效。 */
  .sub-head,
  html:not([data-theme='light']) .sub-head {
    position: static;
    padding: 14px 16px 6px;
    background: transparent;
    backdrop-filter: none;
    -webkit-backdrop-filter: none;
    border-bottom: none;
  }
  .sub-body { padding-bottom: 40px; }
  .sub-title { font-size: 36px; }
  .sub-sub {
    display: block;
    margin: 6px 0 0;
    font-size: 15px;
    color: var(--ax-l-text-2);
  }
  .sub-layout {
    display: grid;
    grid-template-columns: minmax(0, 1fr) 340px;
    gap: 24px;
    align-items: start;
  }
  /* 桌面端：对照表替代纵向卡片列表，吸底栏由结算卡承接 */
  .sub-compare { display: block; }
  .plan-list { display: none; }
  .sub-sticky { display: none; }
  .sub-side { position: sticky; top: 76px; }
}

/* 两列对照表：列头“套餐/价格”＋对比行＋每列底部按钮 */
.sub-compare__table {
  border: 1px solid var(--ax-l-border);
  border-radius: 20px;
  background: var(--ax-l-surface);
  overflow: hidden;
}
.sub-compare__row { display: flex; align-items: stretch; }
.sub-compare__row + .sub-compare__row { border-top: 1px solid var(--ax-l-divider); }
.sub-compare__label {
  flex: 0 0 96px;
  padding: 16px 0 16px 18px;
  font-size: 13px;
  color: var(--ax-l-text-2);
  display: flex;
  align-items: center;
}
.sub-compare__row--head .sub-compare__label { align-items: flex-start; padding-top: 20px; }
.sub-compare__cell {
  flex: 1 1 0;
  min-width: 0;
  padding: 14px 18px 14px 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
  justify-content: center;
}
.sub-compare__row--head .sub-compare__cell { padding-top: 18px; padding-bottom: 18px; }
.sub-compare__name { font-size: 17px; font-weight: 700; color: var(--ax-l-text); }
.sub-compare__price {
  font-size: 24px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.03em;
  color: var(--ax-l-text);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}
.sub-compare__price small { font-size: 13px; font-weight: 500; color: var(--ax-l-text-3); }
.sub-compare__annual { font-size: 12.5px; color: var(--ax-l-text-3); font-variant-numeric: tabular-nums; }
.sub-compare__row:not(.sub-compare__row--head):not(.sub-compare__row--foot) .sub-compare__cell {
  font-size: 14px;
  font-weight: 500;
  color: var(--ax-l-text);
}
/* 每列底部按钮：升级＝彩虹描边主钮，当前套餐＝禁用态 */
.sub-btn {
  width: 100%;
  height: 46px;
  border-radius: 999px;
  border: 1px solid var(--ax-l-border);
  background: #ffffff;
  color: var(--ax-l-text);
  font-size: 15px;
  font-weight: 600;
  cursor: pointer;
}
.sub-btn--primary {
  border: 1.5px solid transparent;
  background: var(--ax-rainbow-soft) padding-box, var(--ax-rainbow) border-box;
  color: #111111;
}
.sub-btn:disabled { opacity: 0.45; cursor: not-allowed; }

/* 独立结算卡：订单概要＋结算明细＋主钮 */
.sub-order {
  padding: 20px;
  border-radius: 20px;
  background: var(--ax-l-surface);
  border: 1px solid var(--ax-l-border);
  box-shadow: var(--ax-shadow-card-l);
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.sub-order__title { margin: 0; font-size: 18px; font-weight: var(--ax-fw-extrabold); color: var(--ax-l-text); }
.sub-order__line { margin: 0; font-size: 14px; line-height: 1.6; color: var(--ax-l-text-2); }
.sub-order__cta { width: 100%; margin-top: 4px; }

/* 移动端小项（2026-12-08 批 B Check）：价格 29px → 24px；
   时长胶囊 flex:1（约 77×38）→ 定宽约 63×42；
   吸底主钮 46px → 40px；结算卡内主钮隐藏（仍走吸底栏） */
@media (max-width: 768px) {
  .sub-cap { flex: none; width: 63px; height: 42px; min-height: 42px; }
  .sub-sticky__cta { height: 40px; }
  .sub-order__cta { display: none; }
  /* 2026-12-08 移动端全量 pass 第一批 P3（只改移动端，桌面端不动） */
  /* 订单概要卡（补遗 4）：友站无此卡，移动端整张拿掉；桌面端保留——
     桌面购买主钮在卡内（.sub-order__cta），整删会断桌面购买链，
     故只在 ≤768px 隐藏 */
  .sub-side { display: none; }
  /* 团体入口（补遗 4）：蓝色文字链 → 白色 pill 钮（移动端） */
  .sub-team-hint__link {
    display: inline-flex;
    align-items: center;
    height: 36px;
    min-height: 36px; /* 压过全站移动端 button{min-height:44px}，照胶囊高 */
    padding: 0 16px;
    border-radius: 999px;
    border: 1px solid var(--ax-l-border);
    background: var(--ax-l-surface);
    color: var(--ax-l-text);
    font-weight: 600;
  }
  /* 页头补前往流媒体钮（与返回＋标题同一行，照友站顶栏） */
  .sub-head__watch { display: inline-flex; }
  /* 吸底栏人民币换算行（应付总价 × 生效汇率，见 cnyLine） */
  .sub-sticky__cny {
    font-size: 12.5px;
    color: var(--ax-l-text-2);
    font-variant-numeric: tabular-nums;
  }
}

/* 确认弹窗明细 */
.cfm { display: flex; flex-direction: column; gap: 10px; }
.cfm-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  font-size: 13.5px;
  color: var(--ax-l-text-2);
}
.cfm-row b { color: var(--ax-l-text); font-weight: 600; }
/* 跨线路切换：原线路 → 新线路（目标线加粗高亮） */
.cfm-line-switch {
  display: inline-flex;
  align-items: center;
  flex-wrap: wrap;
  justify-content: flex-end;
  gap: 6px;
}
.cfm-line-switch__from { color: var(--ax-l-text-2); font-weight: 500; }
.cfm-line-switch__arrow { color: var(--ax-l-text-3); font-weight: 500; }
.cfm-line-switch__to { color: var(--ax-l-text); font-weight: 700; }
.cfm-line-note {
  margin: 0;
  padding: 8px 10px;
  border-radius: 10px;
  border: 1px solid rgba(224, 123, 57, 0.35);
  background: rgba(224, 123, 57, 0.1);
  color: #a85a10;
  font-size: 12.5px;
  line-height: 1.5;
}
.cfm-row--cut b { color: #e07b39; }
.cfm-row--total {
  border-top: 1px solid rgba(128, 128, 140, 0.25);
  padding-top: 10px;
  font-size: 15px;
  font-weight: 700;
}
.cfm-neg { color: #d92d20 !important; }
.cfm-warn { margin: 2px 0 0; font-size: 12.5px; color: #d92d20; }
.cfm-btn {
  padding: 11px 22px;
  border-radius: 999px;
  font-size: 13.5px;
  font-weight: 700;
  cursor: pointer;
  border: 1px solid rgba(128, 128, 140, 0.35);
  background: transparent;
  color: var(--ax-l-text);
}
.cfm-btn:disabled { opacity: 0.45; cursor: not-allowed; }

/* 深色主题：全站口径是「深色＝html 无 data-theme、只有浅色才写 data-theme='light'」
   （useTheme.ts 的 applyTheme）。此前整段挂在 html[data-theme='dark'] 上——该属性
   永远不会出现，深色覆盖成死代码，深色下整页落回 :root 浅色令牌变白底（2026-11-15 修）。
   令牌值与用户中心壳 AxAccountLayout 的深色套同源（页底 #09090b／卡面 #111214），
   骨架/滑杆/吸底栏同步跟随；浅色态不进本段、保持原样。 */
html:not([data-theme='light']) .sub-page {
  background: #09090b;
  color: #fbfcfd;
  --ax-l-bg: #09090b;
  --ax-l-surface: #111214;
  --ax-l-border: #26262a;
  --ax-l-divider: #26262a;
  --ax-l-text: #fbfcfd;
  --ax-l-text-2: var(--ax-d-text-2);
  --ax-l-text-3: var(--ax-d-text-3);
  --ax-l-seg-bg: #1b1c1e;
  --ax-l-input-bg: #242526;
  --ax-l-active: #2d2d2f;
}
html:not([data-theme='light']) .cfm-line-note {
  color: #f0a35e;
  border-color: rgba(240, 163, 94, 0.4);
  background: rgba(240, 163, 94, 0.12);
}
html:not([data-theme='light']) .plan-card--on { box-shadow: var(--ax-shadow-card-d); }
html:not([data-theme='light']) .sub-norefund {
  color: #f0a35e;
  border-color: rgba(240, 163, 94, 0.4);
  background: rgba(240, 163, 94, 0.12);
}
html:not([data-theme='light']) .sub-included__icon { background: #2d2d2f; }
html:not([data-theme='light']) .sub-back:active { background: rgba(255, 255, 255, 0.08); }
html:not([data-theme='light']) .sub-coupon__box,
html:not([data-theme='light']) .sub-coupon__apply { background: #111214; }
html:not([data-theme='light']) .plan-radio--on::after { background: #111214; }
html:not([data-theme='light']) .sub-seg__thumb { background: #2d2d2f; box-shadow: none; }
html:not([data-theme='light']) .sub-seg__item--on { color: #fbfcfd; }
html:not([data-theme='light']) .sub-cap__thumb { background: #fbfcfd; }
html:not([data-theme='light']) .sub-cap--on { color: #111214; }
html:not([data-theme='light']) .sub-slider__knob { background: #2e2e33; box-shadow: var(--ax-shadow-thumb-d); }
html:not([data-theme='light']) .sub-slider__bubble-in {
  background: #fbfcfd;
  color: #111214;
  box-shadow: 0 6px 18px rgba(0, 0, 0, 0.4);
}
html:not([data-theme='light']) .sub-slider:focus-visible + .sub-slider__thumb .sub-slider__knob {
  box-shadow: 0 0 0 4px rgba(255, 255, 255, 0.22), var(--ax-shadow-thumb-d);
}
html:not([data-theme='light']) .sub-sticky { background: rgba(13, 13, 15, 0.92); }
html:not([data-theme='light']) .sub-sticky__cta {
  position: relative;
  background: linear-gradient(var(--ax-glass-btn-d), var(--ax-glass-btn-d));
  color: #ffffff;
}
/* 彩虹环切（texture-tokens-3）：彩虹只走 1.5px 细环（::before mask 环切），
   钮面只留玻璃层；浅色基规则不动。 */
html:not([data-theme='light']) .sub-sticky__cta::before {
  content: "";
  position: absolute;
  inset: 0;
  border-radius: inherit;
  padding: var(--ax-rainbow-border-w);
  background: var(--ax-rainbow);
  -webkit-mask: linear-gradient(#fff 0 0) content-box, linear-gradient(#fff 0 0);
  -webkit-mask-composite: xor;
  mask: linear-gradient(#fff 0 0) content-box, linear-gradient(#fff 0 0);
  mask-composite: exclude;
  pointer-events: none;
}
/* 禁用态彩虹退场：环随之一并隐藏 */
.sub-sticky__cta:disabled::before {
  display: none;
}

/* 降级动效（prefers-reduced-motion）：保留状态切换，去掉位移/缩放/淡入 */
@media (prefers-reduced-motion: reduce) {
  .sub-seg__thumb,
  .sub-seg__item,
  .sub-cap__thumb,
  .sub-cap,
  .plan-card,
  .plan-radio,
  .plan-radio::after,
  .sub-slider__thumb,
  .sub-slider__knob,
  .sub-slider__bubble-in { transition: none !important; }
  .sub-seg__item:active,
  .sub-cap:active,
  .plan-card:active { transform: none; }
  .sub-slider-wrap--dragging .sub-slider__knob,
  .sub-slider:active + .sub-slider__thumb .sub-slider__knob { transform: none; }
  .plan-card--on .plan-card__price,
  .plan-radio--on,
  .sub-dur__num,
  .sub-sticky__amount { animation: none !important; }
  .sub-cap--on { transition-delay: 0s; }
}
</style>
