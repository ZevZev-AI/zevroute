import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

// The build lands in internal/console/web, which the Go binary embeds.
// `npm run dev` proxies the API to a local `zevroute console`.
export default defineConfig({
  plugins: [react()],
  base: './',
  build: {
    outDir: '../../internal/console/web',
    emptyOutDir: true,
    assetsDir: 'assets',
    sourcemap: false,
    chunkSizeWarningLimit: 600,
  },
  server: { proxy: { '/api': 'http://127.0.0.1:9300' } },
});
