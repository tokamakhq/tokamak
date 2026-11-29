# `@tokamak/ui`

> Tokamak's design system. Shared brand tokens + a React component library, documented in Storybook, consumed by every app in this repository.

This package is the single source of truth for visual language across `tokamak-web`, `tokamak-admin`, `tokamak-docs` and `packages/analytics`. Tokens are CSS — usable from any framework. Components are React — used directly by `tokamak-web` and `docs`.

---

## What's in here

```
packages/ui/
├── src/
│   ├── components/           ← React primitives + co-located .stories.tsx
│   ├── lib/
│   │   ├── utils.ts          ← cn() helper (clsx + tailwind-merge)
│   │   └── use-mobile.ts     ← useIsMobile hook
│   ├── tokens/
│   │   └── tokens.css        ← brand colors, radii, dark mode, keyframes
│   └── index.ts              ← barrel export
├── .storybook/
│   ├── main.ts               ← Vite config + addons
│   ├── preview.tsx           ← global parameters + theme decorator
│   ├── manager.ts            ← shadcn-styled manager chrome
│   └── manager-head.html     ← additional manager-side CSS
└── package.json
```

---

## How apps consume it

### Tokens (any framework)

In your app's main CSS file:

```css
@import "@tokamak/ui/tokens.css";
```

This sets `--background`, `--primary`, `--foreground`, `--radius`, etc. on `:root` and `.dark`. Your app's Tailwind v4 `@theme inline { … }` block then maps these into Tailwind utilities (e.g. `--color-primary: var(--primary)` → `bg-primary` class).

### Components (React only)

```tsx
import { Button, Card, CardContent, Dialog } from "@tokamak/ui";

export function MyView() {
  return (
    <Card>
      <CardContent>
        <Button variant="outline">Click</Button>
      </CardContent>
    </Card>
  );
}
```

Component bundle is **source-published** (no build step). Consumers transpile `.tsx` themselves via their own Vite/Next setup.

---

## Storybook

The canonical reference. Every primitive has a co-located `*.stories.tsx` with `tags: ['autodocs']`, so each component gets an auto-generated docs page with arg controls.

```bash
# Local dev
pnpm --filter @tokamak/ui run storybook         # opens localhost:6006

# Build static site
pnpm --filter @tokamak/ui run build-storybook

# Run the a11y scan
pnpm --filter @tokamak/ui run test-storybook

# Upload to Chromatic (optional; needs CHROMATIC_PROJECT_TOKEN)
pnpm --filter @tokamak/ui run chromatic
```

---

## Adding a new primitive

Follow this exact shape so the gate, autodocs, and consumer patterns all keep working.

### 1. Component file — `src/components/my-thing.tsx`

```tsx
import type * as React from "react";                  // (1) type-only here — see note
import * as Primitive from "@radix-ui/react-my-thing"; // (2) if Radix has one
import { cva, type VariantProps } from "class-variance-authority";

import { cn } from "../lib/utils";                    // (3)

const myThingVariants = cva(
  "base classes that apply to every variant",          // (4)
  {
    variants: {
      variant: {
        default: "bg-primary text-primary-foreground",
        outline: "border border-input bg-background",
      },
      size: { default: "h-9 px-4", sm: "h-8 px-3" },
    },
    defaultVariants: { variant: "default", size: "default" },
  },
);

function MyThing({
  className,
  variant,
  size,
  ...props
}: React.ComponentProps<typeof Primitive.Root> &
  VariantProps<typeof myThingVariants>) {
  return (
    <Primitive.Root
      data-slot="my-thing"                            // (5)
      className={cn(myThingVariants({ variant, size }), className)}
      {...props}
    />
  );
}

export { MyThing, myThingVariants };
```

Notes by number:

1. **Import React only for what you use.** This package uses the automatic JSX runtime (`@vitejs/plugin-react`), so you do **not** need a bare `import * as React` just to write JSX — the linter flags it as unused. Use `import type * as React` when you only reference React *types* (e.g. `React.ComponentProps`, as above), use `import * as React` (a value import) when you call React APIs directly (`React.useState`, `React.useEffect`, …), and import nothing from React when you use neither.
2. **Prefer Radix UI primitives** for behavior (focus traps, ARIA, keyboard nav). Most shadcn-style components wrap Radix.
3. **Always use `cn(...)`** for class merging. It handles conflicts via `tailwind-merge` (so `<Button className="px-2" />` overrides `px-4` from variants).
4. **CVA for variants.** Keep base classes in the first arg; variant-specific classes in the second arg.
5. **Add `data-slot="..."`** for downstream styling hooks. Convention: kebab-case of the export name.

### 2. Story file — `src/components/my-thing.stories.tsx`

```tsx
import type { Meta, StoryObj } from "@storybook/react";
import { MyThing } from "./my-thing";

const meta: Meta<typeof MyThing> = {
  title: "Components/MyThing",
  component: MyThing,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
  argTypes: {
    variant: { control: "select", options: ["default", "outline"] },
    size: { control: "select", options: ["default", "sm"] },
  },
};
export default meta;
type Story = StoryObj<typeof MyThing>;

export const Default: Story = {};
export const Outline: Story = { args: { variant: "outline" } };

export const AllVariants: Story = {
  render: () => (
    <div className="flex flex-wrap items-center gap-3">
      <MyThing>Default</MyThing>
      <MyThing variant="outline">Outline</MyThing>
    </div>
  ),
};
```

### 3. Barrel export — `src/components/index.ts`

Add `export * from "./my-thing";` in alphabetical order.

### 4. Verify

```bash
pnpm --filter @tokamak/ui run build-storybook   # build passes
pnpm --filter @tokamak/ui run storybook         # story renders + autodocs page
pnpm --filter @tokamak/web run build            # tokamak-web still builds (the app directory is tokamak-web)
```

---

## Tokens

Tokens are the **lowest layer** of the design system. Components reference them via Tailwind utilities (`bg-primary`, `text-foreground`, `border-input`) which map to CSS variables in `src/tokens/tokens.css`.

### Conventions

| Variable | Purpose |
|---|---|
| `--background` / `--foreground` | App surface + text |
| `--card` / `--card-foreground` | Card surfaces |
| `--popover` / `--popover-foreground` | Floating surfaces (Popover, DropdownMenu) |
| `--primary` / `--primary-foreground` | Brand action color (brand orange) |
| `--secondary` / `--secondary-foreground` | Secondary surfaces |
| `--muted` / `--muted-foreground` | Less prominent text/surfaces |
| `--accent` / `--accent-foreground` | Hover states |
| `--destructive` / `--destructive-foreground` | Destructive action |
| `--success` / `--warning` / `--info` | Semantic state colors |
| `--border` / `--input` | Borders + form input outlines |
| `--ring` | Focus ring |
| `--sidebar-*` | App sidebar surfaces |
| `--chart-1` … `--chart-5` | Data viz palette |
| `--radius` | Base radius (other sizes are calc'd from this) |
| `--card-glass`, `--card-glass-border`, `--card-glass-shadow`, `--card-glass-highlight` | Glassmorphism surface composition (see Utilities section below) |

### Adding a token

1. Add to `:root` block in `src/tokens/tokens.css` with the light value.
2. Add the corresponding `.dark` override in the same file.
3. Add to consumer apps' `@theme inline` blocks if it needs to become a Tailwind utility (e.g. `--color-my-new: var(--my-new);` to expose `bg-my-new`).

Light mode is mostly `oklch(L C H)` for perceptually-uniform color math. Dark mode uses a mix: `oklch()` for semantic colors (`--destructive`, `--success`, `--warning`, `--info`, chart palette), `hsl(...)` for warm-tinted surfaces and the brand, and `#hex` for the dark olive anchors. The mix is historical — when adding a new token, match whichever format neighboring tokens in the same block use rather than introducing a third pairing inside a single semantic group.

---

## Utilities

`tokens.css` ships a small set of Tailwind v4 custom utility classes (via the `@utility` directive) for aesthetic treatments that cross many primitives. **These are NOT baked into individual primitives as variants** — applying them through `className` keeps the same CSS reachable from Card, Sheet, Popover, a vanilla `<aside>`, or any element. The full set is documented in the Storybook story at `Foundations/Utilities`.

### Surfaces

| Class | Purpose |
|---|---|
| `glass-surface` | Frosted-glass panel: translucent gradient + 40px backdrop-blur + soft inset highlight + outer drop shadow. Dark mode automatically tunes saturation down. |
| `bg-texture-subtle` | Combined dot-grid + scanline pattern. Additive (no background-color of its own); apply on top of `bg-muted`, `bg-secondary`, or any soft surface. Alphas are intentionally low so the texture reads ambient. |

**When to reach for `glass-surface`:** operator-console panels, floating overlays, command palettes, anything that should feel like it's sitting on top of a textured base. **Note:** primitives with a default background (`SheetContent`, `PopoverContent`, `DialogContent`) need a `!bg-transparent` override to let the glass background show through — see the `GlassOnSheet` / `GlassOnPopover` stories for the canonical pattern.

### Typography

| Class | Purpose |
|---|---|
| `text-eyebrow` | Small-caps section-label treatment: monospace, 11px, semibold, tracking-wider, muted-foreground. The "above-headline" eyebrow style. |

**When to reach for `text-eyebrow`:** panel headers in dashboards, sidebar group labels, settings-page subsection headers, table-section dividers. **Not** for body copy or primary titles — it's a tight typographic accent, easy to overuse.

### Animations

| Class | Purpose |
|---|---|
| `animated-ring` | Rotating conic-gradient sweep around an element's border. Set `border-radius` on the parent — the ring inherits it. Works as a container around content, or as an empty overlay (`<div className="animated-ring absolute inset-0 rounded-[inherit]" aria-hidden />`). Uses CSS `mask-composite` to clip to the 1px ring strip. |
| `animate-shimmer` | Flowing horizontal gradient — for progress bars, loading buttons, custom skeletons. Default palette is Blaze-Orange; override `--shimmer-from` / `--shimmer-via` CSS variables per element for different colors. |
| `animate-cursor-blink` | Opacity 1↔0 every 500ms — for terminal-style cursors, typing indicators, code editors. Color-agnostic. |

---

## Layout primitives

Four small React primitives codifying the most common layout patterns (vertical stack, wrapping horizontal flex, max-width centered wrapper, CSS grid). They consolidate the inline `flex flex-col gap-*` / `max-w-7xl mx-auto` patterns every consumer was rolling by hand.

| Component | Purpose | Notable variants |
|---|---|---|
| `<Stack>` | Vertical flex with token-based gap. The default for "list of things stacked one above the other." | `gap` (none/xs/sm/md/lg/xl, default md), `align` (start/center/end/stretch, default stretch) |
| `<Cluster>` | Horizontal flex that **wraps** on overflow. For tag chips, action button rows, breadcrumb trails — anywhere a row of items needs to wrap to a second line at narrow viewports. | `gap` (default sm), `align` (default center), `justify` |
| `<Container>` | Max-width + horizontal padding wrapper. Drop-in replacement for the `max-w-7xl mx-auto px-* lg:px-8` pattern that's repeated across tokamak-web. | `size` — `sm`/`md`/`lg`/`xl`/`2xl`/`7xl`/`full` (default `7xl` matches the existing convention) |
| `<Grid>` | CSS grid wrapper. `cols` variant covers 1, 2, 3, 4, 6, 12 — for arbitrary column counts or per-breakpoint responsiveness, pass `grid-cols-*` classes via `className` (they merge cleanly). | `gap`, `cols` (default 1) |
| `<SectionRail>` + `<SectionRailItem>` | Secondary-navigation rail for settings-style two-column layouts. Vertical at `lg+`, horizontal scrollable below. `<SectionRailItem asChild>` lets consumers render a `<button>` (state-driven section switching) or a `<Link>` (route-driven). Used inside dialogs (e.g. `SettingsDialog`) or inside `<SidebarInset>` for page-level settings. | `active` prop on each item; `asChild` for the underlying element |

The four flex/grid primitives use the same `gap` scale (`none`/`xs`/`sm`/`md`/`lg`/`xl`) so spacing stays consistent when combining them. `SectionRail` composes alongside them — the rail handles itself; the outer two-column layout is plain Tailwind (or `<Cluster align="start">` if you want to use the layout primitive). See the Storybook stories under `Components/Stack`, `Components/Cluster`, `Components/Container`, `Components/Grid`, `Components/SectionRail` for visual examples and the `PageWrapper`/`SettingsSection`/`Dashboard`/`Realistic` realistic-usage stories for canonical compositions.

---

## A11y checks

Run `test-storybook` before a PR that touches `packages/ui/**`: it runs an axe accessibility scan against all stories via `@storybook/test-runner` + addon-a11y. Current setting: **`parameters.a11y.test = 'error'`** in `.storybook/preview.tsx`, so any axe violation fails the run.

### Accepted brand-color exception (Blaze Orange)

`color-contrast` is **enforced globally** — not disabled at the preview level. The one accepted deviation is Blaze Orange (`#FF5C00`): white text on it is 3.10:1, below AA's 4.5:1. The hex is non-negotiable and white-on-orange can't reach 4.5:1, so we keep the brand look and scope the exception per-story via `BRAND_ORANGE_A11Y` (`.storybook/a11y-overrides.ts`). Guardrails: never make orange the sole signal, reserve solid orange for large/bold text + icons + short labels (these pass 3:1), and no body copy on orange.

### Per-story overrides

```tsx
const meta: Meta<typeof MyThing> = {
  // ...
  parameters: {
    layout: "centered",
    a11y: {
      test: "off",                              // skip a11y entirely for one story
      // OR
      config: { rules: [{ id: "aria-required-children", enabled: false }] },  // disable one rule
    },
  },
};
```

Use `test: "off"` sparingly — only when a story intentionally demonstrates an invalid state. Document the reason in a comment.

The current per-story exemption in the codebase:

- **`command.stories.tsx`** — disables `aria-required-children`. cmdk's `CommandList` renders as `role="listbox"` with `role="presentation"` wrappers around `role="option"` items. Per WAI-ARIA 1.2, listbox MAY contain `group` containing `option`, so this is valid — axe just reads it too strictly. Rationale documented inline in the story file.

---

## Visual regression

A Chromatic visual-regression scan is available through `pnpm --filter @tokamak/ui run chromatic` when `CHROMATIC_PROJECT_TOKEN` is set; no workflow in this repository runs it. Visual diffs do not fail the command (`--exit-zero-on-changes`).

---

## Gotchas / FAQ

### Do I need `import * as React` in every file?

**No.** This package uses the automatic JSX runtime (`@vitejs/plugin-react` in Storybook, `jsx: "react-jsx"` in `tsconfig.json`), so JSX compiles without `React` in scope. Import from React only when you actually reference it:

- `import type * as React` — when you use only React *types* (`React.ComponentProps`, `React.ReactNode`).
- `import * as React` — when you call React APIs directly (`React.useState`, `React.useEffect`, `React.forwardRef`).
- nothing — when the file uses neither.

The Biome linter enforces this: a bare, unused `import * as React` is reported as an unused import.

> Historical note: earlier Storybook setups in this repo *did* require the namespace import, because the transform emitted `React.createElement(...)`. That's no longer true under the automatic runtime — verified by rendering every story (`test-storybook`). If you're updating an old example that still has the bare import, drop it.

### Why is `react`/`react-dom` marked optional in `peerDependenciesMeta`?

So a consumer that imports only the CSS tokens (`@import "@tokamak/ui/tokens.css"`) can do so without pnpm flagging an unsatisfiable React peer. This is intentional — see the `//peerDependenciesMeta` comment in `package.json`. Don't remove `optional: true` without rethinking tokens-only consumption.

### Why does the deps stage of the app Dockerfiles copy `packages/ui/src` before `pnpm install`?

`inject-workspace-packages=true` means pnpm copies workspace package contents into node_modules at install time. The deps stage needs `src/` present *before* the install, or the injected snapshot is incomplete. App Dockerfiles that build against `@tokamak/ui` (e.g. `infra/docker/tokamak/apps-web.Dockerfile`) all do this — keep the pattern symmetric if you touch them.

### When should I add a new primitive vs. compose existing ones in my app?

- **Add to `@tokamak/ui`** if: the primitive is a generic UI shape (button, card, dialog, etc.) with no app-specific business logic. Multiple apps would plausibly use it.
- **Keep in your app** if: the component knows about your app's domain (e.g. `chain-of-thought` is in tokamak-web because it understands AI reasoning step semantics, not because of its visual design).

Rule of thumb: if a designer would draw it the same way regardless of which Tokamak product you're in, it belongs in `@tokamak/ui`.

---

## Related

- **Showcase route inside `tokamak-web`** → `/design-system` — useful sanity check that primitives render correctly in the consuming app shell, complementing Storybook's isolated rendering.

## Workspace shell

Every Tokamak console renders inside `WorkspaceShell`: a collapsible rail (icon mode on
desktop, drawer on mobile, ⌘B / Ctrl+B), a 52px navbar with breadcrumbs and page-level
controls, and a centred content column. The shell is data-driven and router-agnostic —
the host passes `nav` groups and a `renderLink` so items become its router's `<Link>`.

Pair it with the primitives that make a workspace feel like one product:

| Need | Primitive |
|---|---|
| Brand lockup (Tokamak wordmark, optional product label) | `BrandLogo` |
| ⌘K jump box over routes and actions | `CommandPalette` + `CommandPaletteTrigger` |
| The signed-in person at the foot of the rail: account pages, theme, Log out | `WorkspaceAccountMenu` in the shell's `footer` |
| Light / dark / system, persisted, applied as the `.dark` class | `ThemeProvider` + `ThemeToggle` / `ThemeMenuRow` + `useTheme` |
| KPI tile with skeleton and semantic tone | `StatCard` |
| Page title block below the navbar | `PageHeader` (`as="h1"` once per page) |

Rules that keep the two apps looking like one:

- one `PageHeader as="h1"` per page, never an ad-hoc `<h1 className="text-2xl …">`;
- tables use `Table*`; empty states use `Empty*`; loading uses `Skeleton`; notices use
  `Alert` or `toast` — not bespoke divs;
- colours come from semantic tokens (`text-success`, `bg-warning/15`, `text-primary`) —
  `tools/design-system/check-palette-classes.mjs` reports every palette-scale class;
- icons take their size from the component that renders them; apps must not set a global
  `svg { width/height }`.
