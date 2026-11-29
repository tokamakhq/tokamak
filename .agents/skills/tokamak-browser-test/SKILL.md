---
name: tokamak-browser-test
description: Drive a real visible Chrome window against the local Tokamak web app to smoke-test routes, capture screenshots, and collect the HTTP/console errors each page fires. Use when asked to browse/click through/test/QA the Tokamak UI, check pages in a real browser GUI, screenshot the app, verify a frontend change end to end, or find broken pages after a backend change.
---

# Tokamak browser testing (real Chrome + CDP)

Launches the user's **real Chrome** (visible window, not headless) with remote debugging on
`:9222`, then drives it with `puppeteer-core` over CDP. The user watches the pages load; you get
status codes, console errors, failed requests, page text, and PNGs you can `Read`.

Prereq: the stack is running. See **tokamak-local-stack** — do not start containers from here.

## Facts

| | |
|---|---|
| Skill dir | `<repo>/.agents/skills/tokamak-browser-test` (`$S` below) |
| Web SPA | `http://localhost:3001` |
| Docs | `http://localhost:3002/docs/` |
| Gateway API | `http://localhost:8080` |
| CDP endpoint | `http://127.0.0.1:9222` |
| Scratch profile | `$HOME/.claude-browse/chrome-profile` |

## 0. One-time setup per machine

`node_modules/` is gitignored, so install the driver before first use. Node 18+:

```bash
S="$(git rev-parse --show-toplevel)/.agents/skills/tokamak-browser-test"
cd "$S" && npm ci     # or `npm i puppeteer-core@23` if the lockfile is stale
```

Run the scripts **from `$S`** — Node resolves `node_modules` from the script's own location, and
they will fail with `ERR_MODULE_NOT_FOUND: puppeteer-core` from anywhere else.

## 1. Launch Chrome

A dedicated `--user-data-dir` is required: Chrome refuses `--remote-debugging-port` on a profile
that is already open, and this keeps the user's real browsing session untouched.

Windows:

```powershell
$chrome = @(
  "$env:ProgramFiles\Google\Chrome\Application\chrome.exe",
  "${env:ProgramFiles(x86)}\Google\Chrome\Application\chrome.exe",
  "$env:LOCALAPPDATA\Google\Chrome\Application\chrome.exe"
) | Where-Object { Test-Path $_ } | Select-Object -First 1
$dir = "$env:USERPROFILE\.claude-browse\chrome-profile"
New-Item -ItemType Directory -Force -Path $dir | Out-Null
Start-Process $chrome -ArgumentList `
  "--remote-debugging-port=9222","--user-data-dir=$dir","--no-first-run", `
  "--no-default-browser-check","--window-size=1440,900","about:blank"
```

macOS / Linux:

```bash
CHROME=$(command -v google-chrome || command -v chromium \
  || echo "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome")
"$CHROME" --remote-debugging-port=9222 --user-data-dir="$HOME/.claude-browse/chrome-profile" \
  --no-first-run --no-default-browser-check --window-size=1440,900 about:blank &
```

Any Chromium-based browser works — Edge (`msedge.exe`) speaks the same CDP. Only the binary path
changes; everything downstream is browser-agnostic.

Confirm it is listening before driving it:

```bash
curl -sS http://127.0.0.1:9222/json/version
```

Preview auth means **no login step** — the SPA auto-bootstraps a session as `dev@tokamak.local`
(platform admin) when core reports `auth_mode: preview_local`. Landing on `/` opens Home,
already signed in. If it does not, the stack is not in preview mode; go back to
**tokamak-local-stack**.

## 2. Sweep many routes

```bash
S="$(git rev-parse --show-toplevel)/.agents/skills/tokamak-browser-test"
cd "$S" && node scripts/sweep.mjs routes/web-all.json /tmp/shots
```

`routes/web-all.json` is an older route list and is stale: it lacks `/people/*`,
`/agents`, `/insights`, `/activities` and `/admin/organization/{limits,providers}`, and its
`/admin/platform/*`, `/admin/members/*` and other console-era `/admin/*` entries render not-found.
Regenerate it from `tokamak-web/src/routes/` before a full sweep. Bare paths get
`http://localhost:3001` prepended; full URLs pass through. Trim the list to the area you are
testing rather than always running all of it.

Progress streams to stderr; the full records land in `<outDir>/sweep-out.json`. **Read that file,
not the stderr tail** — filter to routes with a non-empty `net` array:

```bash
python -c "
import json
for r in json.load(open('/tmp/shots/sweep-out.json')):
    if r['net'] or r['con']:
        print('###', r['name'], r['status'], '->', r.get('final'))
        for n in r['net']: print('   NET', n)
        for c in r['con'][:2]: print('   CON', c[:150])
"
```

## 3. Drive one page and look at it

```bash
cd "$S" && node scripts/drive.mjs mypage http://localhost:3001/admin/organization/members 3000 /tmp/shots
```

Dumps headings, link hrefs, button labels and visible text as JSON. Then `Read`
`/tmp/shots/mypage.png` to actually see it — text extraction misses layout breakage, and it is how
you catch things like a raw icon component name rendering as a button label.

## Reading results

- **A 200 that renders is not a pass.** The SPA frequently falls back to a second endpoint when
  the first 500s, so the page looks healthy while the network tab is full of errors. The `net`
  array is the finding, not the screenshot. A member-facing endpoint failing while the admin
  fallback succeeds means the page is broken *for non-admins only* — worth stating explicitly,
  since browsing as `dev@tokamak.local` (admin) hides it.
- **Client-side redirects matter.** `final` is the pathname after TanStack Router settles.
  `/admin/organization/*` redirects to its canonical Home, People, Account or Analytics page (the retired `/admin/platform/*` and `/admin/members` trees render not-found), and `/dashboard*` into `/account*` (`/dashboard/usage` into `/settings/usage`) —
  that is by design, not a finding.
- **502 from the gateway means core panicked.** The gateway logs `core proxy error: EOF`. Get the
  stack trace — it names the exact file and line:
  ```bash
  docker logs --since 10m tokamak-tokamak-core-1 2>&1 | grep -A 30 "panic serving" | head -45
  ```
- **Correlate every 4xx/5xx with the server side** before reporting it. The browser only shows a
  status; core's request log gives the handler:
  ```bash
  docker logs --since 10m tokamak-tokamak-core-1 2>&1 | grep -iE "ERR|status=5"
  ```
- **Reproduce API failures with curl** so the finding does not depend on the browser. Mint a JWT
  per tokamak-local-stack, then:
  ```bash
  J=$(cat /tmp/lt/jwt.txt)
  curl -sS -w '\n[HTTP %{http_code}]\n' "http://localhost:8080/v1/usage/active-org" -H "Authorization: Bearer $J"
  ```
  The error body carries the real message; the browser console only says "500".

## Gotchas

- **Charts screenshot as a single left-edge sliver in headless mode.** Headless Chrome throttles
  requestAnimationFrame in unfocused tabs, so recharts/react-smooth entrance animations freeze at
  frame ~1 — the area/bar clip rect never widens, and a chart whose API returned a full series
  screenshots as one spike at the first x-tick. The data is fine (verify: the
  `.recharts-area-curve` path `d` spans the full plot width). Use
  `scripts/sweep-settled.mjs <routes.json> <outDir> <baseUrl> [settleMs]` for chart-heavy pages —
  it calls `page.bringToFront()` and settles 5s so animations complete. Longer plain waits do NOT
  fix it; foregrounding the tab does.

- **Dashboards scroll inside a layout container, so `fullPage` screenshots see only the
  viewport.** Use `scripts/sweep-tall.mjs <routes.json> <outDir> <baseUrl> [settleMs] [pauseMs] [height]`
  for the analytics pages: it renders in a tall viewport (default 2400px) so the whole page fits,
  and PACES routes (default 8s apart) because each analytics view fires ~8 API calls on first paint
  and a brisk sweep trips the `/v1/admin/*` group's 100-requests-per-minute limit with 429s that
  are the sweep's fault, not the page's.

- **Do not use the Read tool on a screenshot you have not taken yet** — `page.screenshot` writes
  asynchronously, but the scripts await it, so by the time the JSON prints the PNG is on disk.

- **`page.evaluate` returns non-serializable errors as `JSHandle@error`.** A console line reading
  `Failed to load org members: JSHandle@error` is a real app error whose detail was lost in
  transit — go to the network `net` entry or the server log for the actual cause, do not report
  the literal string.

- **The scripts reuse `pages[0]`**, so consecutive runs navigate the same tab. That is intentional
  (session and localStorage persist across routes). If the user has manually opened other tabs,
  `pages[0]` may not be the one they are watching.

- **`networkidle2` plus a 2.2s settle is tuned for this app.** Usage pages issue several
  sequential queries after first paint; screenshotting earlier catches spinners. If a page looks
  empty in the PNG but its text extraction has content, raise the wait.

- **nginx serves the SPA, so a 403 is a routing bug, not an auth bug.** `try_files $uri $uri/
  /index.html` matches a real directory in the docroot before falling back to the SPA. Any
  `public/<name>/` directory therefore shadows the SPA route of the same name and returns
  `403 Forbidden — nginx/...` with no index file.

- **(Windows) Git Bash mangles container paths.** Prefix `docker exec` with `MSYS_NO_PATHCONV=1` whenever an
  argument looks like a Unix path (`/usr/share/nginx/html`, psql `-c` with a schema-qualified
  name), or it is rewritten to `C:/Program Files/Git/...` and the command fails confusingly.

- **Chrome auto-requests `/favicon.ico`** on every origin. A 401/404 for it appears in `net` on
  API-origin pages and is noise, not a finding.

## Script index

Every script connects to the Chrome on CDP `:9222` (section 1). Run from `$S`.

| Script | What it does | Usage |
|---|---|---|
| `sweep.mjs` | Walk a routes file, screenshot each, record failed requests and console errors | `<routes.json> [outDir] [baseUrl]` |
| `sweep-settled.mjs` | `sweep.mjs` with a foreground tab and a longer settle, for charts | `<routes.json> <outDir> <baseUrl> [settleMs]` |
| `sweep-tall.mjs` | Tall viewport and paced routes, for pages that scroll inside a container | `<routes.json> <outDir> <baseUrl> [settleMs] [pauseMs] [height]` |
| `drive.mjs` | Open one URL and dump headings, links, buttons and text as JSON plus a PNG | `<name> <url> [waitMs] [outDir]` |
| `home-shot.mjs` | One URL, full-page PNG, failed requests and console errors | `<out.png> [url] [waitMs] [width] [height]` |
| `shot-now.mjs` | Screenshot the current tab without navigating | `<out.png> [selector]` |
| `reshot.mjs` | Re-screenshot one URL and count failed requests and console errors | `<name> <url> <outDir>` |
| `clearsess.mjs` | Clear localStorage, sessionStorage and cookies (hardcodes `:13001`; edit before use) | none |
| `adminlogin.mjs` | Click "Sign in" on the platform console | `[baseUrl]` |
| `impersonate-owner.mjs` | Become the owner of an org (default org 1); "Stop impersonating" still works | `[orgId] [webBase] [apiBase]` |
| `impersonate-user.mjs` | Become any user by email; local stack only | `<email> [webBase] [apiBase]` |
| `as-platform-only.mjs` | Drive the admin surface as a platform-only admin with no org standing | see header |
| `digest-probe.mjs` | Time the Insights digest response and screenshot the digest panel | `<out.png> [path]` |
| `invite-flow.mjs` | Owner sends an invitation, invitee accepts it | `<baseUrl> <ownerToken> <inviteeToken> <outDir>` |
| `orgwall.mjs` | The platform-to-organization wall, end to end | `<baseUrl> <outDir>` |
| `admin-traffic-limits.mjs` | Platform console Traffic limits: edit, override, diff, apply, remove | see header |
| `people-teams-*.mjs` | People > Teams flows and regressions (crud, drive, sort, hierarchy, dual-membership, stale-roster) | see each header |
| `console-probe.mjs`, `probe-chart.mjs` | Legacy one-offs with hardcoded worktree ports (`:13003`, `:13101`) | edit before use |

### Scratch scripts do not go in `scripts/`

Write one-off walks (screenshots for a single PR, probes tied to one layout's
`data-testid`s) in `scratch/` next to this file. It is gitignored. Move a script
into `scripts/` only when it takes its inputs as arguments, starts with a
header comment giving its usage, carries no tokens, real user ids or emails,
and gets a row in the table above in the same change.

## Related

- **tokamak-local-stack** — bring the stack up first; also where the JWT/API-key recipes live.
- **tokamak-local-provider** — register a model provider before testing anything that completes.
