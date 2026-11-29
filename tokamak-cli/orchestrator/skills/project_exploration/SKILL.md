# Project Exploration

## Before Writing Any Code

Explore the codebase to understand existing patterns. Code that fits existing patterns gets verified faster and causes fewer merge conflicts.

## Exploration Workflow

### 1. Read the README
Start with `README.md` at the project root. It tells you how to build, run, and test. If `ARCHITECTURE.md`, `CONVENTIONS.md`, or `CONTRIBUTING.md` exist, read those too.

### 2. Find Entry Points
- Web app → look for `main.ts`, `index.ts`, `App.tsx`, `app.py`, `main.go`
- API → look for route definitions, handler registrations
- CLI → look for `cmd/`, argument parsing setup
- Library → look for exported modules, public API surface

### 3. Trace Key Paths
Follow data flow for a feature similar to yours. If you're adding a new API endpoint, find an existing endpoint and trace: route → handler → service → repository.

### 4. Understand Existing Patterns
- **How are errors handled?** — Thrown? Returned? Wrapped?
- **How is state managed?** — Global, context, dependency injection?
- **How are files organized?** — By feature? By layer? By domain?
- **What naming conventions exist?** — Check 3-4 existing files for consistent patterns.

## Finding Existing Utilities

Before writing a new function, search for existing implementations:

```bash
# Search for similar function names
grep -r "formatDate\|parseDate\|toISO" src/
grep -r "validate\|sanitize\|normalize" src/utils/

# Check common utility locations
ls src/utils/ src/helpers/ src/lib/ src/common/ 2>/dev/null
```

If a utility exists that does 80% of what you need, extend it rather than creating a new one.

## Understanding a Module — Read Tests First

Tests document intended behavior better than code comments:
```bash
# Find tests for the module you're working on
find . -name "*user*test*" -o -name "*test*user*"
find . -name "*_test.go" | grep user
```

Tests show: expected inputs/outputs, edge cases handled, and how the module is intended to be used.

## Project Convention Discovery

### Build/Test Tools
- `package.json` → scripts section shows build, test, lint commands
- `Makefile` → targets show project workflows
- `pyproject.toml` → tool configurations
- `go.mod` → module path and dependencies

### Code Style
- Linter configs (`.eslintrc`, `.golangci.yml`, `ruff.toml`) define the project's style rules
- Existing code is the best style guide — match indentation, naming, and patterns

### Dependencies
- Check the dependency file before adding new packages
- If a similar package is already installed (e.g., lodash, ramda), use it instead of adding another
