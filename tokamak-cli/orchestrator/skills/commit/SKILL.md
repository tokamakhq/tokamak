# Git Commit Guidelines

## Commit Format
Use the format specified in `cycle_config.commit_format`, or default to conventional commits:
`feat(<scope>): <description>`

### Scope Naming
- Use the module/directory name: `feat(auth): add JWT validation`
- For cross-cutting changes, use the primary area: `fix(api): handle null response body`
- For project-level changes: `chore(deps): upgrade express to v5`

### Good vs Bad Messages

```
# BAD — vague, says "what" not "why"
fix: fixed bug
feat: updated code
chore: changes

# GOOD — specific, explains intent
fix(auth): reject expired tokens instead of returning 500
feat(api): add pagination to /users endpoint
chore(ci): cache node_modules to speed up builds
```

## Pre-Commit Checklist

Run through this BEFORE committing:

1. **Build passes?** — Run the project's build command. If it fails, fix before committing.
2. **Linter clean?** — Run linter on files you changed. Fix any issues you introduced.
3. **No debug artifacts?** — Search your changes for `console.log`, `print()`, `fmt.Println`, `debugger`, `TODO`, `FIXME`, `HACK` that you added temporarily.
4. **No hardcoded secrets?** — Search for API keys, passwords, tokens in your changes.
5. **No hardcoded values?** — URLs, ports, file paths that should be config/env vars.
6. **Tests pass?** — Run the test suite. Don't commit code that breaks existing tests.

## Staging Rules
- Prefer explicit staging (`git add <file>`) over `git add -A` or `git add .` to avoid accidentally staging sensitive files
- Only commit files relevant to your assigned task
- Review your diff before committing: `git diff --staged`

### Deletions and Removals
When your task requires removing a file from the repository (e.g. deleting an
obsolete file, untracking a file that shouldn't have been committed), use
`git rm` — not just `rm` — so the deletion is staged as part of the commit:

```bash
# WRONG — deletes the file from disk but does not stage the deletion
rm path/to/file

# RIGHT — deletes + stages the deletion atomically
git rm path/to/file

# RIGHT — recursive removal of a directory
git rm -r path/to/dir/
```

If you already ran `rm` before realising, run `git add -u path/to/file` to
stage the deletion. `git status` should show the file as `deleted` in the
"Changes to be committed" section before you commit.

**Common case**: cleanup PRs that remove tracked build artefacts (e.g.
`__pycache__/*.pyc`, `dist/`, `.DS_Store`). These steps MUST happen together:
1. `git rm -r <path>` for each tracked artefact
2. Add/update `.gitignore` to prevent the files coming back
3. Stage the `.gitignore` too
4. Commit all three changes in one commit

## Agent Directories — ALWAYS Commit

These are first-class project files:
- `.tokamak/` — orchestrator skills, history, project config
- `.claude/` — Claude Code settings and project instructions

Always include changes to these directories in your commits.

## Files to NEVER Commit
- `.env` files or anything containing secrets/API keys
- `node_modules/`, `vendor/`, `__pycache__/`, `.venv/`, `target/`
- Build output: `dist/`, `build/`, `*.o`, `*.pyc`, `*.class`
- IDE files: `.idea/`, `.vscode/settings.json`, `*.swp`
- OS files: `.DS_Store`, `Thumbs.db`
- Lock files you didn't intentionally modify (`package-lock.json`, `go.sum` if you didn't add deps)

## When Something Goes Wrong

- **Committed wrong files?** → `git reset HEAD~1` (unstages last commit, keeps changes)
- **Commit message wrong?** → `git commit --amend -m "new message"` (only if not pushed)
- **Need to split into multiple commits?** → Generally one commit per task — match the project's workflow if it differs.
