// Probe suite for the palette guard's line semantics (checkLine). Pins the
// documented catch/allow contract so regex edits regress loudly in CI —
// design-guard.yml runs `node --test tools/design-system/` (dependency-free,
// node:test only, matching the guard script itself).
//
// Every probe wraps the class in a realistic JSX attribute, since the regex
// boundary classes key off the surrounding quote/space characters.
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { checkLine } from './check-palette-classes.mjs';

const attr = (cls) => `        <div className="${cls}">`;

// Forbidden: palette-scale classes (incl. side borders, variants, alpha,
// leading/trailing important, v4.1+ color utilities) + solid white/black roles.
const CATCH = [
  'bg-red-500',
  'text-amber-600',
  'dark:bg-emerald-500/10',
  'border-t-red-500',
  'border-x-red-500',
  'border-e-red-500',
  'dark:border-b-emerald-500/10',
  '!bg-red-500',
  'hover:!bg-red-500',
  'bg-red-500!',
  '!text-white',
  'dark:hover:!text-white',
  'inset-ring-red-500',
  'inset-shadow-red-500',
  'text-shadow-red-500',
  'dark:inset-ring-red-500/10',
  'text-white',
  'bg-black',
];

// Allowed: semantic tokens, alpha white/black materials, non-color utilities
// that share a prefix with a color utility.
const ALLOW = [
  'text-warning',
  'bg-success',
  'text-destructive-foreground',
  'bg-background',
  'text-muted-foreground',
  'border-border',
  'divide-border',
  'bg-black/50',
  'ring-white/10',
  'from-black/60',
  'border-t',
  'border-t-2',
  'text-shadow-lg',
  'inset-ring-2',
  'whitespace-nowrap',
];

for (const cls of CATCH) {
  test(`catches ${cls}`, () => {
    const hit = checkLine(attr(cls));
    assert.equal(hit?.kind, 'violation', `expected a violation for "${cls}"`);
  });
}

for (const cls of ALLOW) {
  test(`allows ${cls}`, () => {
    assert.equal(checkLine(attr(cls)), null, `expected "${cls}" to pass`);
  });
}

test('palette-ok with a reason exempts the line', () => {
  assert.equal(
    checkLine('<div className="bg-black" /> {/* palette-ok (camera scrim material) */}'),
    null,
  );
});

test('bare palette-ok without a "(reason)" is itself flagged', () => {
  assert.equal(
    checkLine('<div className="bg-black" /> {/* palette-ok */}')?.kind,
    'bare-marker',
  );
});
