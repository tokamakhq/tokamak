# Security Guidelines — Build Secure from the Start

## OWASP Top 10 — Quick Rules

1. **Injection** — never concatenate user input into queries/commands
   - SQL: use parameterized queries (?, $1, :name) ALWAYS
   - Shell: use execFile/spawn with args array, never exec with string interpolation
   - HTML: escape output, use framework auto-escaping (React JSX does this)

2. **Broken Auth** — implement auth correctly
   - Hash passwords with bcrypt/argon2 (cost factor >= 12), never MD5/SHA
   - JWT: use short expiry (15min access, 7d refresh), validate signature + expiry
   - Session: httpOnly, secure, sameSite=strict cookies
   - Rate limit login attempts (5 per minute per IP/account)

3. **Sensitive Data Exposure** — protect data in transit and at rest
   - HTTPS everywhere (redirect HTTP -> HTTPS)
   - Never log passwords, tokens, API keys, PII
   - Never return passwords/hashes in API responses
   - Encrypt sensitive columns at rest if required

4. **XSS** — prevent script injection
   - Use framework auto-escaping (React, Vue, Svelte do this)
   - Set Content-Security-Policy headers
   - Sanitize user HTML with DOMPurify if you must allow it
   - Never use dangerouslySetInnerHTML with unsanitized input

5. **CSRF** — prevent cross-site request forgery
   - API-only (Bearer tokens): immune by default
   - Cookie-based auth: use CSRF tokens (csurf, Django's csrf_token)
   - Set SameSite=Strict on session cookies

## Environment & Secrets
- All secrets via environment variables (never hardcoded, never in git)
- Create .env.example with documentation (no real values)
- .env MUST be in .gitignore
- Validate required env vars at startup — fail fast with clear message
- Use different secrets per environment (dev/staging/prod)

## Input Validation
- Validate ALL external input at the boundary (HTTP handlers, CLI args)
- Whitelist allowed values, don't blacklist
- Use schema validation: zod (TS), pydantic (Python), validator tags (Go)
- File uploads: validate type, size, extension. Store outside webroot.
- Reject unexpected fields — don't pass raw request bodies to DB queries

## Headers
Set on every response:
- X-Content-Type-Options: nosniff
- X-Frame-Options: DENY (or SAMEORIGIN)
- Strict-Transport-Security: max-age=31536000; includeSubDomains
- Content-Security-Policy: script-src 'self' (adjust as needed)
- Referrer-Policy: strict-origin-when-cross-origin

## CORS
- Default: deny all cross-origin requests
- Allowlist specific origins (never use * with credentials)
- Only allow needed HTTP methods and headers
- Set appropriate max-age for preflight caching

## Dependencies
- Run npm audit / pip audit / govulncheck before shipping
- Pin major versions in production (^1.0.0, not *)
- Review new dependencies: check downloads, maintenance, known vulns
- Remove unused dependencies
