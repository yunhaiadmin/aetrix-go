<script setup lang="ts">
/**
 * 管理员登录页：JWT 登录 → 恢复 ?redirect 或进入概览
 *
 * 与 Setup.vue 同一张「认证卡」（视觉重构 2026-12-13）：页面底 --au-bg +
 * 一层极淡的主色光，卡片 --au-surface + 1px 发丝线 + --au-r-xl 圆角 +
 * --au-shadow-2；品牌标走壳同款色块（--au-brandmark-bg / -fg）、标题 28px、
 * 输入框 44px 高 + --au-r-md 圆角（聚焦时主色描边 + --au-focus-ring）、
 * 主按钮实色主色底。深 / 浅两档都成立（只消费令牌，不写死色值）。
 * 副标题写明这是管理后台，不再另放一枚眉题。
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
    <!-- 背景：画布 + 一团极淡的主色光（令牌驱动，深/浅两档自动切换） -->
    <div class="auth-card">
      <div class="auth-brand">
        <div class="brand-mark">
          <img v-if="branding.logo_url" :src="branding.logo_url" :alt="branding.site_name" />
          <span v-else class="brand-mark__fallback"><BrandMark /></span>
        </div>
        <h1 class="brand-title">{{ branding.site_name }}</h1>
        <p class="brand-subtitle">运营管理后台 · 仅限管理员账号登录</p>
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
.auth-page {
  position: relative;
  min-height: 100vh;
  min-height: 100dvh;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px;
  background: var(--au-bg);
  overflow: hidden;
}

/* 背景光：主色淡彩，从画布上方斜落；不拦截事件，也不与卡片抢注意力 */
.auth-page::before {
  content: '';
  position: absolute;
  top: -40%;
  left: 50%;
  width: min(880px, 130vw);
  height: min(880px, 130vw);
  transform: translateX(-50%);
  border-radius: 50%;
  background: radial-gradient(circle, var(--au-primary-soft) 0%, transparent 62%);
  pointer-events: none;
}

.auth-card {
  position: relative;
  width: 100%;
  max-width: 412px;
  background: var(--au-surface);
  border: 1px solid var(--au-border);
  border-radius: var(--au-r-xl);
  box-shadow: var(--au-shadow-2);
  padding: 36px 32px 26px;
  animation: au-fade-up var(--au-fade-in) var(--au-ease) both;
}

.auth-brand {
  text-align: center;
  margin-bottom: 26px;
}

.brand-mark {
  width: 40px;
  height: 40px;
  margin: 0 auto 14px;
  /* 与壳品牌标同值：--au-r-md 圆角、--au-brandmark-bg 底、--au-brandmark-fg 字 */
  border-radius: var(--au-r-md);
  display: flex;
  align-items: center;
  justify-content: center;
  color: var(--au-brandmark-fg);
  background: var(--au-brandmark-bg);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.12);
  overflow: hidden;
}

.brand-mark img {
  width: 100%;
  height: 100%;
  object-fit: cover;
}

.brand-mark__fallback {
  width: 23px;
  height: 22px;
  flex: none;
  color: var(--au-brandmark-fg);
}

/* 站名：28px / 650 / 字距 -0.03em（与页头、初始化向导同阶） */
.brand-title {
  font-size: 28px;
  line-height: 1.2;
  font-weight: 650;
  letter-spacing: -0.03em;
  color: var(--au-text);
  margin: 0 0 6px;
}

.brand-subtitle {
  font-size: var(--ax-fs-aux);
  color: var(--au-text-3);
  margin: 0;
  line-height: 1.55;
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
}

.auth-form {
  display: flex;
  flex-direction: column;
  gap: 15px;
}

.field {
  display: flex;
  flex-direction: column;
  gap: 7px;
}

.field-label {
  font-size: var(--ax-fs-aux-sm);
  font-weight: 500;
  color: var(--au-text-3);
}

.field-box {
  display: flex;
  align-items: center;
  height: 44px;
  background: var(--au-input-bg);
  border: 1px solid var(--au-input-border);
  border-radius: var(--au-r-md);
  padding: 0 11px;
  transition: border-color var(--au-fast) var(--au-ease), box-shadow var(--au-fast) var(--au-ease),
    background var(--au-fast) var(--au-ease);
}

.field-box:hover { border-color: var(--au-border-strong); }

.field-box:focus-within {
  background: var(--au-input-bg-focus);
  border-color: var(--au-border-focus);
  box-shadow: var(--au-focus-ring);
}

.field-icon {
  color: var(--au-text-4);
  margin-right: 9px;
  flex-shrink: 0;
  transition: color var(--au-fast) var(--au-ease);
}

.field-box:focus-within .field-icon { color: var(--au-primary); }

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

/* 主按钮：实色主色底 + 主色上的字、44px 高、--au-r-md 圆角 */
.submit-btn {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  height: 44px;
  margin-top: 5px;
  border: 1px solid var(--au-primary);
  border-radius: var(--au-r-md);
  background: var(--au-primary);
  color: var(--au-on-primary);
  font-size: var(--ax-fs-caption);
  font-weight: 600;
  letter-spacing: 0.01em;
  cursor: pointer;
  transition: background var(--au-fast) var(--au-ease), border-color var(--au-fast) var(--au-ease);
}

.submit-btn:hover:not(:disabled) { background: var(--au-primary-strong); border-color: var(--au-primary-strong); }
.submit-btn:active:not(:disabled) { background: var(--au-primary-deep); border-color: var(--au-primary-deep); }

/* 禁用态：中性实色面 + 弱化字（不做「褪色主色」） */
.submit-btn:disabled {
  background: var(--au-surface-2);
  border-color: var(--au-border);
  color: var(--au-text-4);
  cursor: not-allowed;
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
  margin: 22px 0 0;
}

/* 手机：卡片少一点内边距，键盘弹起时不被顶出屏幕 */
@media (max-width: 480px) {
  .auth-page { padding: 14px; align-items: flex-start; padding-top: max(28px, env(safe-area-inset-top)); }
  .auth-card { padding: 28px 20px 22px; border-radius: var(--au-r-lg); }
  .brand-title { font-size: 24px; }
}
</style>
