<script setup lang="ts">
/**
 * 添加 Telegram 弹窗（账号安全批 1，量测 §8.3 单步弹窗、无步骤条）：
 * 流程＝网页先验当前身份（当前密码＋有 TOTP 时 6 位动态码，或 Passkey
 * 替代）＋恢复邮箱验证码，再去 Telegram Bot 里完成绑定；校验顺序先
 * 密码后邮箱，邮箱未验报「请先验证当前邮箱」。
 * Passkey 替代走服务端验签的重验证流程（securityApi.reauthPasskeyOptions →
 * navigator.credentials.get → reauthPasskeyVerify 取 5 分钟单次 token →
 * 带 token 调 verify-web）；不复用 loginWithPasskey（它会换发本账号令牌
 * 并新增一条会话，是副作用）。
 * 关闭口径照量测 §6：安全类弹窗禁点遮罩/按 Esc 关闭（只留右上 ×）。
 * 网页验证走新端点 tgApi.sendBindEmailCode / verifyBindWeb（约定见
 * api/tg.ts）。验证通过后脚主钮变「打开 Telegram」，开
 * https://t.me/<bot>（本站 Bot 不解析 ?start=bind… 深链，故成功态仍
 * 展示 6 位绑定码、用户在 Bot 里发送；无码时只显示成功提示）。
 * 已绑定态与解绑二次确认沿用旧实现，不动。
 */
import { computed, ref, watch } from 'vue'
import { Check, ExternalLink, Fingerprint, ShieldCheck, X } from 'lucide-vue-next'
import Modal from '@/components/ui/Modal.vue'
import AxCopyButton from '@/components/ax/AxCopyButton.vue'
import { tgApi } from '@/api/tg'
import { securityApi } from '@/api/security'
import { getPasskeyAssertion } from '@/utils/webauthn'
import { useToast } from '@/composables/useToast'
import { toUserMessage } from '@/utils/toUserMessage'
import { useUserStore } from '@/stores/user'
import { useSecurityOverview } from '@/components/profile/useSecurityOverview'
import '../styles/modal-glass.css'

const props = defineProps<{ modelValue: boolean }>()
const emit = defineEmits<{
  (e: 'update:modelValue', value: boolean): void
  (e: 'bound'): void
}>()

const toast = useToast()
const userStore = useUserStore()
const { overview, loadOverview } = useSecurityOverview()

const loading = ref(false)
const unbinding = ref(false)
const verifying = ref(false)
const passkeyVerifying = ref(false)
const sending = ref(false)
const botUsername = ref('')
const verifyError = ref('')
// 已绑定状态：弹窗打开时先查 /status，避免已绑定用户仍看到绑定流程
const alreadyBound = ref(false)
const boundTelegramId = ref<number | null>(null)
/** R37 P3-C1：解绑二次确认弹窗（纸色 Modal，替代 window.confirm） */
const unbindConfirmOpen = ref(false)

// ── 网页验证表单（量测 §8.3） ──
const password = ref('')
const totpCode = ref('')
const emailCode = ref('')
const emailSent = ref(false)
/** Passkey 重验证成功后持有的短期单次 token（5 分钟，绑定用户＋会话） */
const reauthToken = ref('')
const passkeyVerified = computed(() => reauthToken.value !== '')
const webVerified = ref(false)
const bindCode = ref('')

const hasEmail = computed(() => !!(userStore.user?.email || '').trim())
const totpEnabled = computed(() => overview.value?.totp.enabled ?? false)
const hasPasskey = computed(() => (overview.value?.passkeys.items ?? []).length > 0)

function close() {
  emit('update:modelValue', false)
}

function normalizeEmailCode(raw: string): string {
  // 恢复渠道验证码 6 位 [A-Z0-9]：去空白＋转大写（量测 §11-5），框限 12 位
  return raw.replace(/\s/g, '').toUpperCase().slice(0, 12)
}

async function sendEmailCode() {
  if (sending.value) return
  sending.value = true
  verifyError.value = ''
  try {
    await tgApi.sendBindEmailCode()
    emailSent.value = true
    // 发送成功 toast exactly「验证码已发送到邮箱」（不带地址、不带掩码）
    toast.success('验证码已发送到邮箱')
  } catch (e) {
    verifyError.value = toUserMessage(e, 'saveFailed')
  } finally {
    sending.value = false
  }
}

async function verifyWithPasskey() {
  if (passkeyVerifying.value) return
  passkeyVerifying.value = true
  verifyError.value = ''
  try {
    // 服务端验签的重验证流程：options → 设备断言 → verify 取短期
    // 单次 reauth token；不换发登录令牌、不新增会话。
    const { options, challenge_token } = await securityApi.reauthPasskeyOptions()
    const credential = await getPasskeyAssertion(options)
    const res = await securityApi.reauthPasskeyVerify({ credential, challenge_token })
    reauthToken.value = res.reauth_token
  } catch (e: any) {
    verifyError.value = e?.name === 'NotAllowedError'
      ? '已取消，或设备验证超时'
      : toUserMessage(e, 'saveFailed')
  } finally {
    passkeyVerifying.value = false
  }
}

async function submitVerify() {
  if (verifying.value || webVerified.value) return
  // 校验顺序先密码后邮箱（量测 §11-2）
  if (!passkeyVerified.value) {
    if (!password.value.trim()) {
      verifyError.value = '请输入当前密码或使用 Passkey 验证'
      return
    }
    if (totpEnabled.value && totpCode.value.trim().length !== 6) {
      verifyError.value = '请输入 6 位动态验证码'
      return
    }
  }
  if (!emailCode.value.trim()) {
    verifyError.value = '请先验证当前邮箱'
    return
  }
  verifying.value = true
  verifyError.value = ''
  try {
    const res = await tgApi.verifyBindWeb({
      password: passkeyVerified.value ? '' : password.value,
      ...(totpEnabled.value && !passkeyVerified.value
        ? { totp_code: totpCode.value.trim() }
        : {}),
      email_code: emailCode.value.trim(),
      ...(passkeyVerified.value ? { reauth_token: reauthToken.value } : {}),
    })
    if (!res.verified) {
      verifyError.value = '验证失败，请重试'
      return
    }
    webVerified.value = true
    if (res.bot_username) botUsername.value = res.bot_username
    // 成功态展示绑定码：优先验证响应自带，否则走既有 bind-code 取一次
    if (res.bind_code) {
      bindCode.value = res.bind_code
    } else {
      try {
        const bc = await tgApi.bindCode()
        bindCode.value = bc.code
        if (bc.bot_username) botUsername.value = bc.bot_username
      } catch {
        bindCode.value = ''
      }
    }
  } catch (e) {
    verifyError.value = toUserMessage(e, 'saveFailed')
  } finally {
    verifying.value = false
  }
}

function openTelegram() {
  if (!botUsername.value) return
  window.open(`https://t.me/${botUsername.value}`, '_blank', 'noopener')
}

function onCodeCopied(ok: boolean) {
  if (ok) toast.success('已复制到剪贴板')
  else toast.error('复制失败，请手动复制')
}

async function onUnbind() {
  if (unbinding.value) return
  unbinding.value = true
  try {
    const res = await tgApi.unbind()
    if (res && res.success) {
      alreadyBound.value = false
      boundTelegramId.value = null
      emit('bound')
      toast.success('已解绑 Telegram')
      // 切回绑定流程：重置验证态，重新走网页验证
      resetForm()
    } else {
      toast.error('解绑失败，请稍后重试')
    }
  } catch (e) {
    toast.error(toUserMessage(e, 'saveFailed'))
  } finally {
    unbinding.value = false
  }
}

/** R37 P3-C1：确认层点「确定解绑」—— 关确认层后走原解绑流程 */
async function confirmUnbind() {
  unbindConfirmOpen.value = false
  await onUnbind()
}

function resetForm() {
  password.value = ''
  totpCode.value = ''
  emailCode.value = ''
  emailSent.value = false
  reauthToken.value = ''
  webVerified.value = false
  bindCode.value = ''
  verifyError.value = ''
}

/** 弹窗打开：先查绑定状态，已绑定则展示已绑定面板，不再走绑定流程 */
async function onOpen() {
  loading.value = true
  verifyError.value = ''
  alreadyBound.value = false
  boundTelegramId.value = null
  resetForm()
  void loadOverview()
  try {
    const st = await tgApi.status()
    if (!props.modelValue) return // 弹窗已关闭：丢弃过期响应
    if (st?.bot_username) botUsername.value = st.bot_username
    if (st && st.bound) {
      alreadyBound.value = true
      boundTelegramId.value = st.telegram_id
      emit('bound') // 刷新父组件徽章（Bot 端绑定后网页徽章可能过期）
      loading.value = false
      return
    }
  } catch {
    // 状态查询失败：降级走绑定流程
  } finally {
    loading.value = false
  }
}

// immediate：App.vue 改为「仅在需要弹时才挂载」（defineAsyncComponent + v-if），
// 挂载那一刻 modelValue 已是 true，必须立即走一次打开逻辑（查状态 / 拉安全总览）；
// 常驻挂载的调用方（账号设置页）初始 false，立即回调只做一次空态复位，无副作用。
watch(
  () => props.modelValue,
  (v) => {
    if (v) {
      onOpen()
    } else {
      alreadyBound.value = false
      boundTelegramId.value = null
      unbindConfirmOpen.value = false
    }
  },
  { immediate: true },
)
</script>

<template>
  <div v-if="modelValue" class="modal-mask">
    <div class="modal-box tg-bind-modal" role="dialog" aria-modal="true" aria-label="添加 Telegram">
      <button class="tg-close" type="button" aria-label="关闭" @click="close">
        <X :size="18" />
      </button>

      <div v-if="alreadyBound" class="tg-success">
        <div class="tg-success-icon">
          <Check :size="30" />
        </div>
        <h3>Telegram 已绑定</h3>
        <p>Telegram ID：{{ boundTelegramId }}</p>
        <p class="tg-hint">如需更换账号，可先解绑再重新绑定。</p>
        <div class="tg-actions">
          <!-- R37 P3-C1：解绑走纸色二次确认，不再用 window.confirm -->
          <button class="au-btn" type="button" :disabled="unbinding" @click="unbindConfirmOpen = true">
            解绑
          </button>
        </div>
      </div>

      <div v-else-if="loading" class="tg-loading" role="status" aria-label="正在加载">
        <p>正在加载…</p>
      </div>

      <div v-else class="tg-body">
        <h3>添加 Telegram</h3>
        <p class="tg-hint">验证当前身份和恢复邮箱，然后在 Telegram Bot 中完成绑定。</p>

        <!-- 无邮箱时：体部仅 danger 提示 -->
        <div v-if="!hasEmail" class="tg-danger">请先绑定邮箱，再添加 Telegram。</div>

        <!-- 验证通过后：成功提示（＋绑定码行，见脚本头注释） -->
        <template v-else-if="webVerified">
          <div class="tg-success-box">网页验证已完成。请在 Telegram 中完成绑定，然后返回本页刷新。</div>
          <template v-if="bindCode">
            <p class="tg-hint">
              在 Telegram 中给 <b>@{{ botUsername }}</b> 发送下面的 6 位数字
            </p>
            <div class="tg-code-row">
              <div class="tg-code">{{ bindCode }}</div>
              <AxCopyButton class="tg-copy" silent :text="bindCode" label="验证码" done-text="已复制" :icon-size="16" title="复制验证码" @copied="onCodeCopied">
                复制
              </AxCopyButton>
            </div>
          </template>
        </template>

        <!-- 网页验证表单：单步，无步骤条 -->
        <template v-else>
          <div v-if="passkeyVerified" class="tg-success-box">已通过 Passkey 验证当前登录身份</div>
          <div v-else class="tg-space">
            <div class="tg-tip">
              <ShieldCheck :size="16" aria-hidden="true" />
              <span>使用当前密码和动态验证码，或改用 Passkey 验证。</span>
            </div>
            <div class="tg-field">
              <label class="tg-label" for="tg-password">当前密码</label>
              <input id="tg-password" v-model="password" type="password" autocomplete="current-password" />
            </div>
            <div v-if="totpEnabled" class="tg-field">
              <label class="tg-label" for="tg-totp">动态验证码</label>
              <input id="tg-totp" v-model="totpCode" type="text" inputmode="numeric" autocomplete="one-time-code" maxlength="6" />
            </div>
            <button v-if="hasPasskey" type="button" class="tg-passkey-btn" :disabled="passkeyVerifying" @click="verifyWithPasskey">
              <Fingerprint :size="16" aria-hidden="true" />
              {{ passkeyVerifying ? '等待设备验证…' : '使用 Passkey 验证' }}
            </button>
          </div>

          <!-- 恢复邮箱盒 -->
          <div class="tg-email-box">
            <span class="tg-label">验证恢复邮箱</span>
            <button type="button" class="tg-send-btn" :disabled="sending" @click="sendEmailCode">
              {{ sending ? '发送中…' : emailSent ? '重新发送验证码' : '发送邮箱验证码' }}
            </button>
            <div class="tg-field">
              <label class="tg-label" for="tg-email-code">邮箱验证码</label>
              <input
                id="tg-email-code"
                :value="emailCode"
                type="text"
                inputmode="text"
                autocomplete="one-time-code"
                maxlength="12"
                @input="emailCode = normalizeEmailCode(($event.target as HTMLInputElement).value)"
              />
            </div>
          </div>

          <div v-if="verifyError" class="tg-error">{{ verifyError }}</div>
        </template>

        <div class="tg-actions">
          <button
            v-if="webVerified"
            class="au-btn au-btn-primary tg-main-btn"
            type="button"
            :disabled="!botUsername"
            @click="openTelegram"
          >
            打开 Telegram
            <ExternalLink :size="16" aria-hidden="true" />
          </button>
          <button
            v-else-if="hasEmail"
            class="au-btn au-btn-primary tg-main-btn"
            type="button"
            :disabled="verifying"
            @click="submitVerify"
          >
            {{ verifying ? '验证中…' : '验证并继续' }}
          </button>
          <button v-else class="au-btn tg-main-btn" type="button" @click="close">
            关闭
          </button>
        </div>
      </div>

      <!-- R37 P3-C1：解绑二次确认（通用 Modal；原 content-class="paper-confirm"
           全站无任何定义、是空挂，2026-11-15 弹窗收尾批摘除） -->
      <Modal v-model="unbindConfirmOpen" size="sm">
        <template #header>
          <h3 class="modal-title">解绑 Telegram</h3>
        </template>
        <p class="tg-confirm-text">确定要解绑 Telegram 吗？解绑后部分功能将受限。</p>
        <template #footer>
          <button class="au-btn" type="button" @click="unbindConfirmOpen = false">再想想</button>
          <button class="au-btn au-btn-primary" type="button" :disabled="unbinding" @click="confirmUnbind">
            {{ unbinding ? '解绑中…' : '确定解绑' }}
          </button>
        </template>
      </Modal>
    </div>
  </div>
</template>

<style scoped>
.modal-mask {
  position: fixed;
  inset: 0;
  z-index: 100;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--modal-scrim-dark);
}

.modal-box {
  position: relative;
  width: min(420px, calc(100vw - 32px));
  padding: 28px 24px 24px;
  border-radius: var(--paper-r-xl, 16px);
  /* 面板实色（2026-11-18 用户亲令）：底用实色面，令牌
     styles/modal-glass.css（--modal-glass-bg 现引实色 surface，
     深浅随 data-theme）、去 backdrop 与内高光；
     尺寸/圆角/内边距不动。 */
  background: var(--modal-glass-bg);
  border: 1px solid var(--modal-glass-edge);
  box-shadow: var(--modal-glass-shadow);
  color: var(--text-primary, #ececf1);
}

.tg-close {
  position: absolute;
  top: 12px;
  right: 12px;
  display: flex;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 32px;
  border: none;
  border-radius: var(--paper-r-sm, 8px);
  background: transparent;
  color: var(--text-secondary, #9a9ab0);
  cursor: pointer;
  transition: background 0.15s, color 0.15s;
}

/* R32：触点扩到 44px（视觉 32px 不变，::after 透明扩展——R30 .login-btn 先例） */
.tg-close::after {
  content: "";
  position: absolute;
  top: -6px;
  right: -6px;
  bottom: -6px;
  left: -6px;
}

.tg-close:hover {
  background: var(--au-surface-2, rgba(255, 255, 255, 0.06));
  color: var(--text-primary, #ececf1);
}

.tg-body h3,
.tg-success h3 {
  margin: 0 0 8px;
  font-size: 18px;
  font-weight: 600;
}

.tg-hint {
  margin: 0 0 18px;
  font-size: 14px;
  line-height: 1.6;
  color: var(--text-secondary, #9a9ab0);
}

.tg-hint b {
  color: var(--au-primary, #7c5cff);
  font-weight: 600;
}

/* 网页验证表单：字段组间距 16px（量测 §8.3 space-y-4） */
.tg-space {
  display: flex;
  flex-direction: column;
  gap: 16px;
  margin-bottom: 16px;
}
.tg-tip {
  display: flex;
  align-items: flex-start;
  gap: 12px;
  padding: 12px 14px;
  border-radius: 12px;
  border: 1px solid var(--au-border, rgba(255, 255, 255, 0.1));
  background: rgba(255, 255, 255, 0.04);
  font-size: 14px;
  line-height: 1.43;
  color: var(--text-secondary, #9a9ab0);
}
.tg-tip svg { flex: none; margin-top: 2px; }
.tg-field { display: flex; flex-direction: column; gap: 8px; }
.tg-label {
  font-size: 13px;
  font-weight: 500;
  color: var(--text-primary, #ececf1);
}
.tg-field input {
  width: 100%;
  height: 44px;
  padding: 0 14px;
  border-radius: 12px;
  border: 1px solid var(--au-border, rgba(255, 255, 255, 0.1));
  background: var(--au-bg, rgba(0, 0, 0, 0.3));
  color: var(--text-primary, #ececf1);
  font-size: 16px;
  outline: none;
  box-sizing: border-box;
}
.tg-field input:focus { border-color: var(--au-primary, #7c5cff); }
/* Passkey 替代验证：outline 钮 h-11 整宽 */
.tg-passkey-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  width: 100%;
  height: 44px;
  padding: 0 16px;
  border-radius: 999px;
  border: 1px solid var(--au-border, rgba(255, 255, 255, 0.12));
  background: transparent;
  color: var(--text-primary, #ececf1);
  font-size: 14px;
  font-weight: 500;
  cursor: pointer;
}
.tg-passkey-btn:disabled { opacity: 0.5; cursor: not-allowed; }
/* 恢复邮箱盒：圆角 12px、内边距 16px、组内间距 12px */
.tg-email-box {
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 16px;
  border-radius: 12px;
  border: 1px solid var(--au-border, rgba(255, 255, 255, 0.1));
  background: rgba(255, 255, 255, 0.04);
}
.tg-send-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 100%;
  height: 40px;
  padding: 0 16px;
  border-radius: 999px;
  border: 1px solid var(--au-border, rgba(255, 255, 255, 0.12));
  background: transparent;
  color: var(--text-primary, #ececf1);
  font-size: 14px;
  font-weight: 500;
  cursor: pointer;
}
.tg-send-btn:disabled { opacity: 0.5; cursor: not-allowed; }
/* 成功提示（success tone）与 danger 提示 */
.tg-success-box {
  margin-bottom: 16px;
  padding: 10px 12px;
  border-radius: 10px;
  background: rgba(61, 220, 151, 0.1);
  border: 1px solid rgba(61, 220, 151, 0.3);
  font-size: 13px;
  line-height: 1.5;
  color: var(--au-success, #3ddc97);
}
.tg-danger {
  margin-bottom: 16px;
  padding: 10px 12px;
  border-radius: 10px;
  background: rgba(255, 92, 108, 0.1);
  border: 1px solid rgba(255, 92, 108, 0.3);
  font-size: 13px;
  line-height: 1.5;
  color: var(--au-danger, #ff5c6c);
}

.tg-code-row {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 12px;
}

.tg-code {
  flex: 1;
  padding: 14px 16px;
  border-radius: var(--paper-r-lg, 12px);
  background: var(--au-bg, rgba(0, 0, 0, 0.3));
  border: 1px dashed var(--au-border, rgba(255, 255, 255, 0.12));
  font-family: ui-monospace, 'SF Mono', Menlo, Consolas, monospace;
  font-size: 30px;
  font-weight: 700;
  letter-spacing: 8px;
  text-align: center;
  color: var(--au-primary, #7c5cff);
}

.tg-copy {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 10px 12px;
  border: 1px solid var(--au-border, rgba(255, 255, 255, 0.1));
  border-radius: var(--paper-r-md, 10px);
  background: transparent;
  color: var(--text-secondary, #9a9ab0);
  font-size: 13px;
  cursor: pointer;
  transition: color 0.15s, border-color 0.15s;
}

.tg-copy:hover {
  color: var(--text-primary, #ececf1);
  border-color: var(--au-primary, #7c5cff);
}

.tg-error {
  margin-bottom: 16px;
  padding: 10px 12px;
  border-radius: var(--paper-r-md, 10px);
  background: rgba(255, 92, 108, 0.1);
  border: 1px solid rgba(255, 92, 108, 0.3);
  font-size: 13px;
  line-height: 1.5;
  color: var(--au-danger, #ff5c6c);
}

.tg-actions {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
/* 脚主钮 min-w-36（144px），居右（旧版纵向操作组改为横向脚部时保留主钮最小宽） */
.tg-main-btn {
  min-width: 144px;
  align-self: flex-end;
}

.tg-loading,
.tg-success {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 12px;
  padding: 24px 0 8px;
  text-align: center;
}

.tg-loading p,
.tg-success p {
  margin: 0;
  font-size: 14px;
  color: var(--text-secondary, #9a9ab0);
}

.tg-success-icon {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 64px;
  height: 64px;
  border-radius: var(--paper-r-full, 50%);
  background: rgba(61, 220, 151, 0.12);
  color: var(--au-success, #3ddc97);
}

/* R37 P3-C1：纸色确认层正文（Modal Teleport 到 body，纸色 token 走字面量 fallback） */
.tg-confirm-text {
  font-size: 14px;
  line-height: 1.9;
  color: var(--ink, #2A2620);
  margin: 0;
}
</style>
