<template>
  <div class="pc-entry api-keys-panel">
    <!-- 组头创建胶囊（活跃会话组）：点开展开创建表单与已有 Key 列表 -->
    <div class="ak-head">
      <button
        type="button"
        class="ak-capsule"
        :aria-expanded="panelOpen"
        @click="panelOpen = !panelOpen"
      >
        <KeyRound :size="15" aria-hidden="true" /> 创建 API Key
      </button>
      <span class="ak-count">{{ apiKeys.length }} 个</span>
    </div>
    <div v-if="panelOpen" class="sec-block">
      <div v-for="k in apiKeys" :key="k.id" class="sec-row">
        <div class="sec-main">
          <span class="sec-name">{{ k.name }}</span>
          <span class="sec-meta">
            创建 {{ fmtDate(k.created_at) }} · 到期 {{ fmtDate(k.expires_at) }}
            <template v-if="k.last_used_at"> · 最近使用 {{ fmtDate(k.last_used_at) }}</template>
            <template v-else> · 未使用</template>
          </span>
        </div>
        <button
          type="button"
          class="sec-remove"
          :class="{ confirming: pendingKeyDelete === k.id }"
          :disabled="busy"
          @click="revokeApiKey(k)"
        >
          {{ pendingKeyDelete === k.id ? '确认撤销' : '撤销' }}
        </button>
      </div>

      <!-- 已创建态（量测 §8.8）：成功提示＋warning＋令牌盒＋复制＋我已安全保存 -->
      <div v-if="newKeyPlaintext" class="ak-created">
        <p class="ak-success">API Key 已创建</p>
        <p class="ak-warning">请立即保存此 API Key。关闭窗口后将无法再次查看完整内容。</p>
        <div class="ak-token-box">
          <code class="ak-token">{{ newKeyPlaintext }}</code>
          <AxCopyButton class="v4-mini-btn" silent :text="newKeyPlaintext" label="API Key" done-text="已复制" @copied="onKeyCopied">复制</AxCopyButton>
        </div>
        <div class="ak-created-foot">
          <button type="button" class="v4-mini-btn ak-save-btn" @click="newKeyPlaintext = ''">我已安全保存</button>
        </div>
      </div>

      <!-- 门禁（量测 §8.8 三档）：未满足前置时只显示红色 danger 提示，
           无输入字段、无确认按钮；满足前置时进创建 -->
      <template v-else>
        <p v-if="!hasEmail" class="ak-danger">请先绑定邮箱，才能创建 API Key。</p>
        <p v-else-if="!apiKeyCanCreate" class="ak-danger">请先绑定动态验证码或 Passkey，再创建 API Key。</p>
        <div v-else class="ak-create">
          <label class="ak-field-label" for="ak-name">API Key 名称</label>
          <input
            id="ak-name"
            v-model="newKeyName"
            class="sec-input"
            maxlength="64"
            placeholder="例如：家庭自动化"
          />
          <p class="ak-helper">使用容易识别的名称，便于稍后单独撤销</p>
          <p class="ak-info">创建后权限与当前平台账号一致，并在一年后自动失效。</p>
          <div class="ak-create-foot">
            <button type="button" class="v4-mini-btn ak-create-btn" :disabled="busy" @click="createApiKey">
              {{ busy ? '创建中…' : '创建 API Key' }}
            </button>
          </div>
        </div>
      </template>
      <p v-if="apiKeyError" class="sec-err">{{ apiKeyError }}</p>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * 平台 API Key 面板：自原 SecurityTrioPanel 拆分（2026-11-18 分组对齐
 * 批），按友站形态移入设置页「活跃会话」组——组头胶囊钮「创建 API
 * Key」；创建前置（须先启用动态验证码或 Passkey）、有效期、一次性
 * 明文展示与撤销两步确认等口径原样保留，行为不变（前置门槛保留与否
 * 随活跃会话数据模型 G-60 一并定，本批不动）。
 * overview 数据与 Totp/Passkeys 面板共享（useSecurityOverview）。
 */
import { computed, onMounted, ref } from 'vue'
import { KeyRound } from 'lucide-vue-next'
import { securityApi, type PlatformApiKeyItem } from '@/api/security'
import { useToast } from '@/composables/useToast'
import AxCopyButton from '@/components/ax/AxCopyButton.vue'
import { humanizeError } from '@/composables/usePanelApi'
import { fmtSecurityDate as fmtDate, useSecurityOverview } from './useSecurityOverview'

const toast = useToast()
const { overview, busy, loadOverview } = useSecurityOverview()

const apiKeys = computed<PlatformApiKeyItem[]>(() => overview.value?.api_keys.items ?? [])
const apiKeyCanCreate = computed(() => overview.value?.api_keys.can_create ?? false)
// 门禁分档（量测 §8.8）：后端 overview 已下发 has_recovery_email；
// 字段缺失（旧部署）时按有邮箱处理，只落强因子档，不误报无邮箱档。
const hasEmail = computed(() => overview.value?.has_recovery_email !== false)

// 默认折叠：友站首屏只露创建胶囊（S-2），点开展开 Key 列表与创建表单；
// 此前默认展开（拆分前 Key 列表与创建表单常显），现按友站收起。
const panelOpen = ref(false)
const newKeyName = ref('')
const newKeyPlaintext = ref('')
const apiKeyError = ref('')
const pendingKeyDelete = ref<number | null>(null)

async function createApiKey() {
  if (busy.value) return
  busy.value = true
  apiKeyError.value = ''
  try {
    const res = await securityApi.apiKeyCreate(newKeyName.value.trim() || '未命名')
    newKeyPlaintext.value = res.plaintext
    newKeyName.value = ''
    await loadOverview()
  } catch (e) {
    apiKeyError.value = humanizeError(e)
  } finally {
    busy.value = false
  }
}

function onKeyCopied(ok: boolean) {
  // 复制 toast exactly「API Key 已复制」（不用通用复制句式）
  if (ok) toast.success('API Key 已复制')
  else toast.error('复制失败，请手动选中复制')
}

async function revokeApiKey(k: PlatformApiKeyItem) {
  if (busy.value) return
  if (pendingKeyDelete.value !== k.id) {
    pendingKeyDelete.value = k.id
    window.setTimeout(() => {
      if (pendingKeyDelete.value === k.id) pendingKeyDelete.value = null
    }, 4000)
    return
  }
  pendingKeyDelete.value = null
  busy.value = true
  try {
    await securityApi.apiKeyDelete(k.id)
    toast.success('API Key 已撤销')
    await loadOverview()
  } catch (e) {
    apiKeyError.value = humanizeError(e)
  } finally {
    busy.value = false
  }
}

onMounted(() => {
  void loadOverview()
})
</script>

<style scoped>
.ak-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 12px 2px 4px;
}
.ak-capsule {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  min-height: 36px;
  padding: 0 16px;
  border-radius: var(--ax-radius-pill);
  border: var(--ax-border-w) solid var(--ax-l-border);
  background: var(--ax-l-surface);
  color: var(--ax-l-text);
  font-size: var(--ax-fs-caption);
  font-weight: var(--ax-fw-medium);
  white-space: nowrap;
  cursor: pointer;
}
.ak-count {
  font-size: var(--ax-fs-caption);
  color: var(--ax-l-text-2);
  font-variant-numeric: tabular-nums;
}
.sec-block { padding: 6px 14px 14px; }
/* 门禁 danger 提示（量测 §8.8）：只显示本行，无输入字段、无确认按钮 */
.ak-danger {
  margin: 10px 0;
  padding: 10px 12px;
  border-radius: 8px;
  border: 1px solid rgba(255, 92, 108, 0.3);
  background: rgba(255, 92, 108, 0.08);
  color: var(--red);
  font-size: 13px;
  line-height: 1.6;
}
/* 已创建态（量测 §8.8） */
.ak-created { margin: 10px 0; }
.ak-success {
  margin: 0 0 8px;
  padding: 10px 12px;
  border-radius: 8px;
  border: 1px solid rgba(61, 220, 151, 0.3);
  background: rgba(61, 220, 151, 0.08);
  color: var(--au-success, #3ddc97);
  font-size: 13px;
  line-height: 1.6;
}
.ak-warning {
  margin: 0 0 10px;
  padding: 10px 12px;
  border-radius: 8px;
  border: 1px solid rgba(245, 193, 101, 0.35);
  background: rgba(245, 193, 101, 0.08);
  color: var(--au-warning, #b97f1e);
  font-size: 13px;
  line-height: 1.6;
}
.ak-token-box {
  display: flex;
  align-items: flex-start;
  gap: 12px;
  padding: 16px;
  border-radius: 12px;
  border: 1px solid var(--line);
  background: var(--paper2);
}
.ak-token {
  flex: 1;
  min-width: 0;
  font-size: 14px;
  line-height: 1.7;
  word-break: break-all;
  color: var(--ink);
}
.ak-created-foot {
  display: flex;
  justify-content: flex-end;
  margin-top: 12px;
}
/* 创建表单（量测 §8.8） */
.ak-create { margin: 10px 0; }
.ak-create .sec-input { width: 100%; box-sizing: border-box; }
.ak-field-label {
  display: block;
  margin-bottom: 8px;
  font-size: 13px;
  font-weight: 500;
  color: var(--ink);
}
.ak-helper {
  margin: 6px 0 0;
  font-size: 12px;
  line-height: 1.33;
  color: var(--ink2);
}
.ak-info {
  margin: 12px 0 0;
  padding: 10px 12px;
  border-radius: 8px;
  border: 1px solid var(--line);
  background: var(--paper2);
  font-size: 13px;
  line-height: 1.6;
  color: var(--ink2);
}
.ak-create-foot {
  display: flex;
  justify-content: flex-end;
  margin-top: 12px;
}
.ak-create-btn, .ak-save-btn { min-width: 112px; justify-content: center; }
.sec-err {
  margin: 8px 0 0;
  font-size: 12.5px;
  line-height: 1.6;
  color: var(--red);
}
.sec-input {
  flex: 1;
  min-width: 180px;
  min-height: 40px;
  padding: 8px 12px;
  border: 1px solid var(--line);
  border-radius: var(--paper-r-sm, 8px);
  background: var(--paper-card);
  color: var(--ink);
  font: inherit;
  font-size: 14px;
}
.sec-row {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 0;
}
.sec-row + .sec-row { border-top: 1px solid var(--line); }
.sec-main {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
  flex: 1;
}
.sec-name {
  font-size: 14px;
  font-weight: 500;
  color: var(--ink);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.sec-meta {
  font-size: 12px;
  color: var(--ink2);
  font-variant-numeric: tabular-nums;
}
.sec-remove {
  flex-shrink: 0;
  padding: 10px;
  background: transparent;
  border: none;
  border-radius: var(--paper-r-sm, 8px);
  color: var(--ink2);
  font-size: 13px;
  white-space: nowrap;
  cursor: pointer;
}
.sec-remove.confirming { color: var(--red); font-weight: 600; }
.sec-remove:disabled { opacity: 0.5; cursor: not-allowed; }
.v4-mini-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 10px 14px;
  background: var(--paper2);
  border: 1px solid var(--line);
  border-radius: var(--paper-r-full, 999px);
  color: var(--ink);
  font-size: 13px;
  cursor: pointer;
}
.v4-mini-btn:disabled { opacity: 0.5; cursor: not-allowed; }
</style>
