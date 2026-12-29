import { readFileSync, realpathSync } from 'node:fs';
import { createRequire } from 'node:module';
import react from '@vitejs/plugin-react';
import type { Plugin } from 'vite';
import { defineConfig } from 'vitest/config';

const require = createRequire(import.meta.url);
const backend = process.env.FASTCLUSTER_BACKEND_URL;

function mockServiceWorker(enabled: boolean): Plugin {
  const source = () => readFileSync(require.resolve('msw/mockServiceWorker.js'));
  return {
    name: 'fastcluster-mock-service-worker',
    configureServer(server) {
      server.middlewares.use('/mockServiceWorker.js', (_req, res) => {
        res.setHeader('Content-Type', 'text/javascript');
        res.setHeader('Cache-Control', 'no-store');
        res.end(source());
      });
    },
    generateBundle() {
      if (enabled) this.emitFile({ type: 'asset', fileName: 'mockServiceWorker.js', source: source() });
    },
  };
}

export default defineConfig(({ command, mode }) => {
  const mocks = mode === 'e2e' || (command === 'serve' && mode !== 'test' && !backend);
  return {
    base: '/',
    plugins: [react(), mockServiceWorker(mode === 'e2e')],
    define: { __MOCKS__: JSON.stringify(mocks) },
    resolve: { dedupe: ['react', 'react-dom', '@mantine/core', '@mantine/hooks', '@tanstack/react-query'] },
    build: {
      outDir: mode === 'e2e' ? 'dist-e2e' : 'dist',
      emptyOutDir: true,
      sourcemap: false,
      assetsInlineLimit: 0,
      chunkSizeWarningLimit: 1200,
      rolldownOptions: {
        output: {
          manualChunks(id: string) {
            if (id.endsWith('.css')) return undefined;
            if (id.includes('node_modules/@mantine') || id.includes('node_modules/@floating-ui')) return 'mantine';
            if (id.includes('node_modules/react') || id.includes('node_modules/scheduler')) return 'react';
            return undefined;
          },
        },
      },
    },
    server: {
      host: '127.0.0.1',
      port: 5192,
      strictPort: true,
      fs: { allow: ['.', realpathSync('node_modules/@franshub/ui-shell')] },
      proxy: backend ? { '/api': { target: backend, changeOrigin: false }, '/auth': { target: backend, changeOrigin: false } } : undefined,
    },
    test: {
      environment: 'jsdom',
      globals: false,
      setupFiles: ['./src/test/setup.ts'],
      include: ['src/**/*.test.{ts,tsx}'],
      css: false,
      testTimeout: 30_000,
      maxWorkers: 2,
    },
  };
});
