import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { createMDX } from 'fumadocs-mdx/next';

const docsRoot = path.dirname(fileURLToPath(import.meta.url));
// Workspace root (tokamak-docs -> ..). Needed so the `standalone` build traces
// pnpm workspace node_modules from the repo root; without it Next guesses the
// app dir and the Docker image ships a broken server.js.
const workspaceRoot = path.join(docsRoot, '..');

/** @type {import('next').NextConfig} */
const config = {
  reactStrictMode: true,
  basePath: '/docs',
  // Both must point at the workspace root: Turbopack (dev) and the webpack
  // `standalone` file-tracer (Docker) otherwise disagree on where workspace
  // node_modules live, and Next errors when the two roots differ.
  turbopack: {
    root: workspaceRoot,
  },
  outputFileTracingRoot: workspaceRoot,
  output:
    process.env.BUILD_MODE === 'export'
      ? 'export'
      : process.env.BUILD_MODE === 'standalone'
        ? 'standalone'
        : undefined,
};

const withMDX = createMDX();

export default withMDX(config);
