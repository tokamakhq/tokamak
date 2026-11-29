# CLI browser-approval login — end-to-end drivers

Puppeteer scripts that drive a real Chrome through `tokamak auth`
(browser-approval login) against a local stack. Written while verifying the
flow on `feat/cli-release` @ `dfc646c`.

They attach to an already-running Chrome over CDP rather than launching their
own, so a human can take over mid-flow (type a password, solve an IdP
challenge) and the script picks up again afterwards.

## Setup

```bash
npm install                      # puppeteer-core only; uses your installed Chrome

# Launch an instrumented Chrome with its own throwaway profile
"C:\Program Files\Google\Chrome\Application\chrome.exe" \
  --remote-debugging-port=9222 \
  --user-data-dir="$TEMP/tokamak-e2e-profile" \
  --no-first-run --no-default-browser-check about:blank
```

Chrome exits when its last window closes; relaunch before re-running.

## Scripts

| Script | Purpose |
|---|---|
| `e2e-step.mjs <url> [png]` | Navigate to a URL; dump final URL, title, body text, buttons; screenshot |
| `e2e-click.mjs <label> [png]` | Click the first element whose text contains `label`; report where it landed |
| `e2e-full.mjs <authorize-url>` | Keycloak path. Intercepts the authorize navigation and strips `kc_idp_hint` so Keycloak renders its own password form instead of brokering to Google. Credentials via `KC_USER` / `KC_PASS` |
| `e2e-preview.mjs <authorize-url> <code>` | Preview-auth path. Login, land on `/cli/authorize`, verify the code, approve |
| `e2e-org.mjs <authorize-url> <code>` | Same, but completes the `/organizations/create` onboarding gate first |
| `e2e-diag.mjs` | Instruments console errors and every `localhost:8080` request/response — use when a page fails silently |
| `watch-approve.mjs <code>` | Polls up to ~8 min for the browser to reach `/cli/authorize`, then verifies and approves. For handing the keyboard to a human mid-flow |

Screenshots default to `todos/screenshots/cli-login-e2e/latest/` (gitignored);
override with `SHOT_DIR`.

## The safety property worth keeping

Every script that clicks **Approve** first asserts the expected user code is
rendered on the page, and aborts otherwise:

```js
if (!text.includes(EXPECT)) { console.log(`ABORT: ${EXPECT} not shown`); process.exit(3); }
```

That guard is the whole point of the approval screen — an automated driver
that clicks Approve unconditionally would pass while verifying nothing. It
earned its keep here: it caught the onboarding gate silently swallowing the
`/cli/authorize` return URL, which would otherwise have looked like a hang.

## Usage sketch

```bash
printf '1\n' | tokamak auth --api-url http://localhost:3001 > /tmp/cli.log 2>&1 &
URL=$(grep -o 'http://localhost:3001/cli/authorize[^ ]*' /tmp/cli.log)
CODE=$(echo "$URL" | sed -E 's/.*code=([A-Z0-9-]+).*/\1/')
node e2e-preview.mjs "$URL" "$CODE"
```

`tokamak auth` no longer asks for a default model, so it does not need piped stdin;
the `printf '1\n'` above only answers the organization prompt if you belong to more
than one. `resolve_urls` in `tokamak-cli/src/urls.rs` treats any loopback base as a
local stack: an explicit four-digit `8xxx` port is the API port, anything else (such as
`:3001`) maps to the gateway on `:8080`, and the web origin is always `:3001`.
