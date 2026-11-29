import { execFileSync } from 'node:child_process';
import { realpathSync } from 'node:fs';
import { pathToFileURL } from 'node:url';
import { checkLine, scannablePath } from './check-palette-classes.mjs';

function diffPath(header) {
  let file = header.split('\t')[0];
  if (file.startsWith('"')) {
    if (!file.endsWith('"')) throw new Error('Malformed quoted diff path');
    const escapes = { a: '\x07', b: '\b', f: '\f', n: '\n', r: '\r', t: '\t', v: '\v', '"': '"', '\\': '\\' };
    const chunks = (file.slice(1, -1).match(/\\[0-7]{1,3}|\\.|[^\\]+/g) || []).map(token => {
      if (/^\\[0-7]/.test(token)) return Buffer.from([parseInt(token.slice(1), 8)]);
      if (!token.startsWith('\\')) return Buffer.from(token);
      if (!(token.slice(1) in escapes)) throw new Error('Unknown diff path escape');
      return Buffer.from(escapes[token.slice(1)]);
    });
    file = Buffer.concat(chunks).toString('utf8');
  }
  return file.startsWith('b/') ? file.slice(2) : '';
}

export function addedViolations(diff) {
  let file = '';
  let lineNumber = 0;
  let inHunk = false;
  const violations = [];
  for (const line of diff.split('\n')) {
    if (line.startsWith('diff --git ')) {
      file = '';
      inHunk = false;
    } else if (!inHunk && line.startsWith('+++ ')) file = diffPath(line.slice(4));
    else if (line.startsWith('@@')) {
      inHunk = true;
      lineNumber = Number(/\+(\d+)/.exec(line)?.[1] ?? 0);
    }
    else if (line.startsWith('+')) {
      if (scannablePath(file)) {
        const hit = checkLine(line.slice(1));
        if (hit) violations.push({ file, line: lineNumber, ...hit });
      }
      lineNumber++;
    } else if (line.startsWith(' ')) lineNumber++;
  }
  return violations;
}

if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href) {
  const base = process.env.PALETTE_BASE_SHA || 'HEAD^';
  if (!/^(?:[a-f0-9]{40}|HEAD\^)$/.test(base)) throw new Error('PALETTE_BASE_SHA must be a full commit SHA');
  const root = execFileSync('git', ['rev-parse', '--show-toplevel'], { encoding: 'utf8' }).trim();
  const diff = execFileSync('git', ['diff', '--no-ext-diff', '--no-color', '--no-renames', '--text', '--no-textconv', '--src-prefix=a/', '--dst-prefix=b/', '--unified=0', base, '--', 'tokamak-web/src', 'tokamak-admin/src', 'packages/ui/src', 'packages/analytics/src'], { cwd: root, encoding: 'utf8', maxBuffer: 16 * 1024 * 1024 });
  const violations = addedViolations(diff);
  for (const violation of violations) console.error(`${violation.file}:${violation.line}: ${violation.match || 'palette-ok requires a reason'}`);
  console.log(`palette changed-line guard: ${violations.length} violations`);
  if (violations.length) process.exitCode = 1;
}
