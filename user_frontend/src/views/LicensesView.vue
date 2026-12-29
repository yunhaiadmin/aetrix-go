<template>
  <main class="licenses-page">
    <div class="licenses-inner">
      <p class="au-eyebrow licenses-eyebrow">Aetrix</p>
      <h1 class="licenses-title">开源许可</h1>
      <p class="licenses-note">
        本站网页播放器在浏览器无法硬解某个编码时，会用本站自编的 LGPL 解码器（WebAssembly）在网页内软解兜底；另在开启无损重封装播放时使用 mediabunny（MPL-2.0）把远程 MKV/TS 无损封装为浏览器可硬解的 fMP4，并按需加载其官方音频解码扩展 @mediabunny/ac3、@mediabunny/dts、@mediabunny/truehd（均 MPL-2.0，内含 FFmpeg LGPL-2.1+ WebAssembly）把浏览器解不了的 AC-3/E-AC-3、DTS、TrueHD 音轨解码转码后封装播放。相关第三方许可说明与许可全文见下方链接。
      </p>
      <ul class="licenses-list">
        <li>
          <a href="/wasm/THIRD-PARTY-LICENSES.txt" target="_blank" rel="noopener">第三方许可说明（WebAssembly 解码器）</a>
        </li>
        <li>
          <a href="/wasm/COPYING.LGPLv3" target="_blank" rel="noopener">LGPLv3 全文</a>
        </li>
        <li>
          <a href="/licenses/THIRD-PARTY-NOTICES.txt" target="_blank" rel="noopener">第三方许可说明（网页播放器媒体库 · mediabunny 及音频扩展 MPL-2.0）</a>
        </li>
        <li>
          <a href="/licenses/mediabunny-MPL-2.0.txt" target="_blank" rel="noopener">MPL-2.0 全文（mediabunny、@mediabunny/ac3、@mediabunny/dts、@mediabunny/truehd）</a>
        </li>
        <li>
          <a href="/licenses/mediabunny-audio-ffmpeg-LICENSE.md" target="_blank" rel="noopener">FFmpeg 许可说明（音频扩展内嵌 WebAssembly · LGPL-2.1+）</a>
        </li>
        <li>
          <a href="/licenses/mediabunny-audio-ffmpeg-LGPL-2.1.txt" target="_blank" rel="noopener">LGPL-2.1 全文（FFmpeg）</a>
        </li>
      </ul>
    </div>
  </main>
</template>

<style scoped>
/* 文档面排版与 PrivacyView 同口径（说明书 §2.12 文章卡）：
   缺省深色面、html[data-theme='light'] 换浅，只引用 --ax-* 令牌。 */
.licenses-page {
  min-height: 100vh;
  min-height: 100dvh;
  display: flex;
  justify-content: center;
  align-items: flex-start;
  padding: 64px 16px calc(48px + var(--au-dock-space));
  background: var(--ax-d-bg);
  color: var(--ax-d-text);
  font-family: var(--ax-font-sans);
}

.licenses-inner {
  width: 100%;
  max-width: var(--ax-doc-article-w);
  background: var(--ax-d-surface);
  border: 1px solid var(--ax-d-border);
  border-radius: var(--ax-radius-doc);
  padding: 48px;
}

.licenses-eyebrow {
  margin: 0 0 16px;
  font-size: var(--ax-fs-aux-sm);
  font-weight: var(--ax-fw-semibold);
  letter-spacing: var(--ax-ls-eyebrow);
  text-transform: uppercase;
  color: var(--ax-d-text-2);
}

.licenses-title {
  margin: 0 0 16px;
  font-size: var(--ax-fs-h2);
  font-weight: var(--ax-fw-extrabold);
  line-height: 1.2;
}

.licenses-note {
  margin: 0 0 28px;
  font-size: var(--ax-fs-lead);
  line-height: var(--ax-lh-doc);
  color: var(--ax-d-text-2);
}

.licenses-list {
  margin: 0;
  padding-left: 24px;
  display: flex;
  flex-direction: column;
  gap: 16px;
  font-size: var(--ax-fs-body);
  line-height: var(--ax-lh-doc);
}

.licenses-list li::marker {
  color: var(--ax-d-text-3);
}

.licenses-list a {
  color: inherit;
  text-decoration: underline;
  text-underline-offset: 3px;
}

.licenses-list a:hover {
  opacity: 0.8;
}

/* 浅色文档面：跟随用户外观（html[data-theme='light']） */
html[data-theme='light'] .licenses-page {
  background: var(--ax-l-bg);
  color: var(--ax-l-text);
}

html[data-theme='light'] .licenses-inner {
  background: var(--ax-l-surface);
  border-color: var(--ax-l-border);
  box-shadow: var(--ax-shadow-card-l);
}

html[data-theme='light'] .licenses-eyebrow {
  color: var(--ax-l-text-2);
}

html[data-theme='light'] .licenses-note {
  color: var(--ax-l-text-2);
}

html[data-theme='light'] .licenses-list li::marker {
  color: var(--ax-l-text-3);
}

@media (max-width: 640px) {
  .licenses-page {
    padding: 24px 12px calc(32px + var(--au-dock-space));
  }

  .licenses-inner {
    padding: 28px 20px;
  }

  .licenses-title {
    font-size: 32px;
  }
}
</style>
