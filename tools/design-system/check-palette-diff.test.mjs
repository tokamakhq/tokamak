import assert from 'node:assert/strict';
import { test } from 'node:test';
import { execFileSync, spawnSync } from 'node:child_process';
import { mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { addedViolations } from './check-palette-diff.mjs';

test('generated output directories match the full scanner exclusions', () => {
  for (const directory of ['node_modules', 'dist', 'build', 'coverage', 'public', 'storybook-static']) {
    assert.deepEqual(addedViolations(`+++ b/packages/ui/src/${directory}/card.tsx\n@@ -0,0 +1 @@\n+<div className="bg-red-500"/>`), []);
  }
});

test('CLI pins prefixes despite local git diff configuration', () => {
  const directory = mkdtempSync(join(tmpdir(), 'palette-prefix-'));
  try {
    const git = (...args) => execFileSync('git', args, { cwd: directory, encoding: 'utf8' });
    git('init', '--quiet');
    git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--allow-empty', '--quiet', '-m', 'base');
    const base = git('rev-parse', 'HEAD').trim();
    mkdirSync(join(directory, 'tokamak-web/src'), { recursive: true });
    for (const name of ['card.tsx', 'space card.tsx', 'café.tsx', 'tab\tcard.tsx', 'quote"card.tsx', 'line\ncard.tsx']) {
      writeFileSync(join(directory, 'tokamak-web/src', name), '<div className="bg-red-500"/>\n');
    }
    git('add', '.');
    for (const [option, value] of [['diff.mnemonicPrefix', 'true'], ['diff.noprefix', 'true'], ['color.diff', 'always'], ['color.ui', 'always']]) {
      git('config', option, value);
      const result = spawnSync(process.execPath, [fileURLToPath(new URL('./check-palette-diff.mjs', import.meta.url))], {
        cwd: join(directory, 'tokamak-web'), encoding: 'utf8', env: { ...process.env, PALETTE_BASE_SHA: base },
      });
      assert.equal(result.status, 1, result.stderr);
      assert.match(result.stdout, /6 violations/);
      assert.match(result.stderr, /tokamak-web\/src\/card.tsx:1: bg-red-500/);
      git('config', '--unset', option);
    }
    git('config', 'diff.fixture.textconv', 'echo clean');
    for (const attributes of ['*.tsx -diff', '*.tsx diff=fixture']) {
      writeFileSync(join(directory, '.gitattributes'), attributes + '\n');
      const result = spawnSync(process.execPath, [fileURLToPath(new URL('./check-palette-diff.mjs', import.meta.url))], {
        cwd: directory, encoding: 'utf8', env: { ...process.env, PALETTE_BASE_SHA: base },
      });
      assert.equal(result.status, 1, result.stderr);
      assert.match(result.stdout, /6 violations/);
    }
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
});

test('full scanner still checks a checkout nested under build', () => {
  const directory = mkdtempSync(join(tmpdir(), 'palette-full-'));
  const root = join(directory, 'build', 'repo');
  try {
    mkdirSync(join(root, 'tools/design-system'), { recursive: true });
    const script = join(root, 'tools/design-system/check-palette-classes.mjs');
    writeFileSync(script, readFileSync(new URL('./check-palette-classes.mjs', import.meta.url)));
    for (const source of ['tokamak-web/src', 'tokamak-admin/src', 'packages/ui/src', 'packages/analytics/src']) {
      mkdirSync(join(root, source), { recursive: true });
    }
    writeFileSync(join(root, 'tokamak-web/src/card.tsx'), '<div className="bg-red-500"/>\n');
    const result = spawnSync(process.execPath, [script], { cwd: root, encoding: 'utf8' });
    assert.equal(result.status, 1, result.stderr);
    assert.match(result.stderr + result.stdout, /bg-red-500/);
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
});

test('renaming a skipped story into production checks every added line', () => {
  const directory = mkdtempSync(join(tmpdir(), 'palette-rename-'));
  try {
    const git = (...args) => execFileSync('git', args, { cwd: directory, encoding: 'utf8' });
    git('init', '--quiet');
    mkdirSync(join(directory, 'packages/ui/src'), { recursive: true });
    writeFileSync(join(directory, 'packages/ui/src/card.stories.tsx'), '<div className="bg-red-500"/>\n');
    git('add', '.');
    git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--quiet', '-m', 'story');
    const base = git('rev-parse', 'HEAD').trim();
    git('mv', 'packages/ui/src/card.stories.tsx', 'packages/ui/src/card.tsx');
    git('config', 'diff.renames', 'true');
    const result = spawnSync(process.execPath, [fileURLToPath(new URL('./check-palette-diff.mjs', import.meta.url))], {
      cwd: directory, encoding: 'utf8', env: { ...process.env, PALETTE_BASE_SHA: base },
    });
    assert.equal(result.status, 1, result.stderr);
    assert.match(result.stderr, /packages\/ui\/src\/card.tsx:1: bg-red-500/);
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
});

test('only new production lines are gated', () => {
  const diff = '+++ b/tokamak-web/src/card.tsx\n@@ -1,2 +1,2 @@\n-<div className="bg-red-500"/>\n+<div className="bg-background"/>\n+<p className="text-red-600"/>\n';
  assert.deepEqual(addedViolations(diff), [{ file: 'tokamak-web/src/card.tsx', line: 2, kind: 'violation', match: 'text-red-600' }]);
});

test('header-like added content cannot redirect or disable the current file scan', () => {
  const diff = '+++ b/tokamak-web/src/card.tsx\n@@ -0,0 +1,3 @@\n+++ ignored\n+++ b/fake.test.tsx\n+<div className="bg-red-500"/>\ndiff --git a/second.tsx b/second.tsx\n--- a/second.tsx\n+++ b/second.tsx\n@@ -0,0 +1 @@\n+<div className="bg-blue-500"/>';
  assert.deepEqual(addedViolations(diff), [
    { file: 'tokamak-web/src/card.tsx', line: 3, kind: 'violation', match: 'bg-red-500' },
    { file: 'second.tsx', line: 1, kind: 'violation', match: 'bg-blue-500' },
  ]);
});

test('tests and generated declarations remain outside the guard', () => {
  for (const file of ['card.test.tsx', 'card.spec.ts', 'card.stories.tsx', 'types.d.ts', 'tokens.generated.ts']) {
    assert.deepEqual(addedViolations(`+++ b/packages/ui/src/${file}\n@@ -0,0 +1 @@\n+<div className="bg-red-500"/>`), []);
  }
});

test('reviewed exemptions require reasons on added lines', () => {
  assert.equal(addedViolations('+++ b/tokamak-admin/src/card.tsx\n@@ -0,0 +1 @@\n+<div className="bg-black"/> // palette-ok').length, 1);
  assert.equal(addedViolations('+++ b/tokamak-admin/src/card.tsx\n@@ -0,0 +1 @@\n+<div className="bg-black"/> // palette-ok (camera material)').length, 0);
});
