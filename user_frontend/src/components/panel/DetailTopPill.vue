<!-- 详情页移动端右上玻璃胶囊（2026-11-14 用户截图亲点的友站形态）：
     一颗毛玻璃胶囊里并排「外观切换（月牙/太阳）」与「关闭（X）」。
     片库首页（menu 模式）另可经 settings-entry 在胶囊内加一颗同尺寸
     齿轮钮进「媒体库设置」页（学习规格入口），详情页不传、不受影响。
     外观走 StreamShell 注入的主题口径（三态循环，与全站同键
     aetrix-theme，FE-27 已并回主口径）；关闭 = 回上一页（由详情页传入）。
     仅移动端渲染——桌面详情头部没有这颗胶囊（桌面有顶栏承担外观切换）。
     2026-11-15 录屏逐帧核查（f046/f052/f054/f057）修订：
     胶囊实测约 90×38–40 CSS px（此前约 75 宽偏窄），X 带灰色圆片底；
     片库首页（menu 模式）点 X 不再直接退出，而是照友站弹出小菜单：
     用户头（头像字 + 用户名 + 套餐副行）/ 用户中心 / 线路测速 /
     退出登录（红色）。套餐副行走现行 subscriptionApi.getMine 同口径
     （与「我的」页 activeSub 同判定），菜单打开时才拉、不预拉。
     详情页不传 menu，X 保持原关闭行为不变。 -->
<template>
  <div class="dtp-wrap">
    <div class="dtp">
      <button
        v-if="settingsEntry"
        type="button"
        class="dtp__btn"
        aria-label="媒体库设置"
        @click="go('/library/settings')"
      >
        <Settings :size="17" />
      </button>
      <span v-if="settingsEntry" class="dtp__sep" aria-hidden="true"></span>
      <button
        v-if="theme"
        type="button"
        class="dtp__btn"
        aria-label="切换深浅外观"
        @click="theme.cycleTheme()"
      >
        <!-- 微动效线 A：太阳↔月亮平滑形变（当前生效主题），跟随系统档带自动标记点 -->
        <AxThemeIcon :dark="isDark" :size="17" :system="isSystem" />
      </button>
      <span v-if="theme" class="dtp__sep" aria-hidden="true"></span>
      <!-- 分享（友站 f_5s：详情页右上胶囊三钮 [亮度，分享，×]，2026-12-11
           一律学友站；片库首页 menu 模式不加——友站帧是详情页） -->
      <button
        v-if="!menu"
        type="button"
        class="dtp__btn"
        aria-label="分享"
        @click="sharePage"
      >
        <Share :size="17" />
      </button>
      <span v-if="!menu" class="dtp__sep" aria-hidden="true"></span>
      <button
        type="button"
        class="dtp__btn dtp__btn--close"
        :aria-label="menu ? '打开用户菜单' : closeLabel"
        :aria-expanded="menu ? menuOpen : undefined"
        @click="onCloseBtn"
      >
        <X :size="15" />
      </button>
    </div>

    <template v-if="menu && menuOpen">
      <div class="dtp-veil" @click="menuOpen = false"></div>
      <div class="dtp-menu" role="menu" aria-label="用户菜单">
        <div class="dtp-menu__head">
          <span class="dtp-menu__avatar">{{ avatarText }}</span>
          <span class="dtp-menu__who">
            <span class="dtp-menu__name">{{ displayName }}</span>
            <span class="dtp-menu__sub">
              <span class="dtp-menu__dot" aria-hidden="true"></span>{{ subLine }}
            </span>
          </span>
        </div>
        <button type="button" class="dtp-menu__row" role="menuitem" @click="go('/game/account')">
          <LayoutGrid :size="17" aria-hidden="true" />
          <span class="dtp-menu__label">用户中心</span>
          <ChevronRight :size="16" class="dtp-menu__chev" aria-hidden="true" />
        </button>
        <button type="button" class="dtp-menu__row" role="menuitem" @click="go('/game/speedtest')">
          <Gauge :size="17" aria-hidden="true" />
          <span class="dtp-menu__label">线路测速</span>
          <ChevronRight :size="16" class="dtp-menu__chev" aria-hidden="true" />
        </button>
        <button type="button" class="dtp-menu__row" role="menuitem" @click="openJoin">
          <Users :size="17" aria-hidden="true" />
          <span class="dtp-menu__label">加入同看</span>
          <ChevronRight :size="16" class="dtp-menu__chev" aria-hidden="true" />
        </button>
        <button type="button" class="dtp-menu__row dtp-menu__row--danger" role="menuitem" @click="onLogout">
          <LogOut :size="17" aria-hidden="true" />
          <span class="dtp-menu__label">退出登录</span>
        </button>
      </div>
    </template>

    <!-- 加入同看弹层（2026-12-12 批 A）：输 8 位数字邀请码加入房间；
         加入成功跳播放页并带 ?wt= 码，播放页自动入房对齐（现行链路）。
         弹窗实色，不用玻璃。 -->
    <template v-if="joinOpen">
      <div class="dtp-join-veil" @click="closeJoin"></div>
      <div class="dtp-join" role="dialog" aria-modal="true" aria-label="加入同看">
        <div class="dtp-join__head">
          <span class="dtp-join__title">加入同看</span>
          <button type="button" class="dtp-join__x" aria-label="关闭" @click="closeJoin">
            <X :size="16" aria-hidden="true" />
          </button>
        </div>
        <p class="dtp-join__desc">
          用朋友分享的邀请码加入房间，跟随房主一起播放。也可以在播放页点「一起看」创建房间。
        </p>
        <input
          v-model="joinCode"
          class="dtp-join__input"
          type="text"
          inputmode="numeric"
          autocomplete="one-time-code"
          maxlength="8"
          placeholder="8 位数字"
          aria-label="邀请码"
          @input="joinCode = joinCode.replace(/[^0-9]/g, '')"
          @keydown.enter="submitJoin"
        />
        <p v-if="joinError" class="dtp-join__err">{{ joinError }}</p>
        <button
          type="button"
          class="dtp-join__btn"
          :disabled="joinBusy || joinCode.length !== 8"
          @click="submitJoin"
        >
          {{ joinBusy ? '加入中…' : '加入房间' }}
        </button>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, inject, ref, type ComputedRef, type Ref } from 'vue'
import { useRouter } from 'vue-router'
import { ChevronRight, Gauge, LayoutGrid, LogOut, Settings, Share, Users, X } from 'lucide-vue-next'
import AxThemeIcon from '@/components/ax/AxThemeIcon.vue'
import { useWatchTogether } from '@/composables/useWatchTogether'
import { subscriptionApi } from '@/api'
import { useUserStore } from '@/stores/user'
import { pickActiveSubscription } from '@/utils/subscriptionExpired'
import { planDisplayName } from '@/utils/subscriptionDisplay'

const emit = defineEmits<{ close: [] }>()

/** 关闭钮的无障碍文案：详情页是「关闭详情」；片库首页复用本控件时
    语义是「退出媒体库」，由使用方传入。关闭动作本身走 close 事件。
    menu=true 时（片库首页）X 改为弹出用户菜单（友站 f057 形态），
    不再发 close；退出媒体库的去向由菜单内「用户中心」承担。 */
const props = withDefaults(
  defineProps<{
    closeLabel?: string
    menu?: boolean
    /** 媒体库设置入口（齿轮钮，与胶囊内其余钮同尺寸）：仅片库首页传 true */
    settingsEntry?: boolean
  }>(),
  { closeLabel: '关闭详情', menu: false, settingsEntry: false },
)

interface StreamThemeCtx {
  pref: Ref<'system' | 'light' | 'dark'>
  resolved: ComputedRef<'light' | 'dark'>
  cycleTheme: () => void
}

/** StreamShell provide 的片库面外观上下文；不在片库面内使用时为 null，
    此时只保留关闭钮（不假造主题能力） */
const theme = inject<StreamThemeCtx | null>('stream-theme', null)
const isDark = computed(() => theme?.resolved.value === 'dark')
const isSystem = computed(() => theme?.pref.value === 'system')

/** 分享本页：优先系统分享面板，不支持时静默复制链接到剪贴板
    （用户取消分享同样静默，不弹提示、不降级复制） */
async function sharePage(): Promise<void> {
  const url = location.href
  if (navigator.share) {
    try {
      await navigator.share({ title: document.title, url })
    } catch {
      /* 取消/失败均静默 */
    }
    return
  }
  try {
    await navigator.clipboard.writeText(url)
  } catch {
    /* 剪贴板不可用：静默 */
  }
}

/* ---------- 用户菜单（menu 模式，片库首页） ---------- */
const router = useRouter()
const userStore = useUserStore()
const menuOpen = ref(false)
const displayName = computed(() => userStore.user?.username || '用户')
const avatarText = computed(() => displayName.value.charAt(0).toUpperCase())
/** 套餐副行：打开菜单才拉现行订阅口；未拉到前只显用户名、不编造套餐信息 */
const subLine = ref('')
let subLoaded = false

async function loadSubLine() {
  if (subLoaded) return
  subLoaded = true
  try {
    const subs = await subscriptionApi.getMine()
    // #3/#14：生效只看 status === 'active'（最后 24 小时 days_left=0 仍生效），
    // 多条 active 按 end_date 最新取；#7 套餐展示名随线路大类走。
    const active = pickActiveSubscription(subs)
    if (active) {
      const name = planDisplayName(active.plan_name, active.line_category, undefined)
      const days = Number(active.days_left)
      const left = Number.isFinite(days) && days > 0 ? `剩 ${days} 天` : '不足 1 天'
      subLine.value = `${name} · ${left}`
    } else {
      subLine.value = '普通用户'
    }
  } catch {
    subLine.value = '普通用户'
  }
}

function onCloseBtn() {
  if (!props.menu) {
    emit('close')
    return
  }
  menuOpen.value = !menuOpen.value
  if (menuOpen.value) void loadSubLine()
}

function go(path: string) {
  menuOpen.value = false
  void router.push(path)
}

/* ---------- 加入同看（批 A）：先经 WS 校验房间并拿到条目，再跳播放页 ---------- */
const joinOpen = ref(false)
const joinCode = ref('')
const joinBusy = ref(false)
const joinError = ref('')
const wtJoin = useWatchTogether({
  onJoined: (snap) => {
    joinBusy.value = false
    joinOpen.value = false
    // 播放页带 ?wt= 打开会自动入房；本连接随页面跳转断开，服务端按断开清理，
    // 播放页新连接重新加入同一房间（成员名单以播放页连接为准）。
    wtJoin.dispose()
    void router.push(`/play/${snap.item_id}?wt=${snap.code}`)
  },
  onError: (message) => {
    joinBusy.value = false
    joinError.value = message
  },
})
function openJoin() {
  menuOpen.value = false
  joinCode.value = ''
  joinError.value = ''
  joinOpen.value = true
}
function closeJoin() {
  if (joinBusy.value) return
  joinOpen.value = false
}
function submitJoin() {
  if (joinBusy.value || joinCode.value.length !== 8) return
  joinError.value = ''
  joinBusy.value = true
  void wtJoin.joinRoom(joinCode.value)
}

async function onLogout() {
  menuOpen.value = false
  await userStore.logout()
  void router.push('/login')
}
</script>

<style scoped>
.dtp-wrap {
  /* fixed 而非 absolute：2026-12-12 真机实证——absolute 时页面一滚
     胶囊就滚出屏幕，片库长列表里右上角等于没有胶囊（#336 fixture
     假内容短、不滚动，漏检）。浮动胶囊须常驻右上角，滚动不走。
     z 30：压过各页粘性头（≤20），低于页内菜单/遮罩（40+）与底坞（65）。 */
  position: fixed;
  top: calc(env(safe-area-inset-top, 0px) + 20px);
  right: max(16px, env(safe-area-inset-right, 0px));
  z-index: 30;
  display: none;
}
.dtp {
  display: flex;
  align-items: center;
  gap: 4px;
  /* 录屏实测胶囊约 90×38–40：内距与钮尺寸按此配平（32 外观钮 + 28 X 圆片） */
  padding: 3px 9px;
  border-radius: 999px;
  border: 1px solid var(--ax-s-pill-border);
  background: var(--ax-s-pill-bg);
  color: var(--ax-s-text);
  box-shadow:
    inset 0 1px 0 rgba(255, 255, 255, 0.18),
    var(--ax-s-shadow-pill);
  backdrop-filter: var(--ax-glass-filter);
  -webkit-backdrop-filter: var(--ax-glass-filter);
}
/* 全局 mobile.css 的 button{min-height:44px} 会撑高胶囊内小钮，本作用域中和 */
.dtp button,
.dtp-menu button {
  min-height: 0;
}
.dtp__btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 32px;
  padding: 0;
  border: none;
  border-radius: 50%;
  background: transparent;
  color: inherit;
  cursor: pointer;
}
.dtp__btn:active {
  background: rgba(128, 128, 128, 0.18);
}
/* X 圆片底（友站形态：X 坐在浅灰圆片上，圆片 Ø≈28） */
.dtp__btn--close {
  width: 28px;
  height: 28px;
  background: rgba(128, 128, 128, 0.22);
}
.dtp__sep {
  width: 1px;
  height: 16px;
  background: currentColor;
  opacity: 0.16;
}
/* ---------- 用户菜单（f057 形态）：胶囊正下方右对齐的玻璃卡 ---------- */
.dtp-veil {
  position: fixed;
  inset: 0;
  z-index: 40;
}
.dtp-menu {
  position: absolute;
  top: calc(100% + 8px);
  right: 0;
  z-index: 41;
  width: 272px;
  padding: 8px;
  border-radius: 20px;
  border: 1px solid var(--ax-s-border);
  background: var(--ax-s-panel-bg);
  box-shadow: var(--ax-shadow-modal);
  backdrop-filter: var(--ax-glass-filter);
  -webkit-backdrop-filter: var(--ax-glass-filter);
  color: var(--ax-s-text);
}
.dtp-menu__head {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 10px 10px 12px;
  border-bottom: 1px solid var(--ax-s-border);
  margin-bottom: 6px;
}
.dtp-menu__avatar {
  flex: none;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 44px;
  height: 44px;
  border-radius: 50%;
  background: var(--ax-s-text);
  color: var(--ax-s-bg);
  font-size: 18px;
  font-weight: var(--ax-fw-bold);
}
.dtp-menu__who {
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 3px;
}
.dtp-menu__name {
  font-size: 16px;
  font-weight: var(--ax-fw-bold);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.dtp-menu__sub {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  color: var(--ax-s-text-2);
  white-space: nowrap;
}
.dtp-menu__dot {
  flex: none;
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: #22c55e;
}
.dtp-menu__row {
  display: flex;
  align-items: center;
  gap: 12px;
  width: 100%;
  height: 44px;
  padding: 0 10px;
  border: none;
  border-radius: 12px;
  background: transparent;
  color: var(--ax-s-text);
  font-size: 15px;
  font-family: inherit;
  cursor: pointer;
  text-align: left;
}
.dtp-menu__row:active {
  background: var(--ax-s-highlight);
}
.dtp-menu__label {
  flex: 1;
}
.dtp-menu__chev {
  color: var(--ax-s-text-2);
}
.dtp-menu__row--danger {
  color: #e5484d;
}
.dtp-join-veil {
  position: fixed;
  inset: 0;
  z-index: 60;
  background: rgba(0, 0, 0, 0.45);
}
.dtp-join {
  position: fixed;
  z-index: 61;
  left: 50%;
  top: 50%;
  transform: translate(-50%, -50%);
  width: min(340px, calc(100vw - 48px));
  padding: 20px;
  border-radius: 20px;
  border: 1px solid var(--ax-s-border);
  background: var(--ax-s-panel-bg);
  box-shadow: var(--ax-shadow-modal);
  color: var(--ax-s-text);
}
.dtp-join__head {
  display: flex;
  align-items: center;
  justify-content: space-between;
}
.dtp-join__title {
  font-size: 17px;
  font-weight: var(--ax-fw-bold);
}
.dtp-join__x {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 30px;
  height: 30px;
  border: none;
  border-radius: 50%;
  background: var(--ax-s-highlight);
  color: var(--ax-s-text-2);
  cursor: pointer;
}
.dtp-join__desc {
  margin: 10px 0 16px;
  font-size: 13px;
  line-height: 1.55;
  color: var(--ax-s-text-2);
}
.dtp-join__input {
  width: 100%;
  box-sizing: border-box;
  height: 48px;
  padding: 0 14px;
  border-radius: 12px;
  border: 1px solid var(--ax-s-border);
  background: var(--ax-s-bg);
  color: var(--ax-s-text);
  font-size: 18px;
  letter-spacing: 4px;
  text-align: center;
  outline: none;
}
.dtp-join__err {
  margin: 10px 0 0;
  font-size: 13px;
  color: #e5484d;
}
.dtp-join__btn {
  width: 100%;
  height: 48px;
  margin-top: 16px;
  border: none;
  border-radius: 999px;
  background: var(--ax-s-text);
  color: var(--ax-s-bg);
  font-size: 15px;
  font-weight: var(--ax-fw-bold);
  font-family: inherit;
  cursor: pointer;
}
.dtp-join__btn:disabled {
  opacity: 0.45;
  cursor: default;
}
@media (max-width: 767px) {
  .dtp-wrap {
    display: block;
  }
}
</style>
