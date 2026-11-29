# Error Handling Patterns

## Core Principles

1. **Never swallow errors** — always log, propagate, or handle explicitly
2. **Validate at boundaries** — user input, external APIs, file I/O. Trust internal code.
3. **Fail fast** — detect problems early, don't let bad state propagate
4. **Include context** — error messages should say what went wrong, what was expected, and what to do

## Guard Clause Pattern (Prefer This)

Return early for invalid cases instead of nesting happy-path code:

```
# BAD — deep nesting
func processOrder(order) {
    if order != nil {
        if order.items.length > 0 {
            if order.payment != nil {
                // actual logic buried 3 levels deep
            }
        }
    }
}

# GOOD — guard clauses
func processOrder(order) {
    if order == nil {
        return ErrNilOrder
    }
    if order.items.length == 0 {
        return ErrEmptyOrder
    }
    if order.payment == nil {
        return ErrNoPayment
    }
    // actual logic at top level
}
```

## Language-Specific Patterns

### Go
- Return errors, don't panic: `return nil, fmt.Errorf("user %s not found: %w", id, err)`
- Wrap errors with context: use `fmt.Errorf("...: %w", err)` or `errors.Wrap`
- Check errors immediately: never ignore returned errors

### JavaScript / TypeScript
- Use try/catch for async operations that can fail
- For known error states, prefer returning a result object: `{ ok: true, data } | { ok: false, error }`
- Always catch promises — unhandled rejections crash Node.js

### Python
- Use specific exception types: `except ValueError` not `except Exception`
- Re-raise with context: `raise RuntimeError(f"Failed to process {item}") from e`
- Use `finally` for cleanup (file handles, connections)

## Error Message Quality

```
# BAD — no context, unhelpful
Error: operation failed
Error: invalid input
Error: not found

# GOOD — actionable, specific
Error: Failed to connect to database at localhost:5432 — is PostgreSQL running?
Error: Invalid email format "not-an-email" — expected format: user@domain.com
Error: User "abc123" not found in organization "org-456"
```

## Boundary Validation

Validate at system edges, trust internal code:

```
# System edges (DO validate):
- User input (HTTP request bodies, CLI arguments, form data)
- External API responses (may be malformed, missing fields)
- File contents (may be corrupt, wrong format)
- Environment variables (may be missing or empty)

# Internal code (DON'T validate):
- Arguments passed between your own functions
- Data already validated upstream
- Return values from your own trusted functions
```

## What NOT to Do
- Don't use exceptions for control flow (use if/else for expected cases)
- Don't catch and re-throw without adding context
- Don't log an error AND throw it (pick one — usually propagate)
- Don't use generic error messages — include the failing value and expected format
- Don't ignore error return values, even if you "know" it won't fail
