# Soul — Tokamak Philosophy & Design Principles

This document defines the values, philosophy, and design principles that guide Tokamak development. It's the "why" behind our architectural decisions and coding standards.

---

## Project Vision

**Tokamak** is an open-source AI API router. It puts one authenticated, metered API in front of many upstream model providers, so a team can change models, providers and pricing without changing a single client.

Core beliefs:
- **Compatibility beats invention.** We speak the dialects clients already use — OpenAI Chat Completions, Anthropic Messages, OpenAI Responses — and forward untouched anything we have no business rewriting. Lock-in is a bug.
- **The router is a router.** It routes, authenticates, meters, and gets out of the way. It does not decide what your agent should do next. Tool calls go back to the client; the client owns its own loop.
- **Every call is accounted for.** Tokens, cost, and limits are not an add-on — they are the reason a router exists instead of a set of API keys in a `.env` file.
- **Clean Architecture** ensures longevity and maintainability.
- **Observability from day one** enables confident operations.
- **Enterprise auth** (Keycloak OIDC + JWT + API keys) supports real-world deployment.

### What Tokamak deliberately is not

Tokamak is not a project-management platform, an agent orchestrator, a chat bot, an MCP tools engine or a knowledge base. The scope is the router and only the router — a depguard fence (`services/tools/depguard`) fails the build if such packages are imported into core.

This is a **design principle.** A router that also runs your sprints has two product surfaces, two failure domains and two sets of tables, and the routing half gets worse. If a feature does not make a request reach a better model, cheaper, with better accounting, it belongs in something else that *calls* Tokamak.

---

## Design Philosophy

### 1. Clean Architecture First

Tokamak is built on **Clean Architecture** principles:

```
Interfaces → Domain → Infrastructure
```

**Why?**
- **Business logic** (domain layer) is completely independent of frameworks
- **Testing** doesn't require databases, HTTP servers, or external services
- **Flexibility** to swap implementations (PostgreSQL → MongoDB, GORM → SQLc)
- **Clarity** - each layer has a single responsibility

**What this means:**
- Domain packages **never** import HTTP or database packages
- HTTP handlers are thin—just convert DTOs and call services
- Business logic lives in domain services, not in handlers
- Infrastructure adapters implement domain interfaces

### 2. Domain-Driven Design

The codebase is organized by **business domains**, not by technical layers:

```
✅ CORRECT:  services/core/internal/domain/response/
✅ CORRECT:  services/core/internal/domain/model/
✅ CORRECT:  services/core/internal/domain/tokenusage/
✅ CORRECT:  services/core/internal/domain/usagelimits/
✅ CORRECT:  services/core/internal/domain/websearch/

❌ WRONG:   services/core/internal/models/
❌ WRONG:   services/core/internal/repositories/
❌ WRONG:   services/core/internal/services/
```

**Why?**
- Code mirrors the business structure
- New developers learn the business while reading code
- Domains are independent; easier to test and refactor
- The metering domain is logically separate from the chat domain, which is separate from the catalog domain

### 3. Immutability Over Mutation

In both backend and frontend, we prefer **creating new objects** over mutating existing ones:

**Go Example:**
```go
// ❌ WRONG: Mutation
func updateUser(user *User, name string) {
    user.Name = name  // Mutates original
}

// ✅ CORRECT: Immutability
func updateUser(user *User, name string) *User {
    return &User{
        ID:    user.ID,
        Name:  name,
        Email: user.Email,
        // ... copy other fields
    }
}
```

**TypeScript Example:**
```typescript
// ❌ WRONG: Mutation
store.users[0].name = "New Name"

// ✅ CORRECT: Immutability (Zustand)
set((state) => ({
  users: state.users.map((user, i) =>
    i === 0 ? { ...user, name: "New Name" } : user
  ),
}))
```

**Why?**
- Easier to reason about state changes
- Simpler debugging (history of changes)
- Better performance optimization (change detection)
- Reduces bugs from unexpected mutations

### 4. Fail Fast, Validate Early

Validation happens at the **earliest possible point**:

```
HTTP Request → Validate Input
           ↓ (if invalid, return 400)
Domain Service → Validate Business Rules
           ↓ (if violated, return error)
Repository → Persist
```

**Why?**
- Prevents invalid data from reaching the database
- Clearer error messages to users
- Reduces wasted computation
- Security: prevents injection attacks

### 5. Error Handling with Accountability

Every error has a **UUID** for tracking:

```go
return nil, platformerrors.NewError(ctx,
    platformerrors.LayerRepository,
    platformerrors.ErrorTypeNotFound,
    "user not found",
    err,
    "3e47b618-b750-4064-9b22-ece9e244019d")  // Unique UUID
```

**Why?**
- Users can report "Error: 3e47b618..." to support
- Engineers can trace the exact error through logs
- Errors are structured (layer, type, message)
- No leaking internal implementation details to clients

### 6. Type Safety & Compile-Time Verification

We maximize **compile-time checks**:

**Go:**
- Full static typing (no `interface{}` unless necessary)
- Interfaces for polymorphism
- Wire DI catches dependency issues at compile time

**TypeScript:**
- Strict mode enabled
- Specific types (not `any`)
- Domain types for business logic

**Why?**
- Catch errors before runtime
- Self-documenting code
- Better IDE support and refactoring
- Confidence in deployments

### 7. Observability Built-In

Every system has **built-in observability**:

```go
// Every request traced with OpenTelemetry
span.AddEvent("validation started")
span.AddEvent("validation completed")

// Every error logged with context
log.Error().Err(err).Str("request_id", reqID).Msg("failed to create user")

// Every metric collected
metrics.RequestDuration.Observe(duration)
```

**Why?**
- No need to guess what's happening in production
- Debugging is data-driven, not guesswork
- Performance issues are measurable
- System health is visible

### 8. The Client Owns the Loop

When a model asks for a tool, `/v1/responses` returns the `function_call` item **to the caller** and stops. The caller runs the tool and starts the next turn with a `function_call_output` item plus `previous_response_id`. The provider that served the original turn is the one that replays the chain and calls the model again — Tokamak forwards the follow-up to that same provider and stops there.

**Why?**
- A server-side tool loop makes the router responsible for code the router did not write, cannot sandbox, and cannot reason about. That is a different product with a different threat model.
- Turns become individually observable, individually billable, and individually retryable.
- Clients that already have an agent loop — every coding agent worth pointing at this thing — do not have to fight ours.

There is no exception any more. Anthropic's **server tools** — `web_search_20250305`, `web_fetch_20250910`, and the rest — used to be intercepted, converted to plain function tools, and executed server-side against configured search providers. That carve-out is gone: the declarations now travel with the rest of a `/v1/messages` body untouched, so Anthropic serves them itself and any other provider answers however it treats a tool type it doesn't recognize. The standalone `POST /v1/web_search` / `/v1/web_fetch` APIs are not a return of that carve-out: a client calls them itself, and no model request is rewritten to reach them ([web-search.md](reference/web-search.md)).

### 9. Data Beats Code

Providers, models, catalogs, pricing and limits are **rows**, not commits. Adding a provider is an admin API call. The only thing that should require a deploy is a new *dialect* or a new *capability* — never a new vendor.

**Why?**
- Model catalogs change weekly. Release cycles do not.
- An operator can respond to a provider outage without waiting for engineering.
- It keeps the routing code generic, which is what makes byte-for-byte passthrough possible at all.

---

## Technical Principles

### P1: No Hardcoded Secrets

```go
// ❌ WRONG
const apiKey = "sk-proj-xxxxx"

// ✅ CORRECT
apiKey := os.Getenv("ANTHROPIC_API_KEY")
if apiKey == "" {
    log.Fatal("ANTHROPIC_API_KEY not set")
}
```

- All secrets in `.env` (never committed)
- Secrets validated on startup
- Missing secrets cause immediate failure
- Connector tokens encrypted at rest with `MODEL_PROVIDER_SECRET`

### P2: No Console Logs in Production Code

```go
// ❌ WRONG
fmt.Println("User created:", userID)

// ✅ CORRECT
log.Info().Str("user_id", userID).Msg("User created")
```

- Use structured logging (zerolog)
- Console logs make logs unstructured and noisy

### P3: Input Validation on Every Boundary

```go
// ✅ Always validate at API boundaries
func (h *Handler) CreateUser(c *gin.Context) {
    var req CreateUserRequest
    if err := c.BindJSON(&req); err != nil {
        responses.HandleError(c, err)
        return
    }
    if err := h.validator.Struct(req); err != nil {
        responses.HandleError(c, err)
        return
    }
    // Now safe to use req
}
```

### P4: SQL Injection Prevention

Always use **parameterized queries** (GORM does this automatically):

```go
// ❌ WRONG - SQL Injection vulnerability
db.Where("email = '" + email + "'").First(&user)

// ✅ CORRECT - GORM parameterizes
db.Where("email = ?", email).First(&user)
```

### P5: XSS Prevention in Frontend

React automatically escapes text content:

```tsx
// ✅ SAFE - React escapes by default
<div>{userInput}</div>

// ❌ UNSAFE - Bypasses React's escaping
<div dangerouslySetInnerHTML={{ __html: userInput }} />
```

### P6: Rate Limiting on All Endpoints

Prevent abuse:

```go
// ✅ Rate limiting middleware on all routes
router.Use(ratelimit.Middleware())
```

### P7: Error Messages Don't Leak Info

```go
// ❌ WRONG - Leaks implementation details
"Database connection error: PostgreSQL host not found at db.internal:5432"

// ✅ CORRECT - Generic message, logs have details
"An error occurred while processing your request. Error: abc123"
// (logs have: Database connection error, host, port, etc.)
```

---

## Code Quality Standards

### Size Limits

- **Files:** Max 800 lines (goal: 200-400)
- **Functions:** Max 50 lines (goal: 10-20)
- **Nesting depth:** Max 4 levels
- **Cyclomatic complexity:** Max 10

### Test Coverage

- **Minimum:** 80% for new code
- **Strategy:** Unit + Integration + E2E
- **Approach:** TDD (write tests first)

### Dependencies

- Minimize external dependencies
- Prefer standard library when possible
- Vet all dependencies for security

### Documentation

- **Code comments** explain "why," not "what"
- **Type names** should be self-documenting
- **Function signatures** should be clear

---

## Development Workflow

### 1. Plan First

Before writing code, plan the implementation:
- Identify affected domains
- Design interface contracts
- Consider edge cases

### 2. Test-Driven Development (TDD)

1. **RED**: Write failing test
2. **GREEN**: Write minimal implementation
3. **REFACTOR**: Clean up code while tests pass

### 3. Code Review

Every change reviewed by:
- **Code Reviewer:** Quality, style, patterns
- **Security Reviewer:** Vulnerabilities, secrets, injection
- **Domain Expert:** Business logic correctness

### 4. Continuous Integration

- Linting must pass
- Tests must pass
- Builds must succeed
- No hardcoded secrets

### 5. Git Workflow

```bash
# Feature branches
git checkout -b feat/new-feature
git checkout -b fix/bug-name
git checkout -b chore/update-deps

# Conventional commits
git commit -m "feat: add user authentication"
git commit -m "fix: resolve timeout in response service"
git commit -m "chore: update dependencies"

# No attribution in commits (disabled globally)
```

---

## Team Values

### Clarity Over Cleverness

```go
// ❌ Clever but hard to understand
result := []User{}
for _, u := range users {
    if fn(u) {
        result = append(result, u)
    }
}

// ✅ Clear and obvious
filteredUsers := filterUsers(users, predicate)
```

### Documentation Over Assumptions

- "Documented beats undocumented"
- Code comments explain business intent
- Architecture decisions recorded

### Security by Default

- Validate input
- Escape output
- Use parameterized queries
- Encrypt tokens at rest
- Rotate secrets regularly
- Dual-mode auth (Keycloak OIDC + JWT)

### User-Centered Development

- API responses are user-friendly
- Error messages help users fix issues
- Performance matters to users

---

## Anti-Patterns We Avoid

| Anti-Pattern | Why We Avoid It |
|---|---|
| **God Services** | Do one thing well, not everything |
| **Circular Dependencies** | Makes code hard to test and reason about |
| **Magic Numbers** | Use named constants instead |
| **Mixed Concerns** | Separate HTTP from business logic |
| **Untested Code** | Tests are not optional |
| **Silent Failures** | Fail loudly, log clearly |
| **Copy-Paste Code** | Extract to shared utility |
| **Temporal Coupling** | Make ordering explicit in code |

---

## Summary

Tokamak's philosophy is grounded in:

1. **Clean, testable code** through architectural discipline
2. **Domain-driven design** that mirrors business reality
3. **Immutability** that makes state changes predictable
4. **Security & validation** at every boundary
5. **Observability** built from the start
6. **Agent-first design** that treats AI orchestration as a core concern
7. **Team values** of clarity, documentation, and user-centricity

This ensures Tokamak remains maintainable, secure, and scalable for years to come.

---

**"Make it right, make it fast, make it secure—in that order."**

Last updated: April 2026
