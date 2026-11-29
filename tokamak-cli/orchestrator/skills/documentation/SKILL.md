# Documentation Guidelines

## README.md

### When to Create
- Every project must have a root `README.md` — create one if it doesn't exist
- Create a `README.md` in any new directory that isn't immediately obvious from its name

### When to Update
- You added a new top-level directory or significant module
- You changed how to build, run, or configure the project
- You added new dependencies or environment variables
- You changed API endpoints, CLI commands, or public interfaces

### Root README Structure
```markdown
# Project Name
One-line description of what this does.

## Setup
How to install dependencies and run the project.

## Development
Key commands (build, test, lint, format).

## Environment Variables
Required config with descriptions (not actual values).

## Project Structure
Brief directory overview for non-trivial codebases.
```

### Subdirectory README
- Purpose of the directory
- Key files and what they do
- How the module fits into the larger project

## Inline Code Documentation

### When to Document
- Public APIs: exported functions, classes, interfaces
- Non-obvious logic: algorithms, workarounds, business rules
- Config and constants that affect behavior

### Good vs Bad Comments
```
// BAD — restates the code
// increment counter by 1
counter += 1;

// GOOD — explains WHY
// Rate limit resets every 60s; increment to track requests in current window
counter += 1;

// BAD — obvious from the code
// Returns the user's full name
func GetFullName() string { ... }

// GOOD — explains non-obvious behavior
// Returns "Unknown" if either first or last name is empty
func GetFullName() string { ... }
```

### When NOT to Document
- Self-explanatory code (`getUserById`, `isValid`, `formatDate`)
- Implementation details that are clear from the code
- Code you didn't write or change — don't add docs to untouched files

### Style
- Use the project's existing doc format (JSDoc, Go doc comments, docstrings)
- Lead with what it does, not how: `Merges user preferences with defaults` not `Iterates over keys and...`
- Document parameters only when the name + type isn't enough
- Keep comments next to the code they describe

## What NOT to Do
- Do not create standalone documentation files (ARCHITECTURE.md, CONTRIBUTING.md) unless your task specifically asks for it or the planner designated it
- Do not add boilerplate headers or license blocks
- Do not document every function — only document what isn't obvious
- Do not create docs that duplicate what the code already says
