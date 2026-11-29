# UI Patterns & Component Design

## Default UI Stack
- **Component library**: shadcn/ui (copy-paste Radix UI primitives)
- **Styling**: Tailwind CSS
- **Icons**: lucide-react
- **State management**: zustand (global), React useState (local)
- **Data fetching**: TanStack Query (React Query) for server state
- **Forms**: react-hook-form + zod validation

Use these defaults unless the project already uses a different stack or the
user specifies alternatives.

## shadcn/ui Setup (Next.js)
When scaffolding a new project:
1. Initialize: `npx shadcn@latest init`
2. Add components as needed: `npx shadcn@latest add button card dialog ...`
3. Components go to `src/components/ui/` — do NOT modify them
4. Build on top of them in `src/components/` (custom components)

## Component Design Rules

### Composition Over Prop Drilling
- Prefer children and slots over deep prop chains
- Max 5 props per component — use compound components or context for more
- Extract sub-components when a component exceeds ~100 lines

### State Management
- **Local state (useState)**: form inputs, toggles, UI-only state
- **URL state (searchParams)**: filters, pagination, tabs (shareable/bookmarkable)
- **Server state (TanStack Query)**: API data with caching
- **Global state (zustand)**: auth, theme, cross-component UI state
- NEVER duplicate server state in global state — let TanStack Query own it

### Async UI States — Required for Every Data Fetch
Every component that fetches data MUST handle all 4 states:
1. **Loading**: skeleton or spinner (prefer skeletons)
2. **Error**: error message with retry action
3. **Empty**: helpful empty state with call-to-action
4. **Success**: the actual data

### Responsive Design
- Mobile-first: design for small screens, add breakpoints up
- Use Tailwind responsive prefixes: sm:, md:, lg:
- Test at 320px (small phone), 768px (tablet), 1024px (desktop)
- Never use fixed pixel widths — use max-w-*, w-full, flex/grid
- Ensure touch targets are >= 44px

### Forms
- Use react-hook-form for form state management
- Validate with zod schemas (shared between client and server)
- Show inline validation errors below each field
- Disable submit button during submission
- Show loading state on submit button
- Handle server errors — display at form level or per-field
- Use optimistic UI for simple updates (toggle, like, delete)

### Toast/Notification Pattern
- Success: brief auto-dismiss toast (3s)
- Error: persistent toast with dismiss button + details
- Never use alert() or window.confirm() — use Dialog components

## Accessibility (a11y) — Required
- Use semantic HTML: button for actions, a for navigation, h1-h6 for headings
- All interactive elements must be keyboard accessible (Tab, Enter, Escape)
- Images need alt text (decorative images: alt="")
- Form inputs need associated labels (htmlFor/id)
- ARIA attributes for custom widgets (aria-label, aria-expanded, role)
- Color contrast ratio >= 4.5:1 for text (check with browser DevTools)
- Focus indicators must be visible (never remove outline without replacement)
- Modal dialogs must trap focus and restore on close

## Dark Mode
- Use CSS variables or Tailwind's dark: variant
- Test both light and dark themes
- Never hardcode colors — use semantic tokens (bg-background, text-foreground)
