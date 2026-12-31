<template>
  <div class="sc-panel">
    <!-- 支持的客户端：分平台 Tab + 毛玻璃卡片 -->
    <section id="supported-clients" class="sc-block" aria-labelledby="sc-clients-title">
      <div class="sc-block__head">
        <h2 id="sc-clients-title" class="sc-title">支持的客户端</h2>
        <p class="sc-sub">
          按你的设备挑一个，点按钮直达官方下载。装好后照下面「配置步骤」填上线路地址和账号就能连上。
        </p>
      </div>

      <div class="sc-tabs" role="tablist" aria-label="按平台筛选客户端">
        <button
          v-for="t in CLIENT_TABS"
          :key="t.key"
          type="button"
          role="tab"
          class="sc-tab"
          :class="{ 'is-on': tab === t.key }"
          :aria-selected="tab === t.key"
          @click="tab = t.key"
        >
          {{ t.label }}
          <span class="sc-tab__count">{{ tabCounts[t.key] }}</span>
        </button>
      </div>

      <div class="sc-groups">
        <div v-for="g in groups" :key="g.key" class="sc-group">
          <h3 v-if="g.label" class="sc-group__title">
            {{ g.label }}<span class="sc-group__count">{{ g.clients.length }}</span>
          </h3>
          <div class="sc-grid">
            <article v-for="c in g.clients" :key="c.id" class="sc-card">
              <div class="sc-card__top">
                <span class="sc-glyph" aria-hidden="true">{{ glyphOf(c) }}</span>
                <div class="sc-card__id">
                  <h4 class="sc-card__name">{{ c.name }}</h4>
                  <div class="sc-card__badges">
                    <span class="sc-badge" :class="c.price === 'free' ? 'sc-badge--free' : 'sc-badge--paid'">
                      {{ c.price === 'free' ? '免费' : '付费' }}
                    </span>
                    <span v-if="c.group === 'cross'" class="sc-badge sc-badge--cross">跨平台</span>
                  </div>
                </div>
              </div>

              <p class="sc-card__plat">{{ c.platformLabel }}</p>
              <ul class="sc-card__hl">
                <li v-for="(h, i) in c.highlights" :key="i">{{ h }}</li>
              </ul>
              <p v-if="c.note" class="sc-note">{{ c.note }}</p>

              <div class="sc-card__links">
                <a
                  v-for="(l, i) in c.links"
                  :key="l.url"
                  class="sc-link"
                  :class="{ 'sc-link--primary': i === 0 }"
                  :href="l.url"
                  target="_blank"
                  rel="noopener noreferrer"
                >
                  {{ l.label }}
                  <ArrowUpRight :size="14" aria-hidden="true" />
                </a>
              </div>
            </article>
          </div>
        </div>
      </div>
    </section>

    <!-- 配置步骤：5 项字段卡 + 通用格式示意 + 3 条排查提示 -->
    <section id="client-setup" class="sc-block sc-block--setup" aria-labelledby="sc-setup-title">
      <div class="sc-block__head">
        <h2 id="sc-setup-title" class="sc-title">配置步骤</h2>
        <p class="sc-sub">装好客户端后，照下面几步填好就能连上本站。</p>
      </div>

      <ol class="sc-steps">
        <li v-for="(s, i) in CLIENT_SETUP_STEPS" :key="i" class="sc-step">
          <span class="sc-step__no" aria-hidden="true">{{ i + 1 }}</span>
          <p class="sc-step__text">{{ s }}</p>
        </li>
      </ol>

      <div class="sc-fields" role="table" aria-label="添加服务器时要填的 5 项信息">
        <div class="sc-fields__row sc-fields__row--head" role="row">
          <span role="columnheader">项目</span>
          <span role="columnheader">填写内容</span>
          <span role="columnheader">说明</span>
        </div>
        <div v-for="f in CLIENT_SETUP_FIELDS" :key="f.key" class="sc-fields__row" role="row">
          <span class="sc-fields__label" role="cell">{{ f.label }}</span>
          <span class="sc-fields__value" :class="{ 'is-mono': f.mono }" role="cell">{{ f.value }}</span>
          <span class="sc-fields__hint" role="cell">{{ f.hint }}</span>
        </div>
      </div>

      <div class="sc-example">
        <p class="sc-example__line">
          <span class="sc-example__tag">完整地址</span>
          <code class="sc-code">{{ CLIENT_SETUP_EXAMPLE.full }}</code>
        </p>
        <p class="sc-example__line">
          <span class="sc-example__tag">分开填</span>
          <code class="sc-code">协议 {{ CLIENT_SETUP_EXAMPLE.split.protocol }}</code>
          <code class="sc-code">地址 {{ CLIENT_SETUP_EXAMPLE.split.host }}</code>
          <code class="sc-code">端口 {{ CLIENT_SETUP_EXAMPLE.split.port }}</code>
        </p>
        <p class="sc-example__note">{{ CLIENT_SETUP_EXAMPLE.note }}</p>
      </div>

      <ul class="sc-tips">
        <li v-for="(t, i) in CLIENT_SETUP_TIPS" :key="i" class="sc-tip">{{ t }}</li>
      </ul>
    </section>
  </div>
</template>

<script setup lang="ts">
/**
 * SupportedClientsPanel —— 支持的客户端 + 配置步骤（共享面板，2026-12-31）
 *
 * 单一数据源：src/data/supportedClients.ts；唯一挂载点：
 * - 「新人指南」 src/views/game/NewbieGuideView.vue（#supported-clients / #client-setup）
 * 原独立「客户端」页 /server 已于 2026-12-31 删除（旧地址重定向到 /game/guide）。
 * 「Emby 线路」弹窗（ServerLinesSheet）里的「支持的客户端」「配置教程」也跳到这里。
 *
 * 样式：苹果风毛玻璃（半透底 + backdrop-filter + 内高光），深浅色跟随
 * html[data-theme='light']；全部 --sc-* 令牌定义在同目录 supported-clients.css
 * （设计令牌契约只认被引入的 .css）。
 */
import { computed, ref } from 'vue'
import { ArrowUpRight } from 'lucide-vue-next'
import {
  CLIENT_SETUP_EXAMPLE,
  CLIENT_SETUP_FIELDS,
  CLIENT_SETUP_STEPS,
  CLIENT_SETUP_TIPS,
  CLIENT_TABS,
  SUPPORTED_CLIENTS,
  clientsForTab,
  groupClientsForTab,
  type ClientTabKey,
  type SupportedClient,
} from '@/data/supportedClients'
import './supported-clients.css'

const tab = ref<ClientTabKey>('all')

const groups = computed(() => groupClientsForTab(SUPPORTED_CLIENTS, tab.value))

const tabCounts = computed<Record<ClientTabKey, number>>(() => {
  const out = {} as Record<ClientTabKey, number>
  for (const t of CLIENT_TABS) out[t.key] = clientsForTab(SUPPORTED_CLIENTS, t.key).length
  return out
})

function glyphOf(c: SupportedClient): string {
  return Array.from(c.name)[0] ?? 'A'
}
</script>

<style scoped>
.sc-panel {
  font-family: var(--ax-font-sans);
  color: var(--sc-text);
  -webkit-font-smoothing: antialiased;
}

/* 两个锚点：#supported-clients / #client-setup（弹窗入口跨页 hash 直达）。
   防遮挡：全局 html { scroll-padding-top } 让出吸顶顶栏全高（--utb-h 56px + 顶部安全区），
   两个区块再各留 12px 呼吸间距 scroll-margin-top，标题不会被顶栏盖住。
   （两段相加 = 顶栏高度 + 12px，不是双倍顶栏高度） */
#supported-clients,
#client-setup {
  scroll-margin-top: 12px;
}

.sc-block {
  position: relative;
  margin-top: 22px;
  padding: 22px 20px;
  border-radius: var(--ax-radius-card);
  border: 1px solid var(--sc-panel-border);
  background:
    radial-gradient(120% 90% at 8% 0%, var(--sc-panel-glow-1) 0%, transparent 55%),
    radial-gradient(100% 80% at 100% 100%, var(--sc-panel-glow-2) 0%, transparent 55%),
    var(--sc-panel-bg);
  backdrop-filter: var(--ax-glass-slab-filter);
  -webkit-backdrop-filter: var(--ax-glass-slab-filter);
  box-shadow: var(--ax-glass-slab-shadow);
  box-sizing: border-box;
  overflow: hidden;
}

.sc-block__head { margin-bottom: 16px; }
.sc-title {
  margin: 0;
  font-family: var(--ax-font-sans);
  font-size: 22px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.01em;
  line-height: 1.2;
  color: var(--sc-text);
}
.sc-sub {
  margin: 6px 0 0;
  font-size: 13px;
  line-height: 1.65;
  color: var(--sc-text-2);
}

/* ---------- Tab 栏：单行横滑，不挤压换行 ---------- */
.sc-tabs {
  display: flex;
  gap: 6px;
  overflow-x: auto;
  padding: 4px;
  border-radius: 999px;
  border: 1px solid var(--sc-tab-border);
  background: var(--sc-tab-bg);
  backdrop-filter: var(--ax-glass-filter);
  -webkit-backdrop-filter: var(--ax-glass-filter);
  -webkit-overflow-scrolling: touch;
  scrollbar-width: none;
  box-sizing: border-box;
  max-width: 100%;
}
.sc-tabs::-webkit-scrollbar { display: none; }
.sc-tab {
  flex: 1 0 auto;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  height: 34px;
  min-height: 34px;
  padding: 0 14px;
  border: none;
  border-radius: 999px;
  background: transparent;
  color: var(--sc-tab-text);
  font-family: inherit;
  font-size: 13px;
  font-weight: var(--ax-fw-semibold);
  white-space: nowrap;
  cursor: pointer;
  transition: background var(--ax-dur-base) var(--ax-ease-standard),
    color var(--ax-dur-base) var(--ax-ease-standard);
}
.sc-tab:hover { color: var(--sc-text); }
.sc-tab.is-on {
  background: var(--sc-tab-on-bg);
  color: var(--sc-tab-on-text);
  box-shadow: var(--ax-shadow-tab);
}
.sc-tab:focus-visible { outline: 2px solid var(--sc-focus); outline-offset: 2px; }
.sc-tab__count {
  font-size: 11px;
  font-weight: var(--ax-fw-semibold);
  opacity: 0.62;
}

/* ---------- 分组与卡片网格 ---------- */
.sc-groups { margin-top: 16px; }
.sc-group + .sc-group { margin-top: 22px; }
.sc-group__title {
  display: flex;
  align-items: center;
  gap: 8px;
  margin: 0 0 10px;
  font-family: var(--ax-font-sans);
  font-size: 14px;
  font-weight: var(--ax-fw-bold);
  color: var(--sc-text);
}
.sc-group__count {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 20px;
  height: 18px;
  padding: 0 6px;
  border-radius: 999px;
  background: var(--sc-chip-bg);
  color: var(--sc-chip-text);
  font-size: 11px;
  font-weight: var(--ax-fw-semibold);
}

.sc-grid {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 12px;
}
@media (min-width: 600px) {
  .sc-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}

/* 卡片：苹果风毛玻璃（半透底＋内高光＋柔影） */
.sc-card {
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 16px;
  border-radius: var(--ax-radius-card-sm);
  border: 1px solid var(--sc-card-border);
  background: var(--sc-card-bg);
  backdrop-filter: var(--ax-glass-pill-filter);
  -webkit-backdrop-filter: var(--ax-glass-pill-filter);
  box-shadow: inset 0 1px 0 var(--sc-card-hi), var(--sc-card-shadow);
  box-sizing: border-box;
  min-width: 0;
  transition: transform var(--ax-dur-base) var(--ax-ease-standard),
    border-color var(--ax-dur-base) var(--ax-ease-standard);
}
@media (hover: hover) {
  .sc-card:hover {
    transform: translateY(-1px);
    border-color: var(--sc-card-hi);
  }
}
@media (prefers-reduced-motion: reduce) {
  .sc-card { transition: none; }
  .sc-card:hover { transform: none; }
}

.sc-card__top {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}
.sc-glyph {
  flex: none;
  width: 38px;
  height: 38px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  border-radius: 11px;
  border: 1px solid var(--sc-card-border);
  background: linear-gradient(145deg, var(--sc-glyph-bg-1), var(--sc-glyph-bg-2));
  color: var(--sc-text);
  font-size: 17px;
  font-weight: var(--ax-fw-extrabold);
  line-height: 1;
}
.sc-card__id {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 5px;
}
.sc-card__name {
  margin: 0;
  font-family: var(--ax-font-sans);
  font-size: 16px;
  font-weight: var(--ax-fw-bold);
  line-height: 1.25;
  color: var(--sc-text);
  overflow-wrap: anywhere;
}
.sc-card__badges {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}
.sc-badge {
  display: inline-flex;
  align-items: center;
  height: 19px;
  padding: 0 8px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: var(--ax-fw-semibold);
  white-space: nowrap;
}
.sc-badge--free { background: var(--sc-badge-free-bg); color: var(--sc-badge-free-text); }
.sc-badge--paid { background: var(--sc-badge-paid-bg); color: var(--sc-badge-paid-text); }
.sc-badge--cross { background: var(--sc-badge-cross-bg); color: var(--sc-badge-cross-text); }

.sc-card__plat {
  margin: 0;
  font-size: 12px;
  line-height: 1.5;
  color: var(--sc-text-3);
  overflow-wrap: anywhere;
}
.sc-card__hl {
  margin: 0;
  padding: 0;
  list-style: none;
  display: flex;
  flex-direction: column;
  gap: 3px;
  font-size: 13px;
  line-height: 1.55;
  color: var(--sc-text-2);
}
.sc-card__hl li {
  position: relative;
  padding-left: 12px;
}
.sc-card__hl li::before {
  content: "";
  position: absolute;
  left: 1px;
  top: 0.62em;
  width: 4px;
  height: 4px;
  border-radius: 50%;
  background: var(--sc-text-3);
}

.sc-note {
  margin: 0;
  padding: 6px 9px;
  border-radius: 9px;
  border: 1px solid var(--sc-note-border);
  background: var(--sc-note-bg);
  color: var(--sc-note-text);
  font-size: 12px;
  line-height: 1.45;
}

.sc-card__links {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin-top: auto;
  padding-top: 2px;
}
.sc-link {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 4px;
  height: 34px;
  min-height: 34px;
  padding: 0 14px;
  border-radius: 999px;
  border: 1px solid var(--sc-link-border);
  background: var(--sc-link-bg);
  color: var(--sc-link-text);
  font-size: 13px;
  font-weight: var(--ax-fw-semibold);
  text-decoration: none;
  white-space: nowrap;
  transition: background var(--ax-dur-base) var(--ax-ease-standard);
}
.sc-link:hover { background: var(--sc-link-bg-hover); }
.sc-link--primary {
  background: var(--sc-link-primary-bg);
  border-color: transparent;
  color: var(--sc-link-primary-text);
}
.sc-link--primary:hover { background: var(--sc-link-primary-bg-hover); }
.sc-link:focus-visible { outline: 2px solid var(--sc-focus); outline-offset: 2px; }
.sc-link:active { transform: scale(var(--ax-press-scale)); }

/* ---------- 配置步骤 ---------- */
.sc-steps {
  margin: 0;
  padding: 0;
  list-style: none;
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.sc-step {
  display: flex;
  align-items: flex-start;
  gap: 10px;
}
.sc-step__no {
  flex: none;
  width: 22px;
  height: 22px;
  margin-top: 1px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  border-radius: 50%;
  background: var(--sc-step-no-bg);
  color: var(--sc-text);
  font-size: 12px;
  font-weight: var(--ax-fw-bold);
}
.sc-step__text {
  margin: 0;
  font-size: 13px;
  line-height: 1.65;
  color: var(--sc-text-2);
}

/* 5 项字段卡：桌面三列小表，手机纵向字段卡 */
.sc-fields {
  margin-top: 16px;
  border-radius: var(--ax-radius-base);
  border: 1px solid var(--sc-divider);
  overflow: hidden;
}
.sc-fields__row {
  display: grid;
  grid-template-columns: 96px minmax(0, 1fr) minmax(0, 1.25fr);
  gap: 10px;
  align-items: center;
  padding: 10px 12px;
  background: var(--sc-row-bg);
  border-top: 1px solid var(--sc-divider);
  font-size: 13px;
  line-height: 1.5;
  box-sizing: border-box;
}
.sc-fields__row--head {
  border-top: none;
  background: transparent;
  font-size: 12px;
  font-weight: var(--ax-fw-semibold);
  color: var(--sc-text-3);
}
.sc-fields__label {
  font-weight: var(--ax-fw-semibold);
  color: var(--sc-text);
}
.sc-fields__value {
  color: var(--sc-text);
  font-weight: var(--ax-fw-medium);
  overflow-wrap: anywhere;
}
.sc-fields__value.is-mono { font-family: var(--ax-font-mono); }
.sc-fields__hint {
  font-size: 12px;
  color: var(--sc-text-2);
  overflow-wrap: anywhere;
}
@media (max-width: 560px) {
  .sc-fields__row--head { display: none; }
  .sc-fields__row {
    grid-template-columns: minmax(0, 1fr);
    gap: 3px;
    align-items: start;
  }
  .sc-fields__row:first-child { border-top: none; }
}

.sc-example {
  margin-top: 14px;
  padding: 12px 14px;
  border-radius: var(--ax-radius-base);
  border: 1px solid var(--sc-divider);
  background: var(--sc-row-bg);
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.sc-example__line {
  margin: 0;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}
.sc-example__tag {
  font-size: 12px;
  font-weight: var(--ax-fw-semibold);
  color: var(--sc-text-2);
}
.sc-code {
  display: inline-block;
  padding: 3px 8px;
  border-radius: 7px;
  background: var(--sc-code-bg);
  color: var(--sc-code-text);
  font-family: var(--ax-font-mono);
  font-size: 12px;
  line-height: 1.5;
  overflow-wrap: anywhere;
}
.sc-example__note {
  margin: 0;
  font-size: 12px;
  line-height: 1.55;
  color: var(--sc-text-3);
}

.sc-tips {
  margin: 14px 0 0;
  padding: 0;
  list-style: none;
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.sc-tip {
  position: relative;
  padding-left: 14px;
  font-size: 13px;
  line-height: 1.55;
  color: var(--sc-text-2);
}
.sc-tip::before {
  content: "";
  position: absolute;
  left: 2px;
  top: 0.62em;
  width: 4px;
  height: 4px;
  border-radius: 50%;
  background: var(--sc-text-3);
}

@media (max-width: 480px) {
  .sc-block { padding: 18px 14px; }
  .sc-title { font-size: 20px; }
  /* 390px 窄屏：5 个页签收紧后一屏排下，不挤不换行（更窄时仍可横滑） */
  .sc-tabs { gap: 2px; padding: 3px; }
  .sc-tab {
    padding: 0 8px;
    gap: 4px;
    height: 32px;
    min-height: 32px;
    font-size: 12px;
  }
  .sc-tab__count { font-size: 10px; }
}
</style>
