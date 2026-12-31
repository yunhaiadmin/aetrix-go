<template>
  <div class="sv-page">
    <div class="sv-inner">
      <header class="sv-head">
        <h1 class="sv-title">客户端</h1>
        <p class="sv-sub">挑一款顺手的客户端，照步骤填好就能连上看片。</p>
      </header>

      <!-- 支持的客户端 + 配置步骤：共享面板（单一数据源 supportedClients.ts），
           静态内容，不依赖任何接口。锚点 #supported-clients / #client-setup 保持不变，
           供「Emby 线路」弹窗与新人指南直达。 -->
      <SupportedClientsPanel class="sv-clients" />
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * 客户端页（/server，路由路径保持不变）。
 * 2026-12-31 用户拍板彻底瘦身：砍掉服务器状态 / 任务 / 媒体库数量 / 入库趋势，
 * 只留清爽页头 + 「支持的客户端 + 配置步骤」共享面板；本页不再发起
 * /api/panel/server 请求。跨页锚点（#supported-clients / #client-setup）
 * 由路由 scrollBehavior 负责滚动（页面为静态内容，无接口落定后的高度漂移）。
 */
import SupportedClientsPanel from '@/components/panel/SupportedClientsPanel.vue'
import './server-view.css'
</script>

<style scoped>
/* 客户端页（ax 办事面）：本地主题令牌（--sv-*）定义在同目录 server-view.css
   （契约检查只认被引入的样式表，scoped 样式里的定义不作数）。 */
.sv-page {
  min-height: 100dvh;
  background: linear-gradient(180deg, #111213 0%, #09090b 100%);
  color: var(--sv-text);
  font-family: var(--ax-font-sans);
  -webkit-font-smoothing: antialiased;
}
.sv-inner {
  max-width: 760px;
  margin: 0 auto;
  /* 顶部安全区已由吸顶 AppHeader（高 56px + env(safe-area-inset-top)）占流垫付，
     这里只留常规间距；再叠一次 env 会在主屏幕 App 里多空出一条状态栏高度 */
  padding: 14px 20px 72px;
  box-sizing: border-box;
}
.sv-head { padding-bottom: 6px; }
.sv-title {
  margin: 0;
  font-family: var(--ax-font-sans);
  font-size: 32px;
  font-weight: var(--ax-fw-extrabold);
  letter-spacing: -0.01em;
  line-height: var(--ax-lh-tight);
}
.sv-sub { margin: 8px 0 0; font-size: 14px; color: var(--sv-text-2); }
.sv-clients {
  display: block;
  margin-top: 22px;
}

/* 浅色覆盖：跟随用户外观（html[data-theme='light']） */
html[data-theme='light'] .sv-page {
  background: linear-gradient(180deg, #f8f8f9 0%, #f1f2f3 100%);
}

/* 手机端底部留白回收：旧底栏已移除，只留舒适的基础底部内距 + iOS 安全区 */
@media (max-width: 768px) {
  .sv-inner {
    padding: 14px 16px calc(24px + env(safe-area-inset-bottom, 0px));
  }
}
</style>
