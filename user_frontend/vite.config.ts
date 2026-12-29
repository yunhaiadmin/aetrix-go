import { fileURLToPath, URL } from 'node:url'
import { readFileSync } from 'node:fs'
import { defineConfig, type Plugin } from 'vite'
import vue from '@vitejs/plugin-vue'

// 命名断点（home-refactor §3.2）：单一真源是 src/styles/aurora.css 顶部的 @custom-media 定义。
// postcss-custom-media v11+ 移除了 importFrom（跨文件共享定义），这里在构建期把定义
// 前置到每个样式模块（含 Vue SFC 的 <style>），插件再展开成真实 px（preserve: false，
// 输出里不留 @custom-media）。组件内写法统一为 @media (--au-bp-md) { … }。
const AURORA_CSS = readFileSync(new URL('./src/styles/aurora.css', import.meta.url), 'utf8')
const AU_CUSTOM_MEDIA =
  AURORA_CSS.match(/@custom-media\s+--[a-z0-9-]+\s*\([^;]+;/g)?.join('\n') ?? ''

function auCustomMedia(): Plugin {
  return {
    name: 'au-custom-media',
    enforce: 'pre',
    transform(code, id) {
      const isStyle =
        id.endsWith('.css') || (id.includes('.vue') && id.includes('type=style'))
      if (!isStyle || id.includes('node_modules')) return null
      // 已有定义的（如 aurora.css 自己）不重复前置
      if (code.includes('@custom-media --au-bp-')) return null
      return { code: `${AU_CUSTOM_MEDIA}\n${code}`, map: null }
    },
  }
}

// 构建标识（版本守卫）：优先 CI 传入的提交 SHA（BUILD_ID / VITE_BUILD_ID /
// GITHUB_SHA / GIT_COMMIT 任一有值即可），取不到用构建时间戳。经
// transformIndexHtml 写进 index.html 的 <meta name="build-id">，运行时
// utils/versionGuard 读 document 的 meta 与服务器上的壳比对——长开的
// 标签页跑旧构建时据此提示刷新（2026-11-18 事故：旧标签页留着已删的
// 入口、旧 CSS chunk 已被新部署替换）。每次构建都必须得到新值，所以
// 兜底用构建时刻，不用包版本之类的常量。
function resolveBuildId(): string {
  return (
    process.env.BUILD_ID ||
    process.env.VITE_BUILD_ID ||
    process.env.GITHUB_SHA ||
    process.env.GIT_COMMIT ||
    new Date().toISOString()
  )
}

function buildId(): Plugin {
  const id = resolveBuildId()
  return {
    name: 'build-id',
    transformIndexHtml(html) {
      return html.replace(/%BUILD_ID%/g, () => id)
    },
  }
}

// 生产环境禁用 DevTools
const isProduction = process.env.NODE_ENV === 'production'
export default defineConfig({
  plugins: [
    auCustomMedia(),
    buildId(),
    vue(),
  ].filter(Boolean),
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url))
    },
  },
  build: {
    // 目标浏览器
    target: 'es2015',
    // 启用 CSS 代码分割
    cssCodeSplit: true,
    // chunk 大小警告限制提高到 100KB
    chunkSizeWarningLimit: 100,
    // 使用 esbuild 压缩（生产环境移除 console/debugger）
    minify: 'esbuild',
    // Rollup 配置
    rollupOptions: {
      output: {
        // 手动分包策略
        manualChunks: (id) => {
          // Vite 动态 import 预加载助手（虚拟模块）：所有懒加载 chunk 共享的小运行时。
          // 不显式收口时 Rollup 会把它塞进第一个手动分包（media-audio-ac3），入口与
          // WebPlayerView 就变成静态依赖 1.1MB 的音频扩展，首屏被拖下来（预算守卫实测
          // 2026-12-29：index.html modulepreload 出现 media-remux / media-audio-ac3）。
          // 归到已在首屏的 vue-vendor 里：入口与各扩展静态依赖的仍是首屏块，媒体块
          // 保持纯动态加载，首屏 JS 仅多 16 B 的模块包装开销（204,669 → 204,685）。
          if (id.includes('vite/preload-helper')) {
            return 'vue-vendor'
          }
          // node_modules 包
          if (id.includes('node_modules')) {
            // Vue 核心
            if (id.includes('vue/') || id.includes('@vue/') || id.includes('pinia/') || id.includes('vue-router/')) {
              return 'vue-vendor'
            }
            // 图标库
            if (id.includes('lucide-vue-next')) {
              return 'icons'
            }
            // 软解播放器（@libmedia/avplayer）不许进打包：它是 webpack
            // 构建，rollup 重打包会打断其内部 Worker 启动代码
            //（2026-11-15 实证）。它走 public/libmedia/ 静态托管 +
            // softDecode.ts 按 URL 动态加载，这里不给它留分包口子。
            // L1 无损 remux 引擎（mediabunny）：必须独立成块、只经
            // mseRemuxPlayer 的动态 import('mediabunny') 加载，绝不能并进
            // vendor / 首屏 chunk（灰度开关关时零加载）。
            if (id.includes('node_modules/mediabunny/')) {
              return 'media-remux'
            }
            // Phase 2 按需音频 WASM 解码扩展（均 MPL-2.0，各自独立懒加载分包，
            // 只经 audioWasmDecoders 的动态 import() 加载；普通 AAC/MP4 与开关关时零加载）。
            // 必须排在通用 vendor 之前，且不能并进 media-remux（否则首进 L1 就会
            // 把三个音频扩展一起拉下来）。
            if (id.includes('node_modules/@mediabunny/ac3/')) {
              return 'media-audio-ac3'
            }
            if (id.includes('node_modules/@mediabunny/dts/')) {
              return 'media-audio-dts'
            }
            if (id.includes('node_modules/@mediabunny/truehd/')) {
              return 'media-audio-truehd'
            }
            // 其他第三方包
            return 'vendor'
          }
        },
        // chunk 文件命名
        chunkFileNames: 'assets/js/[name]-[hash].js',
        entryFileNames: 'assets/js/[name]-[hash].js',
        assetFileNames: (assetInfo) => {
          const name = assetInfo.name || ''
          if (name.endsWith('.css')) {
            return 'assets/css/[name]-[hash][extname]'
          }
          if (/\.(png|jpe?g|gif|svg|webp|ico)$/.test(name)) {
            return 'assets/images/[name]-[hash][extname]'
          }
          if (/\.(woff2?|eot|ttf|otf)$/.test(name)) {
            return 'assets/fonts/[name]-[hash][extname]'
          }
          return 'assets/[name]-[hash][extname]'
        },
      },
    },
    // 禁用源码映射
    sourcemap: false,
    // 构建时报告
    reportCompressedSize: true,
  },
  // CSS 配置
  css: {
    devSourcemap: false,
    // CSS 预处理器选项
    preprocessorOptions: {
      scss: {
        additionalData: ``
      }
    }
  },
  // 优化依赖预构建
  optimizeDeps: {
    include: ['vue', 'vue-router', 'pinia', 'lucide-vue-next'],
    exclude: [],
  },
  // 服务器配置
  server: {
    port: 5173,
    host: true,
  },
})
