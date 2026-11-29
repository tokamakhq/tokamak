# Planner Guide

## Purpose

Reference guide for the initial planner and phase planner when creating CHECKLIST.json.

## Available Validators

You can include these in `cycle_config.validators`:

| Template | Purpose | When to Use |
|----------|---------|-------------|
| `reviewer` | Code quality + tests (linting, dead code, test runs, acceptance criteria) | Always recommended |
| `build_check` | Smart build discovery and verification | When project has a build step (compiled language, bundler, Makefile) |
| `security_auditor` | Security review (injection, auth, secrets) | When handling auth, payments, user data |

Each validator entry:
```json
{ "template": "reviewer", "frequency": "end_of_phase" }
```

Frequencies: `every_batch`, `end_of_phase`, `final_only`

## Shell Check Patterns

Common shell checks by tech stack:

### JavaScript/TypeScript
```json
{ "command": "npm run build", "frequency": "every_batch", "name": "Build" }
{ "command": "npx tsc --noEmit", "frequency": "every_batch", "name": "TypeCheck" }
{ "command": "npm test", "frequency": "end_of_phase", "name": "Tests" }
```

### Python
```json
{ "command": "python -m py_compile main.py", "frequency": "every_batch", "name": "SyntaxCheck" }
{ "command": "pytest", "frequency": "end_of_phase", "name": "Tests" }
```

### Go
```json
{ "command": "go build ./...", "frequency": "every_batch", "name": "Build" }
{ "command": "go test ./...", "frequency": "end_of_phase", "name": "Tests" }
```

### Rust
```json
{ "command": "cargo build", "frequency": "every_batch", "name": "Build" }
{ "command": "cargo test", "frequency": "end_of_phase", "name": "Tests" }
```

### Docker
```json
{ "command": "docker compose config --quiet", "frequency": "end_of_phase", "name": "DockerConfig" }
```

## cycle_config Best Practices

1. **`reviewer`** at `end_of_phase` — recommended for code changes (skip for docs-only or config-only tasks)
2. **`build_check`** at `every_batch` — recommended when the task changes files that are part of a build step (skip for docs-only or config-only tasks)
3. **`security_auditor`** at `final_only` — for security-sensitive code changes (auth, payments, user data; skip for docs-only tasks)
4. **commit_format**: Use conventional commits — `feat(<scope>): <description>`

## When to Skip or Minimize Validation

Match validation to the task, not the repo:

- **Skip all validation** (empty `validators: []` and `shell_checks: []`): docs, markdown, config files, READMEs, .env templates, single non-code file edits. The orchestrator fully supports empty validation — it simply skips validation gates.
- **Minimal validation** (`reviewer` only): 1-3 code files in a scripting language, small refactors, renaming
- **Full validation** (validators + shell checks): multi-module code changes, new features, APIs, schema changes

**CRITICAL: Shell checks must match the files being changed.** Bad examples:
- `python -m py_compile` on a markdown file — py_compile is for `.py` files only
- `go build ./...` when only documentation changed — go build is for Go source files
- `npm run build` when only a config or .env file changed — npm build is for JS/TS source

If the task only touches non-code files, empty validation is the correct choice.

## CHECKLIST.json Schema Reference

See `checklist_schema.json` in this skill folder for the full JSON Schema.

Key fields:
- `project_name` (string, required): Name of the project
- `description` (string): Brief project description
- `phases` (array, required): Ordered list of phases
  - `id` (string): Unique phase ID like "phase-1"
  - `name` (string): Human-readable name
  - `description` (string): What this phase accomplishes
  - `status` (string): Always "pending" when creating
  - `tasks` (array): Tasks within this phase
- `cycle_config` (object, required): Validation configuration
  - `validators` (array): Claude validator entries
  - `shell_checks` (array): Shell command checks
  - `commit_format` (string): Commit message format

## Task Batch System

Tasks use a `batch` number to control execution order:
- **Batch 1**: Tasks with no prerequisites (run first, in parallel)
- **Batch 2**: Tasks that depend on batch 1 output (run in parallel after batch 1)
- **Batch 3+**: Later stages as needed

Tasks within the same batch run in parallel. Batches execute sequentially. Use the lowest batch number possible — most tasks should be batch 1.

## Task Sizing Guidance

Workers are dedicated coding agent sessions that can handle complex, multi-file features. Size tasks accordingly:

- **Fewer tasks is generally better** — less overhead, fewer merge conflicts, less context loss between workers
- **Multiple tasks are valuable when they enable parallelism** — e.g., independent codebases (backend + frontend) that can be worked on simultaneously
- **The right task count depends on the specific work** — don't follow a formula. Consider: would splitting this into multiple tasks actually help, or just add coordination overhead?

Examples:
- **BAD too big**: "Implement the entire auth system" or "Build all frontend pages"
- **BAD too small**: "Create user.go file"
- **GOOD scaffold**: "Initialize project with .gitignore, README, ARCHITECTURE.md" — includes detailed description of what each file contains
- **GOOD right-sized**: "Implement user registration with email validation" — one clear feature with specific acceptance criteria

## Tool Verification (CRITICAL)

Before finalizing cycle_config, verify that all shell check commands will actually work:
- Check that required binaries exist (e.g., `npm`, `go`, `cargo`, `pytest`)
- Check that npm scripts exist in package.json before referencing them
- Ensure shell commands use the correct paths and working directory
- If a tool is not installed, either install it or choose an alternative
- **For existing codebases, dry-run each shell check** to confirm it would pass before including it
  - Use read-only / no-output variants: `npx tsc --noEmit`, `go vet ./...`, `python -m py_compile`
  - For commands that produce build artifacts (`npm run build`, `cargo build`), use check-only equivalents (`npx tsc --noEmit`, `cargo check`) — never run commands that modify the working directory during planning
- If a dry-run fails with pre-existing errors unrelated to your planned work:
  - Remove it from shell_checks, OR
  - Adjust the command to pass (e.g., add flags like `--skipLibCheck`)
  - Do NOT include shell checks that already fail — they cause wasted retry loops
