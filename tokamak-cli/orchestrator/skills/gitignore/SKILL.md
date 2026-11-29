# .gitignore Management

## When to Create/Update .gitignore
- If no `.gitignore` exists, create one as your FIRST action before creating any other files
- Update it when adding new languages, frameworks, or tools to the project

## Standard Patterns by Language

### Node.js / TypeScript
```
node_modules/
dist/
build/
.env
.env.*
*.log
coverage/
.turbo/
```

### Python
```
__pycache__/
*.pyc
.venv/
venv/
.env
dist/
*.egg-info/
.mypy_cache/
.ruff_cache/
```

### Go
```
bin/
vendor/
*.exe
*.test
*.out
```

### Rust
```
target/
Cargo.lock  # only for libraries, commit for binaries
```

### Java / Kotlin
```
build/
.gradle/
*.class
*.jar
*.war
.idea/
*.iml
```

### C / C++
```
*.o
*.so
*.a
*.dylib
build/
cmake-build-*/
```

### General (always include)
```
.DS_Store
Thumbs.db
*.swp
*.swo
.idea/
.vscode/
*.env
*.env.*
```

### Framework-Specific
```
# Next.js
.next/
out/

# Vite
dist/

# Django
staticfiles/
media/
db.sqlite3
```

## Common Mistakes

### .env vs .env.example
- `.env` → ALWAYS ignored (contains secrets)
- `.env.example` → ALWAYS committed (template with placeholder values, no real secrets)

### Lock Files — When to Commit
- `package-lock.json` / `pnpm-lock.yaml` / `yarn.lock` → COMMIT (ensures reproducible installs)
- `Cargo.lock` → COMMIT for binaries, IGNORE for libraries
- `go.sum` → COMMIT (ensures reproducible builds)
- `poetry.lock` / `uv.lock` → COMMIT

### Already Tracked?
If a file is already tracked by git, adding it to `.gitignore` won't help. Remove it first:
```bash
git rm --cached <file>          # stop tracking without deleting
git rm --cached -r <directory>  # stop tracking directory
```

## Agent Directories — DO NOT Ignore

These directories are first-class project files and MUST be committed:
- `.tokamak/` — orchestrator skills, history, and project config
- `.claude/` — Claude Code settings and project instructions

Never add `.tokamak/` or `.claude/` to `.gitignore`.

Exception: `.tokamak/worktrees/` is ephemeral (parallel worker dirs) and is auto-ignored by the orchestrator.

## Rules
- Always check if `.gitignore` exists before starting work
- Add patterns BEFORE creating files that match them
- Never remove existing patterns unless they are clearly wrong
- Use gitignore.io templates when starting a new project with an unfamiliar stack
