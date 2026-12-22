import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import { resolve } from 'path'

export default defineConfig({
  plugins: [vue()],
  resolve: {
    alias: {
      '@': resolve(__dirname, 'src'),
    },
  },
  server: {
    port: 5173,
    host: '0.0.0.0',
    proxy: {
      // 后端 API 路径是 /api/v1/*，前端也是用 /api/v1/* 调用，所以直接代理，
      // 不再重写（之前配置成 /api/nodes + rewrite 是错的，前端根本没匹配上）
      '/api/v1': {
        target: 'http://localhost:9280',
        changeOrigin: true,
      },
      '/ws': {
        target: 'ws://localhost:9280',
        ws: true,
      },
    },
  },
  build: {
    target: 'esnext',
    outDir: 'dist',
    assetsDir: 'assets',
    sourcemap: false,
    chunkSizeWarningLimit: 1200,
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (id.includes('node_modules')) {
            // 第三方库分 chunk
            if (id.includes('echarts')) return 'echarts'
            if (id.includes('hls.js') || id.includes('flv.js')) return 'video'
            if (/node_modules\/(@?vue|pinia|vue-router)/.test(id)) return 'vue-vendor'
            if (id.includes('node_modules')) return 'vendor'
          }
          // 所有 store 强制打包到同一 chunk，消除跨 chunk 循环依赖
          if (id.includes('/stores/')) return 'stores'
        },
      },
    },
  },
  css: {
    preprocessorOptions: {
      scss: {
        api: 'modern-compiler',
        additionalData: `@use "@/assets/styles/variables.scss" as *;\n`,
      },
    },
  },
})
