import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import { fileURLToPath, URL } from 'node:url'
import Components from 'unplugin-vue-components/vite'
import { ElementPlusResolver } from 'unplugin-vue-components/resolvers'
import AutoImport from 'unplugin-auto-import/vite'

export default defineConfig({
  base: '/admin/',
  plugins: [
    vue(),
    // element-plus 按需引入：只打包实际用到的组件（原来全量引入 1MB+）。
    // <el-*> 模板标签自动解析；ElMessage/ElMessageBox 等函数式调用自动引入（含样式）。
    Components({
      resolvers: [ElementPlusResolver()],
      dts: 'src/components.d.ts',
    }),
    AutoImport({
      resolvers: [ElementPlusResolver()],
      dts: 'src/auto-imports.d.ts',
    }),
  ].filter(Boolean),
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url))
    },
  },
  server: {
    port: 5173,
    host: '0.0.0.0',
  },
  build: {
    outDir: 'dist',
    assetsDir: 'assets',
    sourcemap: false,
    chunkSizeWarningLimit: 1000,
    // 开启 CSS 代码分割：每个路由 chunk 只带自己用到的组件样式，登录页不再被迫下载
    // 全站样式（原先 cssCodeSplit:false 把全站 CSS 合成一个 560KB 的 style.css 挂在
    // index.html 上，首屏必下）。懒路由样式 404 的换包兜底见 main.ts 的
    // `vite:preloadError` 监听（与 router.onError 的 chunk 兜底同一套节流口径）。
    cssCodeSplit: true,
    rollupOptions: {
      output: {
        // 只把 vue 核心单独成块（首屏必需、缓存稳定）。
        // 不要再写 `'element-plus': ['element-plus']` 数组式 manualChunks：数组元素在
        // Rollup 里是「chunk 入口」，会把 `element-plus` 桶入口整库（43 个组件）强制
        // 保留下来并挂成入口 chunk 的静态依赖——index.html 就会 modulepreload 一个
        // 517KB 的 element-plus-*.js。其余依赖交给 Rollup 按实际引用关系自动拆共享块：
        // 初始路由只带自身需要的组件，懒路由各自按需加载自己的 Element Plus 组件块。
        manualChunks(id) {
          if (id.includes('node_modules')) {
            if (/node_modules\/(vue|vue-router|pinia|@vue)\//.test(id)) return 'vue-vendor'
          }
        },
      },
    },
  },
})
