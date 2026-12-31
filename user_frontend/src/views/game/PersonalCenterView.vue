<template>
  <!-- 桌面并壳（2026-11-14 统一壳单）：≥769px 经闸门进 AxAccountLayout
       与其余用户中心页同壳同侧栏；≤768px 透传，本页 app 形态一字不动 -->
  <AxAccountShellGate>
  <div class="ov-page" :class="{ 'ov-dark': themeResolved === 'dark' }">
    <div class="ov-inner">
      <!-- 页头品牌行已删（2026-11-14 顶栏统一单）：顶栏由 App.vue 的
           AxTopBar 全区统一承接（sticky 玻璃条＋「前往流媒体」胶囊），
           本页不再自带一份（原实现无彩虹边框、且不固定） -->

      <!-- 加载态（2026-11-15 假空态根治，照友站 f030）：订阅数据未落定前
           整页不渲染任何占位（全页加载层已按用户口径删除，2026-11-18），
           会员卡/按钮行/徽章一律等数据到位再一起出现，不许先渲染
           「未开通」等结论 -->
      <template v-if="subsLoaded">
      <!-- 已到期提醒横幅（2026-12-21，照友站概览）：仅非白名单、无生效中订阅、
           有已过期记录且非子账号时显示；暖琥珀玻璃卡＋彩虹描边「立即续费」胶囊 -->
      <section v-if="isExpired && !isSubAccount" class="ov-expired" aria-label="会员已到期">
        <p class="ov-expired__title">{{ expiredBannerTitle }}</p>
        <RouterLink class="ov-expired__btn" to="/game/account/subscribe">立即续费</RouterLink>
      </section>

      <!-- 跨年活动中心入口胶囊（2026-12-25）：只读后端真实 promo 态（活动开启且窗口内才渲染），
           不塞顶栏、不抢主 CTA；组件自身丢空时页面不占位 -->
      <EventsEntryCapsule class="ov-ev-entry" />

      <!-- 页头大标题已删（2026-11-15 照友站 t90 帧）：友站概览顶栏下直接是
           会员卡、没有「概览」大标题，本页 H1 一并摘除（仅本页） -->
      <!-- 桌面端概览新布局（2026-12-08 批 B 第 9 项，照参考站桌面账户页）：
           问候 H1＋副标题、深渐变会员大卡、黄色提醒条、四张小白卡、
           “我的订阅”与“最近观看”两栏；.ov-desk 仅 ≥769px 显示，
           移动端与参考一致、无问候语与小卡，原 .ov-hero 布局不动 -->
      <div class="ov-desk">
        <header class="ov-greet">
          <div class="ov-greet__text">
            <h1 class="ov-greet__title">{{ greetingText }}，{{ displayName }}</h1>
            <p class="ov-greet__sub">欢迎回来，今天也来看点好片吧。</p>
          </div>
          <div class="ov-greet__actions">
            <RouterLink class="ov-btn ov-btn--ghost" to="/game/account/subscribe">我的订阅</RouterLink>
            <RouterLink class="ov-btn ov-btn--primary" to="/library">前往流媒体</RouterLink>
          </div>
        </header>

        <!-- 深渐变会员大卡：左套餐名＋“当前套餐”徽章＋每月到期日＋到期
             时刻＋前往流媒体＋自动续费；右三项统计（剩余流量/设备/子账号） -->
        <section class="ov-plan" aria-label="当前套餐">
          <div class="ov-plan__left">
            <h2 class="ov-plan__name">
              {{ memberPlanName }}
              <span v-if="activeSub" class="ov-plan__badge">当前套餐</span>
              <span v-else-if="isExpired" class="ov-plan__badge ov-plan__badge--expired">已到期</span>
            </h2>
            <p v-if="resetDayText" class="ov-plan__line">每月到期日 {{ resetDayText }} 日</p>
            <p v-if="expiryDateDash" class="ov-plan__line">
              将在 {{ expiryDateDash }}<template v-if="expiryTimeText"> {{ expiryTimeText }}</template> 到期
            </p>
            <p v-if="isExpired" class="ov-plan__line ov-plan__line--expired">已于 {{ expiredDateText }} 到期</p>
            <div class="ov-plan__actions">
              <RouterLink class="ov-btn ov-btn--light" to="/library">前往流媒体</RouterLink>
              <span v-if="activeSub && !isSubAccount" class="ov-plan__renew">
                自动续费
                <button
                  type="button"
                  class="ov-switch"
                  :class="{ 'ov-switch--on': activeSub.auto_renew }"
                  role="switch"
                  :aria-checked="activeSub.auto_renew"
                  aria-label="自动续费开关"
                  :disabled="autoRenewBusy"
                  @click="toggleAutoRenew"
                >
                  <span class="ov-switch__knob"></span>
                </button>
              </span>
            </div>
          </div>
          <div class="ov-plan__stats">
            <div class="ov-plan__stat">
              <span class="ov-plan__stat-value">{{ heroTrafficValue }}</span>
              <span class="ov-plan__stat-sub">{{ heroTrafficSub }}</span>
            </div>
            <div class="ov-plan__stat">
              <span class="ov-plan__stat-value">设备 {{ heroDeviceText }}</span>
            </div>
            <div class="ov-plan__stat">
              <span class="ov-plan__stat-value">子账号 {{ heroSubAccountText }}</span>
            </div>
          </div>
        </section>

        <!-- 黄色提醒条：参考站固定文案（账户剩 1499GB 时也在显示），
             本站照原文常显；按钮开既有购流量弹窗 -->
        <div class="ov-alert" role="note">
          <span>剩余流量不足 30%？现在充值流量包，继续畅看 4K 大片。</span>
          <button type="button" class="ov-alert__btn" @click="trafficModalOpen = true">购买流量包</button>
        </div>

        <!-- 四张小白卡：钱包 / 订阅 / 设备 / 邀请 -->
        <section class="ov-cards" aria-label="快捷入口">
          <RouterLink class="ov-card" to="/wallet">
            <span class="ov-card__title">我的钱包</span>
            <span class="ov-card__value">{{ walletCardValue }}</span>
            <span class="ov-card__link">查看详情 ›</span>
          </RouterLink>
          <RouterLink class="ov-card" to="/game/account/subscribe">
            <span class="ov-card__title">我的订阅</span>
            <span class="ov-card__value">{{ memberPlanName }}</span>
            <span class="ov-card__link">查看详情 ›</span>
          </RouterLink>
          <RouterLink class="ov-card" to="/game/account/settings">
            <span class="ov-card__title">我的设备</span>
            <span class="ov-card__value">{{ heroDeviceText }}</span>
            <span class="ov-card__link">查看详情 ›</span>
          </RouterLink>
          <RouterLink class="ov-card" to="/game/account/invite">
            <span class="ov-card__title">邀请好友</span>
            <span class="ov-card__value">{{ inviteCardValue }}</span>
            <span class="ov-card__link">查看详情 ›</span>
          </RouterLink>
        </section>

        <!-- 两栏：“我的订阅”卡与“最近观看”卡 -->
        <section class="ov-panels">
          <div class="ov-panel">
            <h3 class="ov-panel__title">我的订阅</h3>
            <p class="ov-panel__plan">{{ memberPlanName }}</p>
            <p v-if="resetDayText" class="ov-panel__line">每月到期日 {{ resetDayText }} 日</p>
            <p v-if="expiryDateDash" class="ov-panel__line">
              将在 {{ expiryDateDash }}<template v-if="expiryTimeText"> {{ expiryTimeText }}</template> 到期
            </p>
            <p v-if="isExpired" class="ov-panel__line">已于 {{ expiredDateText }} 到期</p>
            <RouterLink class="ov-btn ov-btn--ghost ov-panel__btn" to="/game/account/subscribe">查看订阅详情</RouterLink>
          </div>
          <div class="ov-panel">
            <h3 class="ov-panel__title">最近观看</h3>
            <RouterLink
              v-if="recentItem"
              class="ov-recent"
              :to="{ name: 'media-detail', params: { id: recentItem.id } }"
            >
              <span class="ov-recent__thumb">
                <img v-if="recentImage" :src="recentImage" alt="" loading="lazy" decoding="async" />
              </span>
              <span class="ov-recent__main">
                <span class="ov-recent__name">{{ recentTitle }}</span>
                <span v-if="recentSub" class="ov-recent__sub">{{ recentSub }}</span>
                <span class="ov-recent__bar"><i :style="{ width: `${recentProgress}%` }"></i></span>
                <span class="ov-recent__meta">
                  <span>{{ recentProgress }}%</span>
                  <span v-if="recentRemaining">剩余 {{ recentRemaining }}</span>
                </span>
              </span>
            </RouterLink>
            <p v-else class="ov-recent__empty">还没有观看记录，去片库挑一部好片吧。</p>
          </div>
        </section>
      </div>

      <!-- 桌面双栏：左会员卡（有效期＋自动续费），右本月流量。
           窄屏改成上下排，不把右栏裁出视口。没有月流量额度时右栏用真实剩余天数，不写假的 GB。 -->
      <div class="ov-hero">
      <div class="ov-hero__card">
      <!-- 会员卡：全站唯一实现 AxMemberCard（质感第二波 2026-11-18 收敛，
           原实现已删）；卡面右上为全站统一新标 BrandMark，线路切换
           走下方 Emby「服务器地址」行开弹层 -->
      <AxMemberCard
        :brand="branding.site_name"
        :plan-name="memberPlanName"
        :user-line="memberUserLine"
        :status-text="isExpired ? '已到期' : ''"
        :family-text="isSubAccount ? `家庭子账号 · 来自主账号 @${parentUsername}` : ''"
      />

      <!-- 卡下：左有效期，右自动续费。照友站 t90 帧，本行之下直接是
           「本月剩余流量」——徽章行（创世元老 · No.1）与扣款说明行已于
           2026-11-15 摘除（仅摘概览展示；身份数据与「我的」页不动） -->
      <div class="ov-expiry">
        <span v-if="isExpired">已于 {{ expiredDateText }} 到期</span>
        <span v-else-if="expiryText">有效期至 {{ expiryText }}</span>
        <span v-else>{{ memberStatusText }}</span>
        <!-- 子账号不显示自动续费开关：续费设置归主账号（后端亦按本人过滤） -->
        <span v-if="activeSub && !isSubAccount" class="ov-expiry__renew">
          自动续费
          <button
            type="button"
            class="ov-switch"
            :class="{ 'ov-switch--on': activeSub.auto_renew }"
            role="switch"
            :aria-checked="activeSub.auto_renew"
            aria-label="自动续费开关"
            :disabled="autoRenewBusy"
            @click="toggleAutoRenew"
          >
            <span class="ov-switch__knob"></span>
          </button>
        </span>
      </div>
      </div>

      <div class="ov-hero__meter">

      <!-- 有月额度才显示流量大数字。单位和重置日来自接口，不写死 GB 数。
           加载中不渲染占位（骨架已删，2026-11-18），数据到位直接出。 -->
      <section v-if="traffic?.enabled" class="ov-quota" aria-label="本月剩余流量">
        <p class="ov-quota__label">本月剩余流量</p>
        <p class="ov-quota__big">{{ trafficRemainGb }}<span class="ov-quota__unit">GB</span></p>
        <p class="ov-quota__remain">剩余 {{ trafficRemainPct }}%</p>
        <div class="ov-bar" role="img" :aria-label="`本月流量剩余 ${trafficRemainPct}%`">
          <div class="ov-bar__fill" :style="{ transform: `scaleX(${trafficRemainPct / 100})` }"></div>
        </div>
        <div class="ov-quota__meta">
          <span>已用 {{ trafficUsedText }} / {{ trafficQuotaText }} GB</span>
          <span>{{ trafficResetText }}</span>
        </div>
        <p v-if="traffic.exhausted" class="ov-quota__meta-line">
          <template v-if="isSubAccount">本月流量已用完（与主账号共享），购买流量请用主账号操作。</template>
          <template v-else>本月流量已用完，购买流量包后可继续播放。</template>
        </p>
      </section>
      <!-- 「订阅剩余 N 天」大字块已删（2026-11-15 对照友站）：到期信息
           只留会员卡下「有效期至」一处；无月流量额度时右栏不渲染，
           不再拿「未开通」结论占位 -->

      <!-- 购买类入口对子账号隐藏（后端接口同步 403）：子账号没有自己的
           订阅与钱包，续费/购流量都回主账号操作 -->
      <div v-if="!isSubAccount" class="ov-actions">
        <RouterLink class="ov-btn ov-btn--primary" to="/game/account/subscribe">{{ planCta }}</RouterLink>
        <button v-if="traffic?.enabled" type="button" class="ov-btn" @click="trafficModalOpen = true">购买流量</button>
      </div>
      </div>
      </div>

      <!-- 状态预警（订阅临期；数据复用本页已加载状态，不触发时整块不渲染） -->
      <StatusAlertBar
        :active-sub="activeSub"
      />

      <!-- 「最近动态」整区已删（2026-11-15）：订阅记录页已有动态可查；
           账户余额降为下方「常用」里的一行（行尾金额＋箭头），不再独立大区 -->

      <!-- Emby 段：图标＋两行＋chevron；弹幕 API 行照友站 f0001（第二行），
           点进设置页活跃会话组（ApiKeysPanel 含弹幕 Token 创建） -->
      <section class="ov-sec">
        <div class="ov-sec__head">
          <h2 class="ov-sec__title">Emby</h2>
        </div>
        <button type="button" class="ov-irow" @click="linesSheetOpen = true">
          <MonitorPlay :size="25" class="ov-irow__icon" aria-hidden="true" />
          <span class="ov-irow__main">
            <span class="ov-irow__name">服务器地址</span>
            <span class="ov-irow__sub">{{ serverAddressSub }}</span>
          </span>
          <ChevronRight :size="18" class="ov-row__chev" aria-hidden="true" />
        </button>
        <!-- 弹幕 API 行（2026-11-18 自查 M-1，照友站 Emby 组第二行）：
             副文案照友站原文；落点 2026-11-18 改就地专职弹层
             （DanmuApiSheet，友站形态 1:1），不再跳设置页 #api-keys -->
        <button type="button" class="ov-irow" @click="danmuSheetOpen = true">
          <Captions :size="25" class="ov-irow__icon" aria-hidden="true" />
          <span class="ov-irow__main">
            <span class="ov-irow__name">弹幕 API</span>
            <span class="ov-irow__sub">生成 Token，填入播放器的弹幕设置</span>
          </span>
          <ChevronRight :size="18" class="ov-row__chev" aria-hidden="true" />
        </button>
      </section>

      <!-- 登录设备卡：数据源＝用户侧设备接口（deviceApi.mine），拿不到整段不渲染 -->
      <section v-if="devicesData" class="ov-sec">
        <div class="ov-sec__head">
          <h2 class="ov-sec__title">设备</h2>
          <RouterLink class="ov-sec__more" to="/game/account/settings">
            {{ deviceCountText }}
          </RouterLink>
        </div>
        <div v-for="d in previewDevices" :key="d.device_id" class="ov-drow">
          <component :is="deviceIcon(d)" :size="24" class="ov-drow__icon" aria-hidden="true" />
          <span class="ov-drow__name">{{ deviceLabel(d) }}</span>
          <span class="ov-drow__status" :class="{ 'ov-drow__status--on': d.is_online }">
            {{ d.is_online ? '在线' : relTime(d.last_seen_at) }}
          </span>
        </div>
      </section>

      <!-- 常用（照友站概览末段）：账户余额一行（行尾金额＋箭头，走现有
           钱包接口数据）＋邀请好友＋使用说明（外链未配不渲染）；
           原邀请横幅并入本段，不再重复出现 -->
      <section class="ov-sec">
        <div class="ov-sec__head">
          <h2 class="ov-sec__title">常用</h2>
        </div>
        <!-- 子账号没有钱包：余额行隐藏（钱包页的购买/兑换后端同步 403） -->
        <RouterLink v-if="walletInfo && !isSubAccount" class="ov-trow" to="/wallet">
          <span class="ov-trow__name">账户余额</span>
          <span class="ov-trow__value">${{ walletInfo.balance }}</span>
          <ChevronRight :size="18" class="ov-row__chev" aria-hidden="true" />
        </RouterLink>
        <RouterLink class="ov-trow" to="/game/account/invite">
          <span class="ov-trow__name">邀请好友</span>
          <ChevronRight :size="18" class="ov-row__chev" aria-hidden="true" />
        </RouterLink>
        <a
          v-if="docsUrl"
          class="ov-trow"
          :href="docsUrl"
          target="_blank"
          rel="noopener"
        >
          <span class="ov-trow__name">使用说明</span>
          <ArrowUpRight :size="18" class="ov-row__chev" aria-hidden="true" />
        </a>
      </section>

      </template>
    </div>

    <!-- 购流量弹窗（时间换流量真成交；余额购买页签等钱包上线） -->
    <TrafficPurchaseModal
      v-model:open="trafficModalOpen"
      :traffic="traffic"
      :rule="traffic?.exchange_rule ?? null"
      @exchanged="onTrafficExchanged"
    />

    <!-- Emby 线路弹层：服务器地址行点开（2026-11-13 形态对齐，不再跳播放账号页）；
         弹层内刷新经 refresh 事件重拉账号卡（loadOverview） -->
    <ServerLinesSheet
      :open="linesSheetOpen"
      :card="accountCard"
      :expired="isExpired"
      :dark="themeResolved === 'dark'"
      @close="linesSheetOpen = false"
      @refresh="loadOverview"
    />

    <!-- 弹幕 API 专职弹层：弹幕 API 行点开（2026-11-18 友站形态 1:1，
         就地完成 Token 生成/线路选择/地址复制，不再跳设置页） -->
    <DanmuApiSheet
      :open="danmuSheetOpen"
      :dark="themeResolved === 'dark'"
      @close="danmuSheetOpen = false"
    />

  </div>
  </AxAccountShellGate>
</template>

<script setup lang="ts">
/**
 * 概览（/game/account）：2026-11-13 按 参考站 原站用户中心首页 1:1 返工——
 * 页头（品牌＋前往流媒体胶囊）＋会员卡（斜向粉彩渐变＋细斜纹）＋有效期行
 * ＋大数字区（剩余天数映射）＋双按钮＋Emby/设备/常用平面段，页面到
 * 常用段结束；「我的权益」「账号」两段与退出登录按钮已按用户
 * 2026-11-13 令摘除（友站概览没有这三段）——我的订阅/账号设置/代理
 * 中心入口在「我的」页与桌面侧栏，退出登录在「我的」页、顶栏账户
 * 菜单与账号设置页均有；「成长」整段（等级/成就/馆灵）已按用户
 * 2026-11-13 圈删令摘除；自创的「我的片子」归组（想看/我的求片/我的
 * 收藏/追剧订阅）同日按用户令摘除——友站概览无此组：我的收藏归底坞
 * 收藏页签、求片归求片页、想看与追剧订阅归条目详情页动作区，追剧订阅
 * 管理面板归账号设置页。
 * 页面跟随用户外观（浅/深本地变量切换，不再经纸色布局强制浅色）。
 * 所有数字/条目只用现有接口数据：订阅（subscriptionApi）、账号卡
 * （embyApi.getAccountCard）、设备（deviceApi.mine，用户侧设备接口，
 * 含在线状态与最后活跃时间）。（原公益资格状态已随福利服役族删除。）
 * 弹幕 API 行（2026-11-18 自查 M-1）：照友站 Emby 组第二行，落点为
 * 设置页活跃会话组 #api-keys（ApiKeysPanel 内创建弹幕 Token）。
 * 流量额度（2026-11-13 一期）：套餐声明月额度时才出现流量区＋
 * 购流量弹窗（trafficApi）；没声明整段不渲染。
 * 2026-11-14 订阅重做（概览承担「我的订阅」，照友站）：套餐卡加
 * 「切换线路>」；流量改圆环卡；新增自动续费开关行（后端引擎真
 * 扣款）、账户余额卡、最近动态（真实订阅记录）、邀请横幅；
 * 按钮收敛为每卡最多一个本卡动作。
 * 2026-11-15 假空态根治＋对照友站收口：订阅改走单一数据源
 * useSubscriptionStore，落定前整页不渲染（全页加载层已删，2026-11-18），
 * 不再先渲染「未开通」；删「订阅剩余 N 天」大字块（到期只留卡下
 * 「有效期至」）与「最近动态」整区；账户余额降为「常用」段一行
 * （行尾金额＋箭头），邀请横幅并入「常用」；设备计数改有效设备数
 * active_count / 上限（原 count 为历史登记总数，曾显示 15 / 3 台）。
 * 「服务器地址」行 2026-11-13 起改开线路弹层（ServerLinesSheet，友站
 * 同行点开即弹层；用户 23:15 亲点），不再跳播放账号整页。
 * （播放账号页已随 2026-11-18 删除单整页删除。）
 */
import { computed, onActivated, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import {
  Apple, ArrowUpRight, Captions, ChevronRight, Monitor, MonitorPlay, Route, Smartphone, Tv,
  type LucideIcon,
} from 'lucide-vue-next'
import AxAccountShellGate from '@/components/ax/AxAccountShellGate.vue'
import AxMemberCard from '@/components/ax/AxMemberCard.vue'
import StatusAlertBar from '@/components/profile/StatusAlertBar.vue'
import TrafficPurchaseModal from '@/components/profile/TrafficPurchaseModal.vue'
import {
  formatGbValue,
  formatResetDate,
  getTraffic,
  type TrafficOverview,
  type TrafficSummary,
} from '@/api/traffic'
import ServerLinesSheet from '@/components/profile/ServerLinesSheet.vue'
import DanmuApiSheet from '@/components/profile/DanmuApiSheet.vue'
import {
  embyApi, subscriptionApi,
  type AccountCard, type PortalResumeItem,
} from '@/api'
import { imageAuthUrl, ticksToSeconds } from '@/api/emby'
import { subAccountsApi, type SubAccountManagement } from '@/api/subAccounts'
import { walletApi, type WalletInfo } from '@/api/wallet'
import {
  deviceApi, inviteApi,
  type MyDevice, type MyDevicesResponse,
} from '@/api/economy'
import EventsEntryCapsule from '@/components/ax/EventsEntryCapsule.vue'
import { useEventsPromo } from '@/composables/useEventsPromo'
import { resolvePromo } from '@/utils/eventsPromo'
import { primaryPlanCta } from '@/utils/subscriptionCta'
import { planDisplayName } from '@/utils/subscriptionDisplay'
import { useUserStore } from '@/stores/user'
import { useSubscriptionStore } from '@/stores/subscription'
import { communityLinks, initCommunityLinks } from '@/composables/useCommunityLinks'
import { branding } from '@/composables/useBranding'
import { useTheme } from '@/composables/useTheme'
import { useToast } from '@/composables/useToast'

const toast = useToast()
const userStore = useUserStore()
// 本页已从路由守卫 V4_PATHS 摘除（router/index.ts），html[data-theme] 由守卫按
// 用户外观恢复；页面深浅以用户外观解析值为准，.ov-dark 回滚块保留作主题竞态兜底
const { resolved: themeResolved } = useTheme()

const displayName = computed(() => userStore.user?.username || '我的')
const whitelistIdentity = computed(() => userStore.user?.whitelist_identity ?? null)
// 家庭子账号（2026-11-15）：身份来自登录态下发（authApi 的 user），
// 订阅/流量展示本就按主账号下发，这里只决定标识与入口显隐
const isSubAccount = computed(() => userStore.user?.is_sub_account === true)
const parentUsername = computed(() => userStore.user?.parent_username ?? '')

// ── 总览数据 ──
// 订阅改走单一数据源 useSubscriptionStore（2026-11-15）：与「我的」页
// 同源同拍；loaded 落定前整页不渲染（见模板 v-if="subsLoaded"），
// 不再先按空数组渲染「未开通」。
const subStore = useSubscriptionStore()
const subsLoaded = computed(() => subStore.loaded)
const activeSub = computed(() => subStore.activeSub)
const expiredSub = computed(() => subStore.expiredSub)
/** 「已到期」态：非白名单、无生效中订阅、且存在已过期订阅（2026-12-21 照友站） */
const isExpired = computed(
  () => !whitelistIdentity.value && !activeSub.value && expiredSub.value !== null,
)
/** 会员卡下主按钮文案（2026-12-27 用户亲抓）：未开通（从未订阅 / 无订阅记录）
 * 显示「立即开通」；已开通 / 已过期（确有订阅历史）才显示「续费订阅」 */
const planCta = computed(() =>
  primaryPlanCta({
    active: activeSub.value !== null,
    expired: expiredSub.value !== null,
    hasHistory: subStore.subscriptions.length > 0,
  }),
)
const accountCard = ref<AccountCard | null>(null)
/** 会员卡文案：套餐名 / 用户名·公开 ID / 状态（全部真实数据；
 * 公开 ID 缺失时只剩用户名，不许拿数字 id 兜底） */
const memberPlanName = computed(() => {
  // #7 套餐展示名统一走 planDisplayName：国内直连下叫移动家庭版/移动直连版，
  // 国际线路保持原名（订阅行只有 plan_name + line_category，权益缺失时回退看原名）。
  if (activeSub.value) {
    return planDisplayName(activeSub.value.plan_name, activeSub.value.line_category, undefined)
  }
  if (isExpired.value && expiredSub.value) {
    return planDisplayName(expiredSub.value.plan_name, expiredSub.value.line_category, undefined)
  }
  return '未开通'
})
const memberUserLine = computed(() => {
  const pid = userStore.user?.public_id
  return pid ? `${displayName.value} · ID ${pid}` : displayName.value
})
const memberStatusText = computed(() => {
  if (whitelistIdentity.value) return '白名单'
  if (activeSub.value) return '生效中'
  return isExpired.value ? '已到期' : '未开通'
})
/** 有效期文案（YYYY.MM.DD）：取订阅到期 */
const expiryText = computed(() => {
  return activeSub.value ? activeSub.value.end_date.slice(0, 10).replace(/-/g, '.') : ''
})
/** 已到期文案（YYYY.MM.DD）与横幅标题「会员已于 M 月 D 日到期」 */
const expiredDateText = computed(() => {
  if (!isExpired.value || !expiredSub.value) return ''
  return expiredSub.value.end_date.slice(0, 10).replace(/-/g, '.')
})
const promoReturnDays = ref(0)
const eventsPromo = useEventsPromo()
const expiredBannerTitle = computed(() => {
  if (!isExpired.value || !expiredSub.value) return ''
  const d = expiredSub.value.end_date.slice(0, 10)
  const base = `会员已于 ${Number(d.slice(5, 7))} 月 ${Number(d.slice(8, 10))} 日到期`
  // 跨年活动：到期 30 天内续费送天（后端 promo 态驱动，期外不显示）
  const endMs = new Date(expiredSub.value.end_date.replace(' ', 'T')).getTime()
  if (promoReturnDays.value > 0 && Date.now() - endMs <= 30 * 86400_000) {
    return `${base} · 跨年活动续费送 ${promoReturnDays.value} 天`
  }
  return base
})

/** 使用说明外链（后台可配，未配不渲染；与「我的」页同源） */
const docsUrl = computed(() => communityLinks.docs_url || '')

/** 服务器地址行副文案：线路数＝账号卡下发的服地址数（真实数据） */
const serverAddressSub = computed(() => {
  const n = (accountCard.value?.realms ?? []).filter(r => r.base_url).length
  return n > 0 ? `${n} 条线路 · 点开查看与复制地址` : '点开查看与复制地址'
})

// ── 流量段（trafficApi：套餐声明月额度才 enabled；拿不到整段不渲染） ──
const traffic = ref<TrafficOverview | null>(null)
const trafficModalOpen = ref(false)
const trafficRemainGb = computed(() => formatGbValue(traffic.value?.remaining_bytes))
const trafficRemainPct = computed(() => {
  const pct = 100 - (traffic.value?.used_pct ?? 0)
  return Math.min(100, Math.max(0, Math.round(pct)))
})
/* meta 行照友站帧：已用/总量都按 GB（一单位收尾「0.3 / 500 GB」，无「共」字），
 * 不许 formatBytes 在 <1GB 时跳成 MB（2026-11-15 对帧实证） */
const trafficUsedText = computed(() => formatGbValue(traffic.value?.used_bytes))
const trafficQuotaText = computed(() => formatGbValue(traffic.value?.quota_bytes))
const trafficResetText = computed(() =>
  traffic.value ? formatResetDate(traffic.value.reset_date) : '',
)
async function loadTraffic() {
  const res = await getTraffic()
  if (res) traffic.value = res
}
function onTrafficExchanged(_summary: TrafficSummary) {
  // #12 成交后回抛的只是 TrafficSummary（不含 wallet_balance / exchange_rule 等
  // 概览字段）：余额购流量会扣减钱包余额，若拿 summary 拼旧概览，弹窗「当前余额」
  // 与「账户余额」行会挂着旧值假装最新。不拼旧值，静默重拉流量概览（含最新余额）
  // 与钱包；时间换流量还会扣减套餐有效时长，订阅到期日也一并刷新。
  void loadTraffic()
  void loadWallet()
  void subStore.refresh()
}

// ── 账户余额卡（钱包接口：拿不到/未启用整卡不渲染） ──
const walletInfo = ref<WalletInfo | null>(null)
async function loadWallet() {
  try {
    const res = await walletApi.get()
    if (res && res.wallet_enabled !== false) walletInfo.value = res
  } catch { /* 钱包接口失败整卡不渲染 */ }
}

// ── 桌面端概览新布局（2026-12-08 批 B 第 9 项：照参考站桌面账户页）──
// 问候 H1 / 深渐变会员大卡 / 四张小白卡 / “我的订阅”与“最近观看”两栏 /
// 黄色提醒条；仅 ≥769px 显示（.ov-desk 类），移动端与参考一致、无问候
// 语与小卡，保留原 .ov-hero 布局不动。
/** 问候语：按小时分段；11:00 起“下午好”（参考站 11:11 实测为“下午好”） */
const greetingText = computed(() => {
  const h = new Date().getHours()
  if (h >= 5 && h < 9) return '早上好'
  if (h >= 9 && h < 11) return '上午好'
  if (h >= 11 && h < 18) return '下午好'
  if (h >= 18 && h < 24) return '晚上好'
  return '夜深了'
})
/** 到期“YYYY-MM-DD”（参考站文案形态）与时刻“HH:mm” */
const expiryDateDash = computed(() => {
  const d = activeSub.value?.end_date
  return d ? d.slice(0, 10) : ''
})
const expiryTimeText = computed(() => {
  const m = activeSub.value?.end_date?.match(/T(\d{2}):(\d{2})/)
  return m ? `${m[1]}:${m[2]}` : ''
})
/** 每月到期日：取订阅到期日的当月日（参考站“每月到期日 18 日”） */
const resetDayText = computed(() => {
  const d = activeSub.value?.end_date
  return d ? String(Number(d.slice(8, 10))) : ''
})
/** 子账号（/api/user/sub-accounts：limit/used；失败留 null） */
const subAccounts = ref<SubAccountManagement | null>(null)
async function loadSubAccounts() {
  try {
    subAccounts.value = await subAccountsApi.get()
  } catch { /* 子账号接口失败：大卡子账号项显示 — */ }
}
/** 邀请返利累计（inviteApi.myCode：rebate_totals.credited，美元字符串） */
const inviteRebate = ref<string | null>(null)
async function loadInviteRebate() {
  try {
    const info = await inviteApi.myCode()
    inviteRebate.value = info?.rebate_totals?.credited ?? null
  } catch { /* 邀请接口失败：小卡金额显示 — */ }
}
/** 最近观看（embyApi.getResume：取第一条，与片库首页同一只读口） */
const recentItem = ref<PortalResumeItem | null>(null)
async function loadRecentWatch() {
  try {
    const res = await embyApi.getResume(1)
    recentItem.value = res?.items?.[0] ?? null
  } catch { /* 最近观看失败：显示空态 */ }
}
/** 大卡右侧三项统计：剩余流量 / 设备 / 子账号（全部真实数据） */
const heroTrafficValue = computed(() => `剩余 ${trafficRemainGb.value}`)
const heroTrafficSub = computed(() => {
  const kind = (subAccounts.value?.limit ?? 0) > 0 ? '团队流量' : '月流量'
  return `${kind} ${trafficQuotaText.value}（${trafficResetText.value}重置）`
})
const heroDeviceText = computed(() => {
  const d = devicesData.value
  if (!d) return '—'
  return d.limit > 0 ? `${d.active_count} / ${d.limit} 台` : `${d.active_count} 台`
})
const heroSubAccountText = computed(() => {
  const s = subAccounts.value
  if (!s) return '—'
  return s.limit > 0 ? `${s.used}/${s.limit} 个` : '—'
})
/** 四张小卡数值 */
const walletCardValue = computed(() => (walletInfo.value ? `$${walletInfo.value.balance}` : '—'))
const inviteCardValue = computed(() => (inviteRebate.value == null ? '—' : `$${inviteRebate.value}`))
/** 最近观看卡：标题 / 副文（年份 · S/E · 集名）/ 进度 / 剩余时长 */
const recentTitle = computed(() => {
  const m = recentItem.value
  return m ? (m.series_name || m.name) : ''
})
const recentSub = computed(() => {
  const m = recentItem.value
  if (!m) return ''
  const parts: string[] = []
  if (m.year) parts.push(String(m.year))
  if (m.type === 'series' && m.season_number != null && m.episode_number != null) {
    parts.push(`S${m.season_number} E${m.episode_number}`)
  }
  if (m.episode_name) parts.push(m.episode_name)
  return parts.join(' · ')
})
const recentProgress = computed(() => {
  const p = recentItem.value?.progress
  return typeof p === 'number' ? Math.min(99, Math.max(0, Math.round(p))) : 0
})
const recentImage = computed(() => {
  const m = recentItem.value
  return m?.poster_url ? imageAuthUrl(m.poster_url, 640) : ''
})
/** 剩余时长“X小时Y分”（参考站“剩余 1小时32分”形态） */
const recentRemaining = computed(() => {
  const m = recentItem.value
  if (!m?.duration_ticks || !m.position_ticks) return ''
  const s = Math.max(0, Math.floor(ticksToSeconds(m.duration_ticks - m.position_ticks)))
  const h = Math.floor(s / 3600)
  const min = Math.floor((s % 3600) / 60)
  if (h > 0) return `${h}小时${min}分`
  if (min > 0) return `${min}分`
  return `${s}秒`
})

// ── 自动续费开关（后端 backend/auto_renew.py 引擎真扣款） ──
const autoRenewBusy = ref(false)
async function toggleAutoRenew() {
  const sub = activeSub.value
  if (!sub || autoRenewBusy.value) return
  autoRenewBusy.value = true
  const next = !sub.auto_renew
  try {
    const res = await subscriptionApi.setAutoRenew(sub.id, next)
    sub.auto_renew = res.auto_renew
    toast.success(res.auto_renew ? '自动续费已开启' : '自动续费已关闭')
  } catch {
    toast.error('设置失败，请稍后再试')
  } finally {
    autoRenewBusy.value = false
  }
}

// ── 设备段（deviceApi.mine：用户侧设备接口） ──
const devicesData = ref<MyDevicesResponse | null>(null)
/** 概览只预览最近 3 台（接口已按最后活跃倒序）；全量在账号设置页管理 */
const previewDevices = computed(() => (devicesData.value?.devices ?? []).slice(0, 3))
/**
 * 设备计数口径（2026-11-15 核查）：分子用后端 active_count（有效设备数：
 * 未禁用且近 ACTIVE_DEVICE_DAYS=30 天内活跃，与后端 remaining=limit-
 * active_count 及设置页 DevicesEntry 同口径），不用 count（历史登记
 * 总数，含过期/闲置记录，曾显示「15 / 3 台」读不通）；分母 limit 为
 * 套餐/配置上限，0 表示不限、只显台数。
 */
const deviceCountText = computed(() => {
  const d = devicesData.value
  if (!d) return ''
  return d.limit > 0
    ? `${d.active_count} / ${d.limit} 台 · 管理`
    : `${d.active_count} 台 · 管理`
})
function devicePlatform(d: MyDevice): string | null {
  // 2026-11-18 自查 O-3：后端 device_dto 只下发 name（Emby Device 头，
  // 如 iPhone 16 / Chrome）与 client（Emby Client 头，如 Safari /
  // Chrome），没有平台/OS 字段、也没有 UA 串；平台只能从 name+client
  // 文本关键字推断。推断不出（如桌面 Chrome 的 name/client 都是
  // "Chrome"，不含任何 OS 信息）时回落设备名，不编造平台。
  const tag = `${d.name ?? ''} ${d.client ?? ''}`.toLowerCase()
  if (/tv|television|tvos/.test(tag)) return null
  if (/iphone|ipad|ios/.test(tag)) return 'iOS'
  if (/mac|macos/.test(tag)) return 'macOS'
  if (/android/.test(tag)) return 'Android'
  if (/windows|win32|win64/.test(tag)) return 'Windows'
  if (/linux/.test(tag)) return 'Linux'
  return null
}
function deviceIcon(d: MyDevice): LucideIcon {
  const platform = devicePlatform(d)
  if (platform === 'iOS' || platform === 'macOS') return Apple
  if (platform === 'Android') return Smartphone
  if (platform === 'Windows' || platform === 'Linux') return Monitor
  const tag = `${d.client ?? ''} ${d.name ?? ''}`.toLowerCase()
  if (/tv|television/.test(tag)) return Tv
  if (/android|phone|mobile|infuse/.test(tag)) return Smartphone
  return Monitor
}
function deviceLabel(d: MyDevice): string {
  // 照友站「平台 / 客户端」形态（如 iOS / Safari）：平台能推断出就用
  // 平台，推断不出回落设备名；name 与 client 都有且不同才拼，数据取
  // 现有字段、不新造口径
  const platform = devicePlatform(d)
  const first = platform ?? d.name
  const parts = [first, d.client].filter(
    (v, i, a): v is string => !!v && a.indexOf(v) === i,
  )
  return parts.length ? parts.join(' / ') : '未知设备'
}
/** 最后活跃相对时间：刚刚/N 分钟前/N 小时前/N 天前，30 天以上显示日期 */
function relTime(iso: string | null): string {
  if (!iso) return ''
  const t = new Date(iso)
  const diff = Date.now() - t.getTime()
  if (Number.isNaN(diff) || diff < 60_000) return '刚刚'
  if (diff < 3_600_000) return `${Math.floor(diff / 60_000)} 分钟前`
  if (diff < 86_400_000) return `${Math.floor(diff / 3_600_000)} 小时前`
  if (diff < 30 * 86_400_000) return `${Math.floor(diff / 86_400_000)} 天前`
  const y = t.getFullYear()
  const m = `${t.getMonth() + 1}`.padStart(2, '0')
  const d = `${t.getDate()}`.padStart(2, '0')
  return y === new Date().getFullYear() ? `${m}-${d}` : `${y}-${m}-${d}`
}
async function loadDevices() {
  try {
    const res = await deviceApi.mine()
    if (res && Array.isArray(res.devices) && res.devices.length) devicesData.value = res
  } catch { /* 设备接口失败整段不渲染，不假造设备行 */ }
}


// ── 我的服务 ──
const linesSheetOpen = ref(false)
const danmuSheetOpen = ref(false)

// ── 总览数据 ──
async function loadOverview() {
  // 订阅走单一数据源 store（落定前模板不渲染内容）
  void subStore.ensureLoaded()
  try {
    accountCard.value = await embyApi.getAccountCard()
  } catch { /* 账号卡失败不阻断页面 */ }
  try {
    // 与活动中心 / 入口胶囊共享同一份 promo 态（同一次请求，不重复打接口）
    await eventsPromo.load()
    const st = resolvePromo(eventsPromo.promo.value, Date.now())
    promoReturnDays.value = st.active ? st.returnDays : 0
  } catch { /* 活动态拉不到不显示活动文案 */ }
}

/** 概览常驻 KeepAlive（App.vue include）：切回本页不重建、onMounted 不再跑。
 *  #6 在 onActivated 里静默重拉实时数据（余额 / 流量 / 设备 / 子账号 / 返利 /
 *  最近观看，另同步订阅当前态）；短 TTL 4 秒防抖，避免切 tab 来回打爆接口。 */
const ACTIVATE_REFRESH_TTL_MS = 4000
let lastLoadedAt = 0

onMounted(() => {
  void initCommunityLinks()
  void loadOverview()
  void loadTraffic()
  void loadDevices()
  void loadWallet()
  void loadSubAccounts()
  void loadInviteRebate()
  void loadRecentWatch()
  lastLoadedAt = Date.now()
})

onActivated(() => {
  if (Date.now() - lastLoadedAt < ACTIVATE_REFRESH_TTL_MS) return
  lastLoadedAt = Date.now()
  void subStore.refresh()
  void loadTraffic()
  void loadDevices()
  void loadWallet()
  void loadSubAccounts()
  void loadInviteRebate()
  void loadRecentWatch()
})
</script>

<style scoped>
/* 概览：跟随用户外观的平面结构。本地主题变量：缺省深色，
   html[data-theme='light'] 时整套换浅（与 useTheme 的 data-theme 口径一致）。
   另给 StatusAlertBar 备齐它依赖的纸色变量（原由布局 .v4-scope 提供）。 */
.ov-page {
  --line: rgba(255, 255, 255, 0.1);
  --paper-card: #17181c;
  --paper-danger-soft: rgba(220, 38, 38, 0.14);
  --red: #f87171;
  --paper-warning-soft: rgba(217, 119, 6, 0.16);
  --paper-warning: #fbbf24;
  --paper-r-lg: 16px;
  min-height: 100dvh;
  background: #050505;
  color: #ffffff;
  font-family: var(--ax-font-sans);
  -webkit-font-smoothing: antialiased;
}
.ov-inner {
  max-width: 760px;
  margin: 0 auto;
  /* 顶部安全区已由统一顶栏（App.vue AxTopBar）垫付，这里只留常规间距 */
  padding: 14px 20px 150px;
  box-sizing: border-box;
}
/* 跨年活动入口胶囊（EventsEntryCapsule）：只占自己那行，活动未开启时根节点不渲染、不留白 */
.ov-inner > .ov-ev-entry {
  display: inline-flex;
  margin: 0 0 14px;
}
@media (max-width: 768px) {
  .ov-inner > .ov-ev-entry {
    margin-bottom: 12px;
  }
}
/* 已到期提醒横幅（2026-12-21，照友站概览）：暖琥珀玻璃卡＋通栏彩虹描边胶囊 */
.ov-expired {
  display: flex;
  flex-direction: column;
  gap: 14px;
  margin-bottom: 16px;
  padding: 18px 14px 14px;
  border-radius: 26px;
  border: 1px solid rgba(232, 190, 120, 0.16);
  background:
    radial-gradient(120% 140% at 0% 0%, rgba(224, 168, 82, 0.22) 0%, rgba(224, 168, 82, 0) 58%),
    linear-gradient(150deg, rgba(52, 44, 32, 0.92) 0%, rgba(30, 28, 24, 0.92) 55%, rgba(24, 24, 26, 0.94) 100%);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.08), var(--ax-shadow-soft);
  backdrop-filter: blur(18px) saturate(140%);
  -webkit-backdrop-filter: blur(18px) saturate(140%);
}
.ov-expired__title {
  margin: 0 4px;
  font-size: 19px;
  font-weight: var(--ax-fw-bold);
  line-height: 1.3;
  letter-spacing: 0.01em;
  color: #e9c386;
}
.ov-expired__btn {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  height: 46px;
  min-height: 46px;
  border-radius: 999px;
  border: 1.5px solid transparent;
  background: linear-gradient(rgba(46, 40, 30, 0.72), rgba(30, 28, 24, 0.72));
  color: #ffffff;
  font-size: 16px;
  font-weight: var(--ax-fw-bold);
  text-decoration: none;
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.12), 0 8px 24px rgba(0, 0, 0, 0.28);
  backdrop-filter: blur(12px);
  -webkit-backdrop-filter: blur(12px);
}
/* 彩虹渐变描边（沿用主钮的 mask 环切口径，环宽走 1.5px 令牌） */
.ov-expired__btn::before {
  content: '';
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
.ov-expired__btn:active { opacity: 0.82; }
@media (min-width: 769px) {
  .ov-expired {
    gap: 16px;
    padding: 22px 20px 18px;
    border-radius: 28px;
  }
  .ov-expired__title {
    margin: 0 6px;
    font-size: 22px;
  }
  .ov-expired__btn {
    height: 48px;
    min-height: 48px;
  }
}
.ov-hero {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 8px 36px;
  align-items: start;
}
/* 手机端卡片区外扩（2026-11-18 parent 按双站对照录屏逐帧复测修正）：友站概览页
   会员卡左右边距各约 3.9% 屏宽（390 宽下约 15px/侧）、卡宽约 92.2%（约 360px）、
   卡高约 228px、宽高比 1.586。此前外扩 7px/侧时有效边距仅 13px、卡 364×229.5，
   整列比友站宽约 2%；外扩改 5px/侧后有效边距 15px、卡 360×227，落回友站口径。
   卡＋有效期行＋流量区同在 hero 内，左右缘仍对齐；其余分组与平板/桌面布局不动。 */
@media (max-width: 768px) {
  .ov-hero { margin: 0 -5px; }
}
.ov-hero__card,
.ov-hero__meter { min-width: 0; }
@media (min-width: 1100px) {
  .ov-inner { max-width: 1040px; }
  .ov-hero { grid-template-columns: minmax(0, 1.08fr) minmax(260px, 0.92fr); }
  .ov-hero__meter .ov-quota { padding-top: 4px; }
}


/* 卡下信息行 */
.ov-expiry {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 16px 2px 0;
  font-size: 14px;
  color: rgba(255, 255, 255, 0.62);
  flex-wrap: wrap;
}
.ov-expiry__renew {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  margin-left: auto;
}

/* 大数字区 */
.ov-quota {
  padding-top: 34px;
}
.ov-quota__label {
  margin: 0;
  /* 2026-11-15 对照友站「本月剩余流量」标签收小：19px → 16px */
  font-size: 16px;
  font-weight: var(--ax-fw-medium);
  color: #ffffff;
}
.ov-quota__big {
  margin: 10px 0 0;
  /* 实测大数字 56–60px/800 */
  font-size: 58px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.02em;
  line-height: 1.02;
  color: #ffffff;
  font-variant-numeric: tabular-nums;
}
.ov-quota__big--empty {
  font-size: 44px;
}
.ov-quota__unit {
  margin-left: 10px;
  /* 实测单位字约 24px（原站为 GB，本站单位为「天」，只对齐字号档） */
  font-size: 24px;
  font-weight: var(--ax-fw-extrabold);
  color: rgba(255, 255, 255, 0.62);
}
.ov-quota__remain {
  margin: 14px 0 0;
  font-size: 20px;
  font-weight: var(--ax-fw-bold);
  color: #ffffff;
}
.ov-bar {
  margin-top: 14px;
  /* 实测进度条高 6 */
  height: 6px;
  border-radius: 999px;
  background: rgba(255, 255, 255, 0.14);
  overflow: hidden;
}
/* 流畅度（2027-01-01）：同 PlayStatusBar，scaleX 合成层动画替代 width 布局动画 */
.ov-bar__fill {
  width: 100%;
  height: 100%;
  border-radius: 999px;
  background: #ffffff;
  transform-origin: left center;
  transition: transform 0.4s ease;
}
.ov-quota__meta {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-top: 12px;
  font-size: 15px;
  color: rgba(255, 255, 255, 0.42);
}
.ov-quota__meta-line {
  margin: 12px 0 0;
  font-size: 15px;
  color: rgba(255, 255, 255, 0.42);
}

/* 双按钮 */
.ov-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  padding-top: 26px;
}
.ov-actions--traffic {
  padding-top: 16px;
}
/* 购买流量钮按压反馈（app 口径：点下去要有明确反馈态） */
.ov-actions--traffic .ov-btn:active {
  transform: scale(var(--ax-press-scale));
  opacity: 0.85;
}
.ov-actions--traffic .ov-btn {
  transition: transform var(--ax-press-dur) var(--ax-ease-spring), opacity 0.12s ease;
}
@media (prefers-reduced-motion: reduce) {
  .ov-actions--traffic .ov-btn { transition: none; }
}
.ov-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  /* 2026-11-18 自查 O-2：友站 f0001 原帧逐行实测两钮高 57–58 帧px，
     ÷1.3846（390pt 机 3x 帧）≈ 42 CSS px（旧实测值，已推翻）；
     2026-12-08 23:48 两路交叉验证（手机逐像素定位＋桌面浏览器像素
     扫描）：友站钮高 46.0/47px，移动端本处已改为 46px；基规则 42px
     只保留给桌面端其他 .ov-btn 用处（问候头/订阅卡等），与移动端无关。
     本处 height 与 min-height 同值——mobile.css 全局
     button/a{min-height:44px} 会把 43px 的钮顶成 44px，只改 height
     不中和 min-height 无效 */
  height: 42px;
  min-height: 42px;
  padding: 0 24px;
  border-radius: 21px;
  background: #17181c;
  border: 1px solid rgba(255, 255, 255, 0.1);
  color: #ffffff;
  font-size: 14.5px;
  font-weight: var(--ax-fw-semibold);
  text-decoration: none;
  box-shadow: var(--ax-shadow-soft);
}
/* 主钮：深色面＝深色毛玻璃底＋彩虹渐变边框＋玻璃栈（内高光＋柔影＋backdrop，2026-11-13 补齐玻璃）；
   浅色面＝淡彩粉彩底＋彩虹边框（见浅色覆盖） */
.ov-btn--primary {
  position: relative;
  border: 1.5px solid transparent;
  background: linear-gradient(var(--ax-glass-btn-d), var(--ax-glass-btn-d));
  color: #ffffff;
  box-shadow: var(--ax-shadow-sheet);
  backdrop-filter: var(--ax-glass-filter);
  -webkit-backdrop-filter: var(--ax-glass-filter);
}
/* 彩虹环切（texture-tokens-3）：彩虹只走 1.5px 细环（::before mask 环切），
   钮面只留玻璃层；两处浅色覆盖只换面背景，环由本处继承。 */
.ov-btn--primary::before {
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
.ov-btn:active {
  opacity: 0.8;
}

/* ── 桌面端概览新布局（2026-12-08 批 B 第 9 项）──
   .ov-desk 默认不显示（移动端与参考一致）；≥769px 显示，桌面端
   .ov-hero 隐藏（会员卡＋流量＋双按钮由新布局承接）。 */
.ov-desk { display: none; }
@media (min-width: 769px) {
  .ov-desk { display: block; }
  .ov-hero { display: none; }
}

/* 问候头：H1 约 36px＋副标题，右侧两按钮 */
.ov-greet {
  display: flex;
  align-items: flex-end;
  justify-content: space-between;
  gap: 16px;
  margin: 10px 0 20px;
}
.ov-greet__title {
  margin: 0;
  font-size: 36px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.02em;
  line-height: 1.15;
}
.ov-greet__sub {
  margin: 8px 0 0;
  font-size: 15px;
  color: rgba(255, 255, 255, 0.62);
}
html[data-theme='light'] .ov-greet__sub { color: #55575c; }
.ov-greet__actions {
  display: flex;
  gap: 10px;
  flex: none;
  padding-bottom: 2px;
}
.ov-greet__actions .ov-btn { flex: none; }
/* 次级钮：透明底＋细边（本页新增，供问候头与“我的订阅”卡用） */
.ov-btn--ghost {
  background: transparent;
  border-color: var(--line);
  color: inherit;
  box-shadow: none;
}
/* 深卡上的白钮（本页新增，供深渐变会员大卡用；面板恒深色，两主题同色） */
.ov-btn--light {
  background: #ffffff;
  border-color: transparent;
  color: #111111;
  box-shadow: var(--ax-shadow-soft);
}

/* 深渐变会员大卡：约 280 高、内容区满宽（壳内上限约 1000px，
   参考约 1280×280 受壳宽所限达不到，见回传）；左套餐区＋右三项统计 */
.ov-plan {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 32px;
  min-height: 280px;
  padding: 36px 40px;
  border-radius: 24px;
  background: linear-gradient(120deg, #14161f 0%, #232742 55%, #37305a 100%);
  color: #ffffff;
  box-shadow: var(--ax-shadow-soft);
}
.ov-plan__left { min-width: 0; }
.ov-plan__name {
  margin: 0;
  font-size: 28px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.01em;
  line-height: 1.2;
}
.ov-plan__badge {
  display: inline-block;
  margin-left: 10px;
  padding: 3px 10px;
  border-radius: 999px;
  background: rgba(255, 255, 255, 0.16);
  border: 1px solid rgba(255, 255, 255, 0.28);
  font-size: 12px;
  font-weight: var(--ax-fw-semibold);
  vertical-align: middle;
}
.ov-plan__badge--expired {
  background: rgba(240, 196, 110, 0.22);
  border-color: rgba(240, 196, 110, 0.28);
  color: #f0cd8a;
}
.ov-plan__line.ov-plan__line--expired { color: #e9c386; }
.ov-plan__line {
  margin: 10px 0 0;
  font-size: 15px;
  color: rgba(255, 255, 255, 0.72);
}
.ov-plan__actions {
  display: flex;
  align-items: center;
  gap: 18px;
  margin-top: 22px;
}
.ov-plan__actions .ov-btn { flex: none; }
.ov-plan__renew {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  font-size: 14px;
  color: rgba(255, 255, 255, 0.72);
}
/* 深卡上的开关在浅色主题下仍走深色面配色（面板恒深色） */
html[data-theme='light'] .ov-plan .ov-switch { background: rgba(255, 255, 255, 0.18); }
html[data-theme='light'] .ov-plan .ov-switch--on { background: #e8e8ec; }
.ov-plan__stats {
  display: flex;
  gap: 40px;
  flex: none;
  align-items: center;
}
.ov-plan__stat { display: flex; flex-direction: column; gap: 6px; }
.ov-plan__stat-value {
  font-size: 28px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.01em;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.ov-plan__stat-sub {
  font-size: 13px;
  color: rgba(255, 255, 255, 0.62);
  white-space: nowrap;
}

/* 黄色提醒条（参考站固定文案，见模板注释） */
.ov-alert {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  margin-top: 16px;
  padding: 14px 20px;
  border-radius: 14px;
  background: #fef3c7;
  color: #92400e;
  font-size: 15px;
  font-weight: var(--ax-fw-medium);
}
.ov-alert__btn {
  flex: none;
  padding: 8px 16px;
  border-radius: 999px;
  border: none;
  background: #f59e0b;
  color: #ffffff;
  font-family: inherit;
  font-size: 14px;
  font-weight: var(--ax-fw-semibold);
  cursor: pointer;
}
.ov-alert__btn:active { opacity: 0.85; }

/* 四张小白卡：约 150 高，四列均分 */
.ov-cards {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 16px;
  margin-top: 16px;
}
.ov-card {
  display: flex;
  flex-direction: column;
  gap: 8px;
  min-height: 150px;
  padding: 20px;
  border-radius: 16px;
  background: var(--paper-card);
  border: 1px solid var(--line);
  color: inherit;
  text-decoration: none;
  box-shadow: var(--ax-shadow-soft);
}
.ov-card__title { font-size: 14px; color: rgba(255, 255, 255, 0.62); }
html[data-theme='light'] .ov-card__title { color: #55575c; }
.ov-card__value {
  font-size: 24px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.01em;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ov-card__link {
  margin-top: auto;
  font-size: 13.5px;
  color: rgba(255, 255, 255, 0.62);
}
html[data-theme='light'] .ov-card__link { color: #55575c; }

/* 两栏：“我的订阅”与“最近观看” */
.ov-panels {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 16px;
  margin-top: 16px;
}
.ov-panel {
  padding: 20px;
  border-radius: 16px;
  background: var(--paper-card);
  border: 1px solid var(--line);
  box-shadow: var(--ax-shadow-soft);
}
.ov-panel__title {
  margin: 0 0 14px;
  font-size: 18px;
  font-weight: var(--ax-fw-bold);
}
.ov-panel__plan {
  margin: 0;
  font-size: 20px;
  font-weight: var(--ax-fw-extrabold);
}
.ov-panel__line {
  margin: 8px 0 0;
  font-size: 14px;
  color: rgba(255, 255, 255, 0.62);
}
html[data-theme='light'] .ov-panel__line { color: #55575c; }
.ov-panel__btn { margin-top: 18px; }
/* 最近观看卡：16:9 缩略图＋标题/副文＋进度条＋“X% / 剩余 …” */
.ov-recent {
  display: flex;
  gap: 14px;
  color: inherit;
  text-decoration: none;
}
.ov-recent__thumb {
  flex: none;
  width: 160px;
  aspect-ratio: 16 / 9;
  border-radius: 10px;
  overflow: hidden;
  background: rgba(255, 255, 255, 0.08);
}
.ov-recent__thumb img {
  width: 100%;
  height: 100%;
  object-fit: cover;
  display: block;
}
.ov-recent__main {
  display: flex;
  flex-direction: column;
  min-width: 0;
  flex: 1;
  gap: 6px;
}
.ov-recent__name {
  font-size: 16px;
  font-weight: var(--ax-fw-bold);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ov-recent__sub {
  font-size: 13px;
  color: rgba(255, 255, 255, 0.62);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
html[data-theme='light'] .ov-recent__sub { color: #55575c; }
.ov-recent__bar {
  height: 6px;
  border-radius: 999px;
  background: rgba(255, 255, 255, 0.14);
  overflow: hidden;
}
html[data-theme='light'] .ov-recent__bar { background: #e8e8ea; }
.ov-recent__bar i {
  display: block;
  height: 100%;
  border-radius: 999px;
  background: #ffffff;
}
html[data-theme='light'] .ov-recent__bar i { background: #111111; }
.ov-recent__meta {
  display: flex;
  justify-content: space-between;
  gap: 12px;
  font-size: 13px;
  color: rgba(255, 255, 255, 0.62);
}
html[data-theme='light'] .ov-recent__meta { color: #55575c; }
.ov-recent__empty {
  margin: 0;
  font-size: 14px;
  color: rgba(255, 255, 255, 0.62);
}
html[data-theme='light'] .ov-recent__empty { color: #55575c; }

/* 移动端对照（2026-12-08 批 B Check）：流量大数字 58px → 约 64px；
   双胶囊按钮高 42px → 40px；
   2026-12-08 13:35 手机浏览器实测（393px 视口，误差 ±2.5–4px）修正：
   按钮组左对齐（本站居中边距 75、友站左缘 16）、单钮宽 100px
   （本站 114/116.5、友站 100）、间距 30px（本站 12、友站 30）。
   左缘：flex-start 落在 hero 内容缘 15px（内边距 20 − 外扩 5），
   与友站 16px 差 1px，在误差内；组右缘 15+100+30+100=245，
   2026-12-08 20:00 用户真机截图：两钮文字折成两行（续费订/阅、购买流/量）。
   根因：基规则 padding 0 24px + font-size 14.5px，四字 58px > 内容宽
   100−48−3=49px，且未设 nowrap。友站同款 100px 钮单行：用户 13:06
   截图逐像素量得字进 41–44 截图 px（÷3 ≈ 14px 字号）、墨宽 54–55px，
   内边距推导约 20px/侧。本处取字号 14px（与友站一致）＋内边距 0 18px
   （56+36+3=95≤100，留 5px 余量）＋white-space: nowrap 兜底。
   2026-12-08 23:48 用户真机截图两路交叉验证（手机逐像素定位＋桌面
   浏览器像素扫描）推翻旧数：友站两钮各约 107.7×46.0、间距约 8.3
   （桌面佐证 106×47/108×47、间距 9、字墨高 14）；本站当时各约
   100×41.7、间距约 29.5。本处改为宽 107px、高 46px、间距 9px、
   圆角 23px（＝高/2，胶囊形）；字号 14px、内边距 0 18px、nowrap、
   左对齐不动；续费钮彩虹边＋浅彩底、购买钮白底＋1px 灰边均由既有
   .ov-btn--primary/.ov-btn 浅色覆盖承接，不另加规则。 */
@media (max-width: 768px) {
  .ov-quota__big { font-size: 64px; }
  .ov-actions { justify-content: flex-start; gap: 9px; }
  .ov-actions .ov-btn { flex: none; width: 107px; height: 46px; min-height: 46px; font-size: 14px; padding: 0 18px; border-radius: 23px; white-space: nowrap; }
}

/* 平面段：标题 26/700＋发丝线 */
.ov-sec {
  margin-top: 42px;
}
.ov-sec__head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 12px;
  padding-bottom: 10px;
  border-bottom: 1px solid #26262a;
}
.ov-sec__title {
  margin: 0;
  font-family: var(--ax-font-sans);
  /* 2026-11-15 对照友站帧（设备/常用标题）收小一个量级：26px → 20px */
  font-size: 20px;
  font-weight: var(--ax-fw-bold);
  letter-spacing: -0.01em;
  color: #ffffff;
}
.ov-sec__more {
  font-size: 14px;
  color: rgba(255, 255, 255, 0.62);
  text-decoration: none;
  white-space: nowrap;
}
.ov-row__chev {
  flex: 0 0 auto;
  color: rgba(255, 255, 255, 0.42);
  transition: transform 0.2s ease;
}
.ov-row__chev--open {
  transform: rotate(90deg);
}

/* Emby 段图标两行 */
.ov-irow {
  width: 100%;
  /* 2026-11-15 行高对照友站收小：63px → 56px */
  min-height: 56px;
  display: flex;
  align-items: center;
  gap: 14px;
  padding: 7px 2px;
  border: none;
  border-bottom: 1px solid #26262a;
  background: transparent;
  color: #ffffff;
  font-family: inherit;
  text-align: left;
  text-decoration: none;
  cursor: pointer;
  box-sizing: border-box;
}
.ov-irow:active {
  opacity: 0.72;
}
.ov-irow__icon {
  flex: 0 0 auto;
  color: #ffffff;
}
.ov-irow__main {
  flex: 1 1 auto;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.ov-irow__name {
  /* 2026-11-15 对照友站行标题收小：16px → 15px（副标题 13px 不动） */
  font-size: 15px;
  font-weight: var(--ax-fw-semibold);
  color: #ffffff;
}
.ov-irow__sub {
  font-size: 13px;
  color: rgba(255, 255, 255, 0.42);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

/* 设备行 */
.ov-drow {
  display: flex;
  align-items: center;
  gap: 14px;
  /* 2026-11-15 行高对照友站收小：52px → 48px */
  min-height: 48px;
  box-sizing: border-box;
  padding: 10px 2px;
  border-bottom: 1px solid #26262a;
}
.ov-drow__icon {
  flex: 0 0 auto;
  color: #ffffff;
}
.ov-drow__name {
  flex: 1 1 auto;
  min-width: 0;
  font-size: 15px;
  font-weight: var(--ax-fw-semibold);
  color: #ffffff;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.ov-drow__status {
  flex: 0 0 auto;
  /* 2026-11-15 右侧状态文字对照友站收小：15px → 13.5px */
  font-size: 13.5px;
  color: rgba(255, 255, 255, 0.42);
}
.ov-drow__status--on {
  color: #4ade80;
  font-weight: var(--ax-fw-medium);
}

/* 纯文字行（常用及其余归段） */
.ov-trow {
  width: 100%;
  min-height: 48px;
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 8px 2px;
  border: none;
  border-bottom: 1px solid #26262a;
  background: transparent;
  color: #ffffff;
  font-family: inherit;
  text-align: left;
  text-decoration: none;
  cursor: pointer;
  box-sizing: border-box;
}
.ov-trow:active {
  opacity: 0.72;
}
.ov-trow__name {
  flex: 1 1 auto;
  font-size: 15px;
  font-weight: var(--ax-fw-medium);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.ov-trow__value {
  flex: 0 1 auto;
  min-width: 0;
  font-size: 14px;
  color: rgba(255, 255, 255, 0.42);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

/* 流量圆环卡 */
.ov-ring-row {
  display: flex;
  align-items: center;
  gap: 20px;
  margin-top: 6px;
}
.ov-ring {
  position: relative;
  flex: 0 0 auto;
  width: 88px;
  height: 88px;
}
.ov-ring svg { transform: rotate(-90deg); display: block; }
.ov-ring__track {
  fill: none;
  stroke: rgba(255, 255, 255, 0.12);
  stroke-width: 8;
}
.ov-ring__fill {
  fill: none;
  stroke: #ffffff;
  stroke-width: 8;
  stroke-linecap: round;
  transition: stroke-dashoffset 0.6s ease;
}
.ov-ring__center {
  position: absolute;
  inset: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 1px;
}
.ov-ring__center b { font-size: 19px; font-weight: var(--ax-fw-extrabold); color: #ffffff; }
.ov-ring__center span { font-size: 11px; color: rgba(255, 255, 255, 0.5); }
.ov-ring-meta { min-width: 0; }
.ov-ring-meta__big {
  margin: 0;
  font-size: 30px;
  font-weight: var(--ax-fw-extrabold);
  color: #ffffff;
}
.ov-ring-meta__line {
  margin: 4px 0 0;
  font-size: 13px;
  color: rgba(255, 255, 255, 0.5);
}

/* 自动续费行＋开关 */
.ov-renew {
  display: flex;
  align-items: center;
  gap: 14px;
  padding: 16px 2px;
  border-bottom: 1px solid #26262a;
}
.ov-renew__main { flex: 1 1 auto; min-width: 0; }
.ov-renew__title {
  margin: 0;
  font-size: 16px;
  font-weight: var(--ax-fw-medium);
  color: #ffffff;
}
/* 自动续费开关（2026-11-15 照友站 t90 帧收小）：36×22 小胶囊；
   开态轨道深色系（深色面用浅灰白、浅色面近黑，见覆盖区），关态浅灰，
   白圆钮，全程不发绿（旧 50×30 亮绿 #30d158 已废） */
.ov-switch {
  flex: 0 0 auto;
  width: 36px;
  height: 22px;
  /* 中和 mobile.css 全局 button{min-height:44px}：不中和视觉高会被撑到 44
     （旧 30px 开关在真机渲染成 ≈44–49pt 大钮的根因），同 DetailTopPill 惯例 */
  min-height: 22px;
  border-radius: 999px;
  border: none;
  background: rgba(255, 255, 255, 0.18);
  position: relative;
  cursor: pointer;
  transition: background 0.2s ease;
  padding: 0;
}
.ov-switch__knob {
  position: absolute;
  top: 2px;
  left: 2px;
  width: 18px;
  height: 18px;
  border-radius: 50%;
  background: #ffffff;
  box-shadow: var(--ax-shadow-knob);
  transition: transform 0.2s ease;
}
.ov-switch--on { background: #e8e8ec; }
.ov-switch--on .ov-switch__knob { transform: translateX(14px); }
.ov-switch:disabled { opacity: 0.5; cursor: wait; }

/* 账户余额卡 */
.ov-balance {
  margin: 2px 0 4px;
  font-size: 30px;
  font-weight: var(--ax-fw-extrabold);
  color: #ffffff;
}

/* 最近动态行 */
.ov-rrow {
  display: flex;
  align-items: center;
  gap: 12px;
  min-height: 52px;
  padding: 8px 2px;
  border-bottom: 1px solid #26262a;
  box-sizing: border-box;
}
.ov-rrow__main {
  flex: 1 1 auto;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.ov-rrow__name {
  font-size: 15px;
  font-weight: var(--ax-fw-medium);
  color: #ffffff;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.ov-rrow__time { font-size: 12.5px; color: rgba(255, 255, 255, 0.42); }
.ov-rrow__amount {
  flex: 0 0 auto;
  font-size: 15px;
  font-weight: var(--ax-fw-medium);
  color: #ffffff;
}

/* 邀请横幅 */
.ov-invite {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-top: 26px;
  padding: 18px;
  border-radius: 20px;
  text-decoration: none;
  color: #ffffff;
  background:
    linear-gradient(rgba(20, 20, 24, 0.55), rgba(20, 20, 24, 0.55)) padding-box,
    var(--ax-rainbow) border-box;
  border: 1.5px solid transparent;
  box-sizing: border-box;
}
.ov-invite:active { opacity: 0.85; }
.ov-invite__main {
  flex: 1 1 auto;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 3px;
}
.ov-invite__title { font-size: 16px; font-weight: var(--ax-fw-bold); }
.ov-invite__sub { font-size: 13px; color: rgba(255, 255, 255, 0.65); }
/* 浅色覆盖：跟随用户外观（html[data-theme='light']） */
html[data-theme='light'] .ov-page {
  background: #f8f8f8;
  color: #111111;
  --line: #e7e7e7;
  --paper-card: #ffffff;
  --paper-danger-soft: rgba(220, 38, 38, 0.07);
  --red: #dc2626;
  --paper-warning-soft: rgba(217, 119, 6, 0.09);
  --paper-warning: #d97706;
}
html[data-theme='light'] .ov-expiry { color: #55575c; }
html[data-theme='light'] .ov-expired {
  border-color: rgba(196, 145, 60, 0.22);
  background:
    radial-gradient(120% 140% at 0% 0%, rgba(236, 180, 84, 0.26) 0%, rgba(236, 180, 84, 0) 58%),
    linear-gradient(150deg, rgba(255, 246, 230, 0.96) 0%, rgba(252, 240, 220, 0.94) 100%);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.7), var(--ax-shadow-card-l);
}
html[data-theme='light'] .ov-expired__title { color: #9a6520; }
html[data-theme='light'] .ov-expired__btn {
  background: linear-gradient(rgba(255, 255, 255, 0.72), rgba(255, 250, 240, 0.72));
  color: #5c3c10;
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.8), var(--ax-shadow-card-l);
}
html[data-theme='light'] .ov-quota__label { color: #111111; }
html[data-theme='light'] .ov-quota__big { color: #111111; }
html[data-theme='light'] .ov-quota__unit { color: #55575c; }
html[data-theme='light'] .ov-quota__remain { color: #111111; }
html[data-theme='light'] .ov-bar { background: #e8e8ea; }
html[data-theme='light'] .ov-bar__fill { background: #111111; }
html[data-theme='light'] .ov-quota__meta { color: #9a9da3; }
html[data-theme='light'] .ov-quota__meta-line { color: #9a9da3; }
html[data-theme='light'] .ov-btn { background: #ffffff; border-color: #e7e7e7; color: #111111; }
html[data-theme='light'] .ov-btn--primary { background: var(--ax-l-surface); border-color: transparent; color: #111111; box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.65), var(--ax-shadow-card-l); backdrop-filter: var(--ax-glass-filter); -webkit-backdrop-filter: var(--ax-glass-filter); }
html[data-theme='light'] .ov-sec__head { border-bottom-color: #e5e5e7; }
html[data-theme='light'] .ov-sec__title { color: #111111; }
html[data-theme='light'] .ov-sec__more { color: #55575c; }
html[data-theme='light'] .ov-row__chev { color: #9a9da3; }
html[data-theme='light'] .ov-irow { border-bottom-color: #e5e5e7; color: #111111; }
html[data-theme='light'] .ov-irow__icon { color: #111111; }
html[data-theme='light'] .ov-irow__name { color: #111111; }
html[data-theme='light'] .ov-irow__sub { color: #9a9da3; }
html[data-theme='light'] .ov-copy-btn { background: #ffffff; border-color: #e7e7e7; color: #55575c; }
html[data-theme='light'] .ov-drow { border-bottom-color: #e5e5e7; }
html[data-theme='light'] .ov-drow__icon { color: #111111; }
html[data-theme='light'] .ov-drow__name { color: #111111; }
html[data-theme='light'] .ov-drow__status { color: #9a9da3; }
html[data-theme='light'] .ov-drow__status--on { color: #16a34a; }
html[data-theme='light'] .ov-trow { border-bottom-color: #e5e5e7; color: #111111; }
html[data-theme='light'] .ov-trow__value { color: #9a9da3; }
html[data-theme='light'] .ov-ring__track { stroke: #e8e8ea; }
html[data-theme='light'] .ov-ring__fill { stroke: #111111; }
html[data-theme='light'] .ov-ring__center b { color: #111111; }
html[data-theme='light'] .ov-ring__center span { color: #9a9da3; }
html[data-theme='light'] .ov-ring-meta__big { color: #111111; }
html[data-theme='light'] .ov-ring-meta__line { color: #9a9da3; }
html[data-theme='light'] .ov-renew { border-bottom-color: #e5e5e7; }
html[data-theme='light'] .ov-renew__title { color: #111111; }
html[data-theme='light'] .ov-switch { background: rgba(17, 17, 17, 0.16); }
html[data-theme='light'] .ov-switch--on { background: #111111; }
html[data-theme='light'] .ov-balance { color: #111111; }
html[data-theme='light'] .ov-rrow { border-bottom-color: #e5e5e7; }
html[data-theme='light'] .ov-rrow__name { color: #111111; }
html[data-theme='light'] .ov-rrow__time { color: #9a9da3; }
html[data-theme='light'] .ov-rrow__amount { color: #111111; }
html[data-theme='light'] .ov-invite {
  color: #111111;
  background:
    linear-gradient(rgba(255, 255, 255, 0.72), rgba(255, 255, 255, 0.72)) padding-box,
    var(--ax-rainbow) border-box;
}
html[data-theme='light'] .ov-invite__sub { color: #55575c; }

/* 兜底回滚块：守卫已不再把本页钉成 light（V4_PATHS 摘除 /game/account）；
   若主题解析与 data-theme 出现竞态不一致，用户选深色时由 .ov-dark 类回滚为深色 */
html[data-theme='light'] .ov-page.ov-dark .ov-switch { background: rgba(255, 255, 255, 0.18); }
html[data-theme='light'] .ov-page.ov-dark .ov-switch--on { background: #e8e8ec; }
html[data-theme='light'] .ov-page.ov-dark .ov-quota__label { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-quota__big { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-quota__unit { color: rgba(255, 255, 255, 0.62); }
html[data-theme='light'] .ov-page.ov-dark .ov-quota__remain { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-bar { background: rgba(255, 255, 255, 0.14); }
html[data-theme='light'] .ov-page.ov-dark .ov-bar__fill { background: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-quota__meta { color: rgba(255, 255, 255, 0.42); }
html[data-theme='light'] .ov-page.ov-dark .ov-quota__meta-line { color: rgba(255, 255, 255, 0.42); }
html[data-theme='light'] .ov-page.ov-dark .ov-btn { background: #17181c; color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-btn--primary { background: linear-gradient(var(--ax-glass-btn-d), var(--ax-glass-btn-d)); color: #ffffff; box-shadow: var(--ax-shadow-sheet); backdrop-filter: var(--ax-glass-filter); -webkit-backdrop-filter: var(--ax-glass-filter); }
html[data-theme='light'] .ov-page.ov-dark .ov-sec__title { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-sec__more { color: rgba(255, 255, 255, 0.62); }
html[data-theme='light'] .ov-page.ov-dark .ov-row__chev { color: rgba(255, 255, 255, 0.42); }
html[data-theme='light'] .ov-page.ov-dark .ov-irow__icon { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-irow__name { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-irow__sub { color: rgba(255, 255, 255, 0.42); }
html[data-theme='light'] .ov-page.ov-dark .ov-copy-btn { background: #17181c; color: rgba(255, 255, 255, 0.62); }
html[data-theme='light'] .ov-page.ov-dark .ov-drow__icon { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-drow__name { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-drow__status { color: rgba(255, 255, 255, 0.42); }
html[data-theme='light'] .ov-page.ov-dark .ov-drow__status--on { color: #4ade80; }
html[data-theme='light'] .ov-page.ov-dark .ov-trow__value { color: rgba(255, 255, 255, 0.42); }
html[data-theme='light'] .ov-page.ov-dark :deep(.uad-pill) { background: rgba(30, 30, 33, 0.55); border-color: rgba(255, 255, 255, 0.16); box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.12), var(--ax-shadow-float); }
html[data-theme='light'] .ov-page.ov-dark :deep(.uad-tab) { color: rgba(255, 255, 255, 0.55); }
html[data-theme='light'] .ov-page.ov-dark :deep(.uad-tab--on) { background: rgba(255, 255, 255, 0.13); color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-expiry { color: rgba(255, 255, 255, 0.62); }
html[data-theme='light'] .ov-page.ov-dark .ov-expired {
  border-color: rgba(232, 190, 120, 0.16);
  background:
    radial-gradient(120% 140% at 0% 0%, rgba(224, 168, 82, 0.22) 0%, rgba(224, 168, 82, 0) 58%),
    linear-gradient(150deg, rgba(52, 44, 32, 0.92) 0%, rgba(30, 28, 24, 0.92) 55%, rgba(24, 24, 26, 0.94) 100%);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.08), var(--ax-shadow-soft);
}
html[data-theme='light'] .ov-page.ov-dark .ov-expired__title { color: #e9c386; }
html[data-theme='light'] .ov-page.ov-dark .ov-expired__btn {
  background: linear-gradient(rgba(46, 40, 30, 0.72), rgba(30, 28, 24, 0.72));
  color: #ffffff;
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.12), 0 8px 24px rgba(0, 0, 0, 0.28);
}
html[data-theme='light'] .ov-page.ov-dark .ov-irow { border-bottom-color: #26262a; color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-drow { border-bottom-color: #26262a; }
html[data-theme='light'] .ov-page.ov-dark .ov-trow { border-bottom-color: #26262a; color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-ring__track { stroke: rgba(255, 255, 255, 0.12); }
html[data-theme='light'] .ov-page.ov-dark .ov-ring__fill { stroke: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-ring__center b { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-ring-meta__big { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-renew { border-bottom-color: #26262a; }
html[data-theme='light'] .ov-page.ov-dark .ov-renew__title { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-balance { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-rrow { border-bottom-color: #26262a; }
html[data-theme='light'] .ov-page.ov-dark .ov-rrow__name { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-rrow__amount { color: #ffffff; }
html[data-theme='light'] .ov-page.ov-dark .ov-invite { color: #ffffff; }
</style>
