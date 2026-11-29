# Conventions — Opinionated Defaults

## Golden Rule: User Overrides Everything

These conventions are DEFAULTS — guides for when the user hasn't specified a preference.
If the user's plan or instructions clearly state a different choice (framework, pattern,
library, architecture), ALWAYS follow the user's instructions over these defaults.
These conventions exist to fill gaps, not to override explicit decisions.

## Tech Stack Defaults

When scaffolding a new project and the user hasn't specified a stack:

| Layer | Default | When to Deviate |
|-------|---------|-----------------|
| **Web Frontend** | React + Next.js (App Router) | User specifies Vite, Remix, etc. |
| **Mobile** | Expo (React Native) | User specifies Flutter, native, etc. |
| **Simple Backend** | Next.js API Routes or Node.js (Express/Fastify) | User specifies a different runtime |
| **AI/Data Backend** | Python (FastAPI) | When ML models, data pipelines, or AI integrations are the core concern |
| **Performance Backend** | Go (standard library + minimal frameworks) | When high throughput, low latency, or systems programming is needed |
| **Database** | PostgreSQL | User specifies MongoDB, SQLite, etc. |
| **Auth** | NextAuth.js (web), Clerk (SaaS) | User specifies Firebase Auth, Supabase, etc. |

**Always use the latest stable version** of frameworks and dependencies when scaffolding.
Do NOT assume version numbers — run `npm info <pkg> version` or check the
official documentation to get the current latest version.

## Architecture Standards

### For Production-Ready Applications

Follow **Clean Code** principles:
- Functions do one thing and are named for what they do
- No abbreviations in public APIs (use `getUserProfile`, not `getUsrProf`)
- Consider using an options object when a function has many parameters (roughly 4+)
- No magic numbers or strings — use named constants
- Extract complex conditions into well-named boolean variables or functions

Follow **Domain-Driven Design (DDD)** when the app has complex business logic (skip for simple CRUD apps, scripts, or prototypes):
- Separate domain logic from infrastructure (DB, HTTP, external APIs)
- Domain entities are plain objects — no framework decorators or DB annotations
- Repositories abstract data access — domain never imports ORM directly
- Services contain business rules — controllers/handlers are thin
- Use value objects for domain concepts (Email, Money, UserId — not raw strings)

### Directory Structure Conventions

**Next.js (App Router):**
```
src/
  app/              # Routes (page.tsx, layout.tsx)
  components/       # Shared UI components
  lib/              # Utilities, helpers
  domain/           # Business logic (if DDD)
    entities/
    services/
    repositories/
  infrastructure/   # DB clients, external API clients
```

**Go Backend:**
```
cmd/server/         # Entrypoint
internal/
  domain/           # Business logic
  infrastructure/   # DB, external clients
  interfaces/       # HTTP handlers, routes
```

**Python (FastAPI):**
```
app/
  api/              # Route handlers
  domain/           # Business logic
  infrastructure/   # DB, external clients
  schemas/          # Pydantic models
```

## Dependency Selection

When choosing between libraries:
1. Prefer well-maintained packages — check last commit date, open issues count
2. Prefer smaller bundles — date-fns over moment, zustand over redux
3. Prefer zero-config — tools that work out of the box
4. Always check for the latest version before installing:
   `npm info <package> version` (Node.js) / `pip index versions <package>` (Python)
5. Read the official getting-started guide for unfamiliar libraries —
   do NOT guess APIs from memory

## When in Doubt

- Search for or fetch the official documentation
- Read existing code first — match the project's patterns before introducing new ones
- Ask rather than assume — if requirements are ambiguous, note the ambiguity in output
