import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import { fileURLToPath, URL } from 'node:url';

export default defineConfig(({ mode }) => {
  const admin = mode === 'admin';
  return {
    plugins: [react()],
    resolve: {
      alias: {
        '@components': fileURLToPath(
          new URL('./src/components', import.meta.url),
        ),
        '@hooks': fileURLToPath(new URL('./src/hooks', import.meta.url)),
        '@api': fileURLToPath(new URL('./src/api', import.meta.url)),
        '@lib': fileURLToPath(new URL('./src/lib', import.meta.url)),
      },
    },
    base: './',
    // Build the two UIs independently so neither imports chunks from the other.
    publicDir: admin ? false : 'public',
    build: {
      outDir: admin ? 'dist/admin' : 'dist/reader',
      emptyOutDir: true,
      ...(admin && {
        assetsDir: '.',
        rollupOptions: {
          input: fileURLToPath(new URL('./src/admin/admin.tsx', import.meta.url)),
          output: {
            // The Go templates load these two files by name.
            entryFileNames: 'admin.js',
            chunkFileNames: '[name]-[hash].js',
            assetFileNames: (asset) =>
              asset.names.includes('admin.css')
                ? 'admin.css'
                : '[name]-[hash][extname]',
          },
        },
      }),
    },
    server: {
      proxy: {
        '/querier.v1.QuerierService': 'http://localhost:4040',
      },
    },
  };
});
