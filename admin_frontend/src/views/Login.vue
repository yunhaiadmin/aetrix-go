<script setup lang="ts">
/**
 * 管理员登录页：JWT 登录 → 恢复 ?redirect 或进入概览
 *
 * 银幕流光版（2026-12-13）：整页是一间影厅入口——丝绒黑画布上压着放映机
 * 光柱（conic 楔形 + 底部渐隐 + 大半径模糊）、右上一团琥珀散射、左下一团
 * 蓝宝石散射，四周暗角收视线；卡片是一块被灯打亮的烟色玻璃（半透底 +
 * backdrop blur + 1px 镜面顶缘 + 大面积柔影），品牌标带冷蓝光晖，站名走
 * 金属渐变字，输入框聚焦时一圈主色光晕，主按钮是冰蓝→钴蓝渐变底 + 蓝光。
 * 深 / 浅两档都只消费令牌，不写死底色（浅色档是白烟玻璃 + 暖白画布）。
 */
import { reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Loader2, Lock, ShieldCheck, User } from 'lucide-vue-next'
import BrandMark from '@/components/BrandMark.vue'
import { login } from '@/api/admin'
import { useAuthStore } from '@/stores/auth'
// 站名与 Logo 来自「站点与品牌」能力（未配置时用默认值）
import { branding, initBranding } from '@/composables/branding'

void initBranding()

const route = useRoute()
const router = useRouter()
const auth = useAuthStore()

const form = reactive({ username: '', password: '' })
const loading = ref(false)
const error = ref('')

async function submit() {
  if (!form.username || !form.password) {
    error.value = '请输入用户名和密码'
    return
  }
  loading.value = true
  error.value = ''
  try {
    const res = await login({
      username: form.username,
      password: form.password,
    })
    auth.setSession(res.access_token, res.user)
    const redirect = (route.query.redirect as string) || '/'
    router.push(redirect)
  } catch (e) {
    error.value = e instanceof Error ? e.message : '登录失败'
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <div class="auth-page">
    <!-- 影厅大气层：放映机光柱 + 两团散射光 + 四周暗角（令牌驱动，深/浅两档自动切换） -->
    <div class="auth-ambient" aria-hidden="true">
      <span class="auth-beam" />
      <span class="auth-glow auth-glow--amber" />
      <span class="auth-glow auth-glow--sapphire" />
      <span class="auth-vignette" />
    </div>
    <div class="auth-card">
      <div class="auth-brand">
        <div class="brand-mark">
          <img v-if="branding.logo_url" :src="branding.logo_url" :alt="branding.site_name" />
          <span v-else class="brand-mark__fallback"><BrandMark /></span>
        </div>
        <p class="brand-eyebrow">运营管理后台</p>
        <h1 class="brand-title">{{ branding.site_name }}</h1>
        <p class="brand-subtitle">仅限管理员账号登录 · 登录后进入五中心工作台</p>
      </div>

      <!-- 首次运行向导刚完成：告诉用户用刚建的账号登录 -->
      <p v-if="route.query.initialized === '1'" class="auth-hint">
        初始化完成，管理员账号已创建，请登录
      </p>

      <!-- 门户（用户端）已登录时的免登结果：能自动进就直接进，不能进也要说明原因 -->
      <p v-if="auth.ssoNotice" class="auth-hint">{{ auth.ssoNotice }}</p>

      <form class="auth-form" @submit.prevent="submit">
        <label class="field">
          <span class="field-label">用户名</span>
          <span class="field-box">
            <User :size="16" class="field-icon" />
            <input v-model="form.username" type="text" name="username" autocomplete="username" placeholder="管理员用户名" />
          </span>
        </label>
        <label class="field">
          <span class="field-label">密码</span>
          <span class="field-box">
            <Lock :size="16" class="field-icon" />
            <input v-model="form.password" type="password" name="password" autocomplete="current-password" placeholder="登录密码" />
          </span>
        </label>

        <p v-if="error" class="form-error" role="alert">{{ error }}</p>

        <button class="submit-btn" type="submit" :disabled="loading">
          <Loader2 v-if="loading" :size="16" class="spinning" />
          <span>{{ loading ? '登录中…' : '登录' }}</span>
        </button>
      </form>

      <p class="auth-foot"><ShieldCheck :size="13" /> 登录状态保存在本地，操作会记入管理日志</p>
    </div>
  </div>
</template>

<style scoped>
/* 登录页 = 影厅入口：丝绒黑画布上，放映机光柱从顶幕投下来，
   卡片是一块被灯打亮的烟色玻璃，顶缘有一道镜面反光。
   所有颜色走令牌，深/浅两档自动成立。 */
.auth-page {
  position: relative;
  isolation: isolate;
  min-height: 100vh;
  min-height: 100dvh;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px;
  background: var(--au-bg);
  overflow: hidden;
}

/* 顶缘一道极淡的镜面线：像银幕上沿被灯扫亮的那一条 */
.auth-page::after {
  content: '';
  position: absolute;
  top: 0;
  left: 0;
  right: 0;
  height: 1px;
  pointer-events: none;
  background: linear-gradient(90deg, transparent 8%, rgba(255, 255, 255, 0.24) 50%, transparent 92%);
}

.auth-ambient {
  position: absolute;
  inset: 0;
  pointer-events: none;
  overflow: hidden;
  z-index: 0;
}

/* 放映机光柱：从画面上缘向下扇开的两道柔光（conic 楔形 + 底部渐隐），
   呼吸幅度极小，只让画面感觉“亮着” */
.auth-beam {
  position: absolute;
  left: 50%;
  top: -32%;
  width: min(1240px, 168vw);
  height: min(1040px, 132vh);
  transform: translateX(-50%);
  background: conic-gradient(
    from 164deg at 50% -10%,
    transparent 0deg,
    rgba(255, 196, 138, 0.06) 8deg,
    rgba(255, 202, 150, 0.17) 16deg,
    rgba(255, 196, 138, 0.06) 24deg,
    transparent 32deg,
    transparent 360deg
  );
  -webkit-mask-image: linear-gradient(180deg, #000 0%, #000 52%, transparent 92%);
  mask-image: linear-gradient(180deg, #000 0%, #000 52%, transparent 92%);
  filter: blur(30px);
  animation: auth-beam-breathe 18s var(--au-ease) infinite alternate;
}

/* 两团大气散射：右上一片放映机琥珀，左下一片蓝宝石（厅里反射的光） */
.auth-glow {
  position: absolute;
  border-radius: 50%;
  pointer-events: none;
}

.auth-glow--amber {
  width: min(660px, 96vw);
  height: min(560px, 82vw);
  left: 56%;
  top: 2%;
  background: radial-gradient(circle, var(--au-atmo-amber) 0%, transparent 66%);
  filter: blur(30px);
}

.auth-glow--sapphire {
  width: min(820px, 120vw);
  height: min(700px, 104vw);
  left: -16%;
  bottom: -24%;
  background: radial-gradient(circle, var(--au-atmo-sapphire) 0%, transparent 68%);
  filter: blur(36px);
}

/* 暗角：四周压暗，视线收到卡片上 */
.auth-vignette {
  position: absolute;
  inset: 0;
  background: radial-gradient(126% 100% at 50% 44%, transparent 44%, rgba(0, 0, 0, 0.62) 100%);
}

html[data-theme='light'] .auth-vignette {
  background: radial-gradient(126% 100% at 50% 44%, transparent 52%, rgba(64, 52, 38, 0.14) 100%);
}

@keyframes auth-beam-breathe {
  from { opacity: 0.78; transform: translateX(-50%) scale(1); }
  to { opacity: 1; transform: translateX(-50%) scale(1.04); }
}

@media (prefers-reduced-motion: reduce) {
  .auth-beam { animation: none; }
}

/* 卡片：烟色玻璃。半透底 + 背景模糊 + 1px 镜面顶缘 + 大面积柔影，
   顶缘再叠一道从左渐隐的扫光，读起来像一块被灯打到的实体玻璃。 */
.auth-card {
  position: relative;
  z-index: 1;
  width: 100%;
  max-width: 440px;
  background:
    linear-gradient(155deg, rgba(255, 255, 255, 0.085) 0%, rgba(255, 255, 255, 0.018) 34%, transparent 62%),
    var(--au-glass);
  -webkit-backdrop-filter: blur(28px) saturate(1.4);
  backdrop-filter: blur(28px) saturate(1.4);
  border: 1px solid var(--au-glass-border);
  border-radius: 22px;
  box-shadow: var(--au-rim), 0 40px 90px -40px rgba(0, 0, 0, 0.92),
    0 0 0 1px rgba(255, 255, 255, 0.02);
  padding: 38px 34px 26px;
  animation: au-fade-up var(--au-fade-in) var(--au-ease) both;
}

.auth-card::before {
  content: '';
  position: absolute;
  inset: 0 0 auto;
  height: 1px;
  border-radius: inherit;
  pointer-events: none;
  background: linear-gradient(90deg, transparent, rgba(255, 255, 255, 0.34) 18%, rgba(255, 255, 255, 0.08) 62%, transparent);
}

/* 卡片内顶部一层极淡的主色反光：玻璃后面有光 */
.auth-card::after {
  content: '';
  position: absolute;
  inset: 0;
  border-radius: inherit;
  pointer-events: none;
  background:
    radial-gradient(70% 42% at 50% 0%, var(--au-primary-soft) 0%, transparent 64%),
    linear-gradient(180deg, rgba(255, 255, 255, 0.03), transparent 30%);
  opacity: 1;
  z-index: -1;
}

.auth-brand {
  text-align: center;
  margin-bottom: 26px;
}

/* 品牌标：深钴蓝铭牌 + 斜向镜面高光 + 一圈冷蓝光晖 */
.brand-mark {
  width: 50px;
  height: 50px;
  margin: 0 auto 16px;
  border-radius: 14px;
  display: flex;
  align-items: center;
  justify-content: center;
  color: var(--au-brandmark-fg);
  background-color: var(--au-brandmark-bg);
  background-image: linear-gradient(150deg, rgba(255, 255, 255, 0.26), rgba(255, 255, 255, 0) 46%, rgba(0, 0, 0, 0.3));
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.28), 0 18px 40px -18px var(--au-primary-glow),
    0 0 0 1px rgba(255, 255, 255, 0.07);
  overflow: hidden;
}

.brand-mark img {
  width: 100%;
  height: 100%;
  object-fit: cover;
}

.brand-mark__fallback {
  width: 27px;
  height: 26px;
  flex: none;
  color: var(--au-brandmark-fg);
}

/* 站名：金属字（上亮下沉），与总览页的大标题同一口径 */
.brand-title {
  font-size: 30px;
  line-height: 1.15;
  font-weight: 650;
  letter-spacing: -0.035em;
  margin: 0 0 8px;
  background: linear-gradient(180deg, var(--bx-text-1) 0%, var(--au-text) 56%, var(--au-text-2) 100%);
  -webkit-background-clip: text;
  background-clip: text;
  color: transparent;
}

html[data-theme='light'] .brand-title {
  background: linear-gradient(180deg, var(--bx-text-1) 0%, var(--au-text) 62%, var(--au-text-3) 100%);
  -webkit-background-clip: text;
  background-clip: text;
}

.brand-eyebrow {
  margin: 0 0 6px;
  color: var(--bx-amber);
  font-size: var(--ax-fs-micro);
  font-weight: 800;
  letter-spacing: 0.14em;
}
html[data-theme='light'] .brand-eyebrow { color: var(--bx-amber-ink); }

.brand-subtitle {
  font-size: var(--ax-fs-aux);
  color: var(--au-text-3);
  margin: 0;
  line-height: 1.55;
  letter-spacing: 0.02em;
}

.auth-hint {
  font-size: var(--ax-fs-aux-sm);
  color: var(--au-text-2);
  background: var(--au-primary-soft);
  border: 1px solid var(--au-primary-border);
  border-radius: var(--au-r-md);
  padding: 9px 11px;
  margin: 0 0 16px;
  line-height: 1.55;
  box-shadow: 0 0 24px -14px var(--au-primary-glow);
}

.auth-form {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.field {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.field-label {
  font-size: var(--ax-fs-aux-sm);
  font-weight: 500;
  letter-spacing: 0.06em;
  color: var(--au-text-3);
}

/* 输入框：内沈的玻璃槽（inset 阴影），聚焦时一圈主色光晕 */
.field-box {
  display: flex;
  align-items: center;
  height: 46px;
  background: var(--au-input-bg);
  border: 1px solid var(--au-input-border);
  border-radius: var(--au-r-md);
  padding: 0 12px;
  box-shadow: inset 0 1px 2px rgba(0, 0, 0, 0.35);
  transition: border-color var(--au-fast) var(--au-ease), box-shadow var(--au-fast) var(--au-ease),
    background var(--au-fast) var(--au-ease);
}

html[data-theme='light'] .field-box {
  box-shadow: inset 0 1px 2px rgba(24, 22, 18, 0.06);
}

.field-box:hover { border-color: var(--au-border-strong); }

.field-box:focus-within {
  background: var(--au-input-bg-focus);
  border-color: var(--au-border-focus);
  box-shadow: 0 0 0 3px var(--au-primary-soft), 0 0 26px -8px var(--au-primary-glow),
    inset 0 1px 2px rgba(0, 0, 0, 0.3);
}

.field-icon {
  color: var(--au-text-4);
  margin-right: 10px;
  flex-shrink: 0;
  transition: color var(--au-fast) var(--au-ease), filter var(--au-fast) var(--au-ease);
}

.field-box:focus-within .field-icon {
  color: var(--au-primary);
  filter: drop-shadow(0 0 7px var(--au-primary-glow));
}

.field-box input {
  flex: 1;
  min-width: 0;
  height: 100%;
  background: transparent;
  border: none;
  outline: none;
  color: var(--au-text);
  font-size: var(--ax-fs-caption);
}

.field-box input::placeholder { color: var(--au-text-4); }

.form-error {
  margin: 0;
  padding: 9px 11px;
  border-radius: var(--au-r-md);
  background: var(--au-danger-soft);
  border: 1px solid var(--au-danger-border);
  color: var(--au-danger);
  font-size: var(--ax-fs-aux-sm);
  line-height: 1.45;
}

/* 主按钮：冰蓝→钴蓝渐变底 + 深墨字，自带一圈蓝光；悬停再抬 1px、光更亮 */
.submit-btn {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  height: 46px;
  margin-top: 6px;
  border: 1px solid rgba(255, 255, 255, 0.22);
  border-radius: 14px;
  background: var(--bx-butter);
  color: var(--bx-butter-ink);
  font-size: var(--ax-fs-caption);
  font-weight: 650;
  letter-spacing: 0.02em;
  cursor: pointer;
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.5), 0 16px 34px -18px rgba(247, 217, 91, 0.85);
  transition: transform var(--au-fast) var(--au-ease), box-shadow var(--au-med) var(--au-ease),
    filter var(--au-fast) var(--au-ease);
}

.submit-btn:hover:not(:disabled) {
  filter: brightness(1.06);
  transform: translateY(-1px);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.6), 0 20px 42px -18px rgba(247, 217, 91, 1);
}

.submit-btn:active:not(:disabled) {
  transform: translateY(0);
  filter: brightness(0.97);
}

html[data-theme='light'] .submit-btn {
  border-color: rgba(21, 18, 5, 0.1);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.55), 0 16px 32px -20px rgba(180, 140, 20, 0.75);
}

/* 禁用态：中性实色面 + 弱化字（不做「褪色主色」） */
.submit-btn:disabled {
  background: var(--au-surface-2);
  border-color: var(--au-border);
  color: var(--au-text-4);
  cursor: not-allowed;
  box-shadow: none;
  transform: none;
}

.submit-btn:focus-visible { outline: 2px solid var(--au-border-focus); outline-offset: 2px; }

.spinning { animation: spin 1s linear infinite; }
@keyframes spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) {
  .spinning { animation: none; }
}

.auth-foot {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  font-size: var(--ax-fs-micro);
  color: var(--au-text-4);
  margin: 24px 0 0;
}

/* 手机：卡片少一点内边距，键盘弹起时不被顶出屏幕 */
@media (max-width: 480px) {
  .auth-page { padding: 14px; align-items: flex-start; padding-top: max(28px, env(safe-area-inset-top)); }
  .auth-card { padding: 30px 20px 22px; border-radius: var(--au-r-lg); }
  .brand-mark { width: 44px; height: 44px; border-radius: 12px; }
  .brand-title { font-size: 25px; }
}
</style>
