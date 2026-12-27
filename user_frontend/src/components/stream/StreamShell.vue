<script setup lang="ts">
/**
 * StreamShell —— 片库面根壳（批 3）
 * 职责：近白/近黑底 + 顶部彩虹光晕、双胶囊顶栏、手机液态玻璃底部导航、
 * 外观三态（跟随系统 → 浅色 → 深色，单键循环，与原站实测一致）。
 * 外观偏好并回全站主口径（FE-27 收口）：与全站共用 useTheme 的同一份
 * 状态与 aetrix-theme 键——在任何一面切的外观都互相生效，不再有片库面
 * 自己的第二套独立口径。深浅仍只改 .stream-scope 上的 data-stream-theme，
 * 令牌见 ax-tokens.css 色板 C。
 */
import { computed, onBeforeUnmount, onMounted, provide, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import StreamTopbar from './StreamTopbar.vue'
import StreamBottomNav from './StreamBottomNav.vue'
import StreamAccessGate from './StreamAccessGate.vue'
import DetailTopPill from '@/components/panel/DetailTopPill.vue'
import { useTheme } from '@/composables/useTheme'
import { useStreamNavHidden } from '@/composables/useStreamNav'
import { useUserStore } from '@/stores/user'
import { refreshEmbyAccessCard, useEmbyAccessState } from '@/api/emby'

const { preference: pref, resolved, setPreference } = useTheme()
const userStore = useUserStore()
/** 片库访问态（账号卡 view_permission.granted）：denied = 未开通/无片库权限 */
const embyAccess = useEmbyAccessState()
/* 未开通访问门禁（2026-12-27）：denied 时整面不出片库内容、不出片库底栏，
   改出 StreamAccessGate（未开通/已到期说明 + 去开通订阅 + 返回概览）。
   此前未开通用户能进 /library 与 /media，接口全 401，详情只报
   「登录已过期」+「重试」，底栏五页签还把人困在片库面（用户截图实锤）。 */
const gateActive = computed(() => userStore.isLoggedIn && embyAccess.value === 'denied')
/* 访问态未拉回（unknown）前不挂载子页：未开通账号不让页面先发一轮 /emby/*
   白拿 401 再切门禁（首次直开 /library、/media 时尤明显）；拉卡失败也放行，
   由页面内错误态兼容（不会白屏锁死） */
const accessChecked = ref(false)
const contentReady = computed(
  () => !userStore.isLoggedIn || embyAccess.value === 'granted' || accessChecked.value,
)
/* 子页错误态收起底栏的通道（模块级 ref，见 useStreamNav）：MediaDetailView 加载
   失败时置 true（无用底栏收起，页面内给返回概览/去开通/重新登录出口） */
const navHidden = useStreamNavHidden()

function cycleTheme() {
  setPreference(pref.value === 'system' ? 'light' : pref.value === 'light' ? 'dark' : 'system')
}

/* Teleport 到 body 的浮层（如 PlayerSchemeSheet）拿不到 .stream-scope 的
   令牌级联，用 body 标记桥接片库面深色态，浮层 CSS 按 body.ax-stream-dark 取深色值。 */
watch(
  resolved,
  (v) => document.body.classList.toggle('ax-stream-dark', v === 'dark'),
  { immediate: true },
)

onMounted(() => {
  /* 旧第二套键 aetrix-stream-theme 已废弃（FE-27）：清掉存量，不再读写 */
  try {
    localStorage.removeItem('aetrix-stream-theme')
  } catch { /* 隐私模式清不掉就算了 */ }
  /* 访问态未就绪或曾被拒时复核账号卡（购买订阅后回片库当场生效，不缓存旧 denied） */
  if (userStore.isLoggedIn && embyAccess.value !== 'granted') {
    void refreshEmbyAccessCard().finally(() => {
      accessChecked.value = true
    })
  }
  /* 新一次进入片库壳：底栏恢复到默认显示态（上一次详情页错误态可能遗留 true） */
  navHidden.value = false
})
onBeforeUnmount(() => {
  document.body.classList.remove('ax-stream-dark')
})

provide('stream-theme', { pref, resolved, cycleTheme })

/* 右上胶囊统一（2026-12-12 用户亲令「网页媒体库全体这样的」）：
   片库所有页面手机端右上角统一为一颗浮动玻璃胶囊（齿轮设置｜外观
   切换｜X，X 为 menu 模式弹用户菜单），不再挂 AxTopBar 整条顶栏，
   也无「前往流媒体」空转钮。首页原即此形态，现推广到日历/搜索/
   收藏/人物/片库分类/媒体库设置等全部内页；详情页自带同款胶囊
   （外观｜分享｜X 关闭，语义不同）保持不变，本壳不在详情页重复挂。
   桌面 ≥768px 仍走双胶囊 StreamTopbar（胶囊组件内断点隐藏），
   齿轮设置入口桌面同步全页开放，不留仅首页有齿轮的旧口径。 */
const route = useRoute()
const isDetail = computed(() => route.name === 'media-detail')
const showTopPill = computed(() => !isDetail.value)
/* 内页内容顶部让位：胶囊浮动不占流，手机端给 main 垫胶囊高
   （safe-area + 20 上距 + 约 38 胶囊 + 6 间隙）；首页 Hero 通顶
   浮胶囊、详情页自有头部，均不垫。 */
const padTopForPill = computed(
  () => showTopPill.value && route.name !== 'library',
)
</script>

<template>
  <div class="stream-scope" :data-stream-theme="resolved">
    <div class="stream-halo" aria-hidden="true"></div>
    <div class="stream-deco" aria-hidden="true"></div>
    <!-- 全片库统一右上胶囊（齿轮｜外观｜X 菜单），详情页自带不重复挂。
         仅手机端渲染（组件内断点），桌面走下方双胶囊顶栏。
         访问门禁页不挂齿轮（设置页同属片库面，出不去），只留菜单胶囊。 -->
    <DetailTopPill v-if="gateActive" menu close-label="打开用户菜单" />
    <DetailTopPill v-else-if="showTopPill" menu close-label="打开用户菜单" settings-entry />
    <StreamTopbar :pref="pref" :resolved="resolved" settings-entry @cycle-theme="cycleTheme" />
    <StreamAccessGate v-if="gateActive" />
    <main v-else-if="contentReady" class="stream-main" :class="{ 'stream-main--pill-pad': padTopForPill }">
      <slot />
    </main>
    <StreamBottomNav v-if="!gateActive && !navHidden" />
  </div>
</template>

<style>
/* 片库面全局骨架（非 scoped：.stream-scope 是跨组件的根类，子组件样式各自 scoped） */
.stream-scope {
  position: relative;
  min-height: 100vh;
  min-height: 100dvh;
  background: var(--ax-s-bg);
  color: var(--ax-s-text);
  font-family: var(--ax-font-sans);
  transition: background-color var(--ax-dur-ui) var(--ax-ease-standard);
}
/* 顶部柔和彩虹光晕：固定在页面顶部、内容之下（原站实测：极淡粉/绿/蓝辉光） */
.stream-halo {
  position: absolute;
  top: 0;
  left: 0;
  right: 0;
  height: 560px;
  background: var(--ax-s-halo);
  pointer-events: none;
  z-index: 0;
}
/* 左上白色大圆（批 A Check 2026-12-08：参考站手机深色片库左上巨型白圆装饰，
   直径约 420；仅手机深色态出现。2026-12-12 修反色：原实心白圆 +
   mix-blend-mode: difference + z-index 2 压在内容之上，首页 Hero 海报
   被盖住的大半区域整片反成负片（用户真机截图）。改柔光圆沉到内容之下
   （z-index 0、普通混合、径向渐隐）：装饰光晕保留，海报与文字颜色
   一律正常，透明底区域的白字压在淡光上仍可读） */
.stream-deco {
  display: none;
}
.stream-main {
  position: relative;
  z-index: 1;
}
/* 手机端给悬浮底部导航让位（安全区 + 10px + 玻璃块高约 76px） */
@media (max-width: 767px) {
  .stream-scope[data-stream-theme="dark"] .stream-deco {
    display: block;
    position: absolute;
    top: -100px;
    left: -120px;
    width: 420px;
    height: 420px;
    border-radius: 50%;
    background: radial-gradient(circle, rgba(255, 255, 255, 0.16), rgba(255, 255, 255, 0.05) 55%, transparent 70%);
    pointer-events: none;
    z-index: 0;
  }
  /* 去珊瑚红页头辉光（批 A Check）：手机深色态 halo 的珊瑚色径向辉光在
     截图里呈斜切红块；参考站手机深色片库为纯黑底，故本断面隐藏 halo、
     只留白圆；桌面深色 halo 不动。代码中不存在 clip-path/skew 的
     珊瑚红斜切元素，halo 辉光为唯一对应物，见任务报告。 */
  .stream-scope[data-stream-theme="dark"] .stream-halo {
    display: none;
  }
  .stream-main {
    padding-bottom: calc(env(safe-area-inset-bottom) + 104px);
  }
  /* 内页顶部让位浮动胶囊（safe + 20 上距 + 38 胶囊 + 6 间隙） */
  .stream-main--pill-pad {
    padding-top: calc(env(safe-area-inset-top, 0px) + 64px);
  }
  /* 中和全局 mobile.css 的老触控规则（≤768px 时 button/a 一律
     min-height:44px）：片库面按原站源码数值走（数字圆 36、胶囊 34/40、
     页签高度由内容决定），不许被全局规则撑高。仅限片库面作用域。 */
  .stream-scope button,
  .stream-scope a {
    min-height: 0;
  }
  /* D2-01：原站手机版没有顶部胶囊（源码实证＋录屏全程无），
     <768px 只留底部玻璃导航，顶栏双胶囊整组隐藏。
     （带 .stream-scope 前缀提权重：顶栏自身 display:flex 同权重靠后加载会胜出） */
  .stream-scope .stream-topbar {
    display: none;
  }
}
</style>
