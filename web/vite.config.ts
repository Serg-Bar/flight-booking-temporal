import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

// The API runs on :8080; proxying keeps the browser on one origin, so no CORS.
export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: { '/api': 'http://localhost:8080' },
  },
});
