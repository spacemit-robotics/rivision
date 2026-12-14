import { defineConfig } from 'vitest/config';
import vue from '@vitejs/plugin-vue';

export default defineConfig({
  // ★ S-D (2026-10-28): 必须挂 vue 插件, 否则 .vue 文件无法被 vitest 转换.
  //   之前没有插件是因为**所有既有测试都是纯 TS 逻辑测试** (无组件挂载).
  //   S-D 引入组件渲染测试 (DataCard / AttentionHeatmapCard) 后,
  //   没有 vue 插件会报 "invalid JS syntax" —— 这是配置缺口, 不是组件问题.
  plugins: [vue()],

  test: {
    // Unit test environment
    environment: 'jsdom',
    
    // Test patterns
    include: ['tests/unit/**/*.test.{ts,tsx}', 'src/**/*.test.{ts,tsx}'],
    
    // Coverage settings
    coverage: {
      provider: 'v8',
      reporter: ['text', 'json', 'html', 'lcov'],
      exclude: [
        'node_modules/**',
        'dist/**',
        'tests/**',
        '**/*.d.ts',
        '**/*.config.ts',
        '**/migrations/**',
      ],
    },
    
    // Reporters
    reporters: ['default', 'verbose'],
    
    // Test timeouts
    testTimeout: 10000,
    hookTimeout: 10000,
    
    // Files to watch
    watch: false,
    
    // Globals
    globals: true,
  },
  
  resolve: {
    alias: {
      '@': '/src',
      '@tests': '/tests',
    },
  },
  
  // Build options for Vite
  build: {
    target: 'esnext',
  },
});
