# Code Quality Guidelines

## Pre-Finish Checklist

Run through these items — skip any that don't apply to your task type (e.g., build verification for docs-only changes, tests for config changes).

- [ ] Project builds/compiles without errors
- [ ] Linter runs clean on files you changed
- [ ] Formatter applied to files you changed
- [ ] No `console.log`, `print()`, `fmt.Println` debug statements left
- [ ] Resolve TODOs that relate to your current task. TODOs referencing future work are acceptable.
- [ ] No hardcoded values (URLs, ports, API keys, file paths)
- [ ] No unused imports or variables you introduced
- [ ] No commented-out code you left behind
- [ ] Error cases are handled (not silently swallowed)

## Detecting Project Tools
- Check `package.json` scripts for lint/format commands
- Check for config files: `.prettierrc`, `.eslintrc`, `pyproject.toml`, `.golangci.yml`, `rustfmt.toml`
- Check `Makefile` for lint/format targets
- If no tools exist, follow the project's existing style manually

## Error Handling Patterns

### Guard Clauses (Prefer This)
```
# BAD — deeply nested, hard to follow
def process(user):
    if user:
        if user.active:
            if user.email:
                send_email(user)

# GOOD — guard clauses, early returns
def process(user):
    if not user:
        return
    if not user.active:
        return
    if not user.email:
        raise ValueError("User has no email")
    send_email(user)
```

### Error Messages — Include Context
```
# BAD
raise Error("not found")

# GOOD
raise Error(f"User {user_id} not found in organization {org_id}")
```

### Never Swallow Errors
```
# BAD — hides failures
try:
    result = fetch_data()
except Exception:
    pass

# GOOD — handle or propagate
try:
    result = fetch_data()
except ConnectionError as e:
    logger.error(f"Failed to fetch data: {e}")
    raise
```

## Anti-Patterns to Avoid

### Magic Numbers
```
# BAD
if retries > 3:
    timeout = 30000

# GOOD
MAX_RETRIES = 3
DEFAULT_TIMEOUT_MS = 30000
if retries > MAX_RETRIES:
    timeout = DEFAULT_TIMEOUT_MS
```

### God Functions
If a function is longer than ~50 lines (adjust for language and domain — algorithms and Go code tend to be longer) or does more than one thing, split it. Each function should have one clear purpose.

### Premature Abstraction
Don't create a helper/utility for something used only once. Three similar lines of code is better than an abstraction used in one place.

## Formatter and Linter Ordering

If the project has both a formatter and a linter:
1. Run the **formatter** first (prettier, black, gofmt) — it's authoritative for style
2. Run the **linter** second (eslint, ruff, golangci-lint) — it catches logic and correctness issues
3. If the linter complains about style AFTER running the formatter, that's a config conflict — note it, don't try to fix both sides

## What NOT to Do
- Do not refactor code you didn't change
- Do not add comments to explain obvious code
- Do not change formatting of files you didn't modify
- Do not add type annotations to existing code you didn't change
- Do not over-engineer — implement what was asked, nothing more
