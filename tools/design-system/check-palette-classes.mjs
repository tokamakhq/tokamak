#!/usr/bin/env node
// Design-system guard: forbid Tailwind PALETTE utilities in app/package source.
// Colors must route through @tokamak/ui's semantic tokens (packages/ui/src/tokens/
// _tokens.generated.css → bg-background, text-foreground, bg-destructive,
// text-warning, bg-success, text-muted-foreground, the --status-* roles, …)
// instead of raw palette classes like bg-amber-500 or text-neutral-900, which
// drift off the theme and break dark mode.
//
// Forbidden:
//   1. palette-scale classes:  text-amber-600, dark:bg-emerald-500/10, …
//   2. solid white/black roles: text-white, bg-black (NOT bg-black/50 — alpha
//      scrims/materials are legitimate)
// Escape hatch: append `palette-ok (reason)` in a comment on the same line —
// the reason is mandatory so the exception list stays auditable.
import { readdirSync, readFileSync, realpathSync } from 'node:fs';
import { join, relative } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const ROOT = fileURLToPath(new URL('../..', import.meta.url));
// Tokamak's web apps + the shared design system. packages/ui is the source of
// truth for tokens and should itself be clean (it defines the roles, not consume
// raw palette). tokamak-docs (Fumadocs/MDX) is intentionally out of scope.
const SCAN_ROOTS = ['tokamak-web/src', 'tokamak-admin/src', 'packages/ui/src', 'packages/analytics/src'];
const SKIP_DIRS = new Set([
  'node_modules',
  'dist',
  'build',
  'coverage',
  'public',
  'storybook-static',
]);

const HUES =
  'slate|gray|zinc|neutral|stone|red|orange|amber|yellow|lime|green|emerald|teal|cyan|sky|blue|indigo|violet|purple|fuchsia|pink|rose';
const PREFIXES =
  // border(-t/r/b/l/x/y/s/e) covers side-specific border colors; text-shadow,
  // inset-ring, inset-shadow are Tailwind v4.1+ color utilities.
  'text-shadow|text|bg|border(?:-[trblxyse])?|inset-ring|inset-shadow|ring|ring-offset|outline|fill|stroke|from|via|to|divide|decoration|shadow|accent|caret|placeholder';
// A variant chain, allowing the legacy leading-! important marker after it
// (hover:!bg-red-500) or standalone (!bg-red-500) — both still compile in v4.
const VARIANTS = '(?:[a-z-]+:)*!?';
// 1) any variant-prefixed palette-scale class, with or without /alpha
const PALETTE_SCALE = new RegExp(
  `(?:^|[\\s"'\`{:])(${VARIANTS}(?:${PREFIXES})-(?:${HUES})-\\d{2,3}(?:/\\d{1,3})?)\\b`,
);
// 2) solid white/black role classes; /alpha (materials: scrims, glass) is allowed
const SOLID_WB = new RegExp(
  `(?:^|[\\s"'\`{:])(${VARIANTS}(?:text|bg|border|fill|stroke)-(?:white|black))(?![\\w/-])`,
);

const scannable = (name) =>
  (name.endsWith('.ts') || name.endsWith('.tsx')) &&
  !name.endsWith('.d.ts') &&
  !/\.(test|spec|stories)\.tsx?$/.test(name) &&
  !name.endsWith('.generated.ts');

export function scannablePath(file) {
  const segments = file.split(/[\\/]/);
  return !segments.slice(0, -1).some(segment => SKIP_DIRS.has(segment)) && scannable(segments.at(-1));
}

function* files(dir) {
  for (const e of readdirSync(dir, { withFileTypes: true })) {
    if (e.isDirectory()) {
      if (!SKIP_DIRS.has(e.name)) yield* files(join(dir, e.name));
    } else if (scannablePath(relative(ROOT, join(dir, e.name)))) {
      yield join(dir, e.name);
    }
  }
}

/**
 * Classify one source line. Exported so the probe suite
 * (check-palette-classes.test.mjs) pins the regex + marker semantics in CI.
 * Returns null (clean), {kind: 'violation', match} for a forbidden class, or
 * {kind: 'bare-marker'} for a palette-ok escape missing its "(reason)".
 */
export function checkLine(line) {
  if (line.includes('palette-ok')) {
    // The escape is a reviewed exception list: a bare marker without a
    // parenthesized reason is itself a violation.
    return /palette-ok\s*\([^)]*\S[^)]*\)/.test(line) ? null : { kind: 'bare-marker' };
  }
  const m = PALETTE_SCALE.exec(line) ?? SOLID_WB.exec(line);
  return m ? { kind: 'violation', match: m[1] } : null;
}

function main() {
  const violations = [];
  const unjustified = [];
  for (const root of SCAN_ROOTS) {
    let base;
    try {
      base = join(ROOT, root);
      readdirSync(base); // skip roots that don't exist in this checkout
    } catch {
      continue;
    }
    for (const file of files(base)) {
      const rel = relative(ROOT, file);
      readFileSync(file, 'utf8')
        .split('\n')
        .forEach((line, i) => {
          const hit = checkLine(line);
          if (hit?.kind === 'bare-marker') unjustified.push(`${rel}:${i + 1}`);
          if (hit?.kind === 'violation') violations.push(`${rel}:${i + 1}: ${hit.match}`);
        });
    }
  }

  if (violations.length || unjustified.length) {
    for (const v of violations) console.error(`palette class: ${v}`);
    for (const u of unjustified) console.error(`bare palette-ok (needs a "(reason)"): ${u}`);
    console.error(
      `\n${violations.length + unjustified.length} problem(s). Use semantic tokens ` +
        '(bg-background, text-foreground, bg-destructive, text-warning, bg-success, ' +
        'text-muted-foreground, the --status-* roles, …). For a material with no token ' +
        'role, append `palette-ok (reason)`. Catalog: packages/ui/src/tokens/_tokens.generated.css.',
    );
    process.exit(1);
  }
  console.log('palette guard: clean');
}

// Scan only when executed directly — the probe suite imports checkLine without
// paying for (or failing on) a full tree walk. Compare realpaths: the ESM
// loader resolves symlinks in import.meta.url but argv[1] arrives as typed.
if (
  process.argv[1] &&
  import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href
) {
  main();
}
