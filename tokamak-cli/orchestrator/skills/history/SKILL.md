# Project History

## What Is This?

The `.tokamak/history/` folder contains a running record of work done across orchestration runs. History files track completed tasks, decisions made, and files changed.

## How It Works

1. The **orchestrator** creates and manages history files automatically
2. Each session gets its own folder named by timestamp and project: `20260310-142305-user-auth-system/`
3. Within a session folder, history is split per phase: `phase-1.md`, `phase-2.md`, etc.
4. After each worker completes and its changes are merged, the orchestrator extracts a summary from the worker's output and appends it to the current phase's history file
5. **Workers** can READ history files for context but should NOT write to them
6. **Phase planners** read previous phase histories to understand what was built

## Structure

```
.tokamak/history/
├── 20260310-142305-user-auth-system/
│   ├── run.md              # Run header (date, session, phase/task counts)
│   ├── phase-1.md          # Phase 1 task summaries
│   └── phase-2.md          # Phase 2 task summaries
├── 20260311-091500-checkout-flow/
│   ├── run.md
│   └── phase-1.md
└── ...
```

Each phase file entry looks like:
```markdown
## Task 1.1: Implement user profile page
**Status**: implemented
**Summary**: Created profile page with avatar upload and settings form...

**Files Changed**:
- src/routes/profile.tsx (+142, -0)
- src/stores/user-store.ts (+28, -3)
```

## Rules

- Do NOT write to history files — the orchestrator manages this automatically
- READ history files to understand what previous phases/tasks accomplished
- History provides ground truth about what was actually built (vs. what was planned)

## What NOT to Expect

- Full file contents or large code blocks (summaries only)
- Debug logs or troubleshooting steps
- Build output or test results (those are captured in run files)
