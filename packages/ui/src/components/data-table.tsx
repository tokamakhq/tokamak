// TanStack Table integration for @tokamak/ui.
//
// We intentionally do NOT ship a <DataTable /> wrapper component. shadcn's
// design system, which @tokamak/ui follows, deliberately omits one because
// real data tables differ enough (selection rules, row-click navigation,
// sticky headers, conditional row styling, virtualization, drag-reorder)
// that any wrapper either locks consumers into one shape or becomes
// config-soup. Instead we expose:
//
//   1. The existing Table primitives — Table, TableHeader, TableBody,
//      TableRow, TableHead, TableCell — already exported by @tokamak/ui.
//   2. The @tanstack/react-table APIs re-exported below, so a consumer
//      can build a typed, sortable, paginated, selectable table from a
//      single `@tokamak/ui` import.
//
// The canonical recipe is demonstrated in data-table.stories.tsx.
//
// Consumers should rely on these re-exports rather than installing
// @tanstack/react-table separately. Two copies in node_modules at
// different versions can produce duplicate TypeScript declarations and
// subtle ColumnDef<T> incompatibilities. If a consumer ever needs an
// API not re-exported here (e.g. getExpandedRowModel, getGroupedRowModel,
// the Table generic type), add it to the re-export list in a follow-up
// PR rather than dual-installing.

export {
  flexRender,
  getCoreRowModel,
  // Re-exported for filtering recipes — consumers wiring up text or
  // faceted filters will need to pass `getFilteredRowModel()` into
  // useReactTable. Not demonstrated in the current stories.
  getFilteredRowModel,
  getPaginationRowModel,
  getSortedRowModel,
  useReactTable,
  createColumnHelper,
} from "@tanstack/react-table";

// The TanStack `Table<TData>` generic (the table-instance type) and
// `Row<TData>` are intentionally NOT re-exported here. They would shadow
// the Table and TableRow runtime components already exported by @tokamak/ui
// — a consumer doing `import { Table, Row, TableRow } from "@tokamak/ui"`
// would get two "table" / "row" concepts from one import, which is the
// kind of namespace collision that's hard to debug. Consumers that need
// these generics should import directly from @tanstack/react-table:
//   import type { Table, Row } from "@tanstack/react-table";
// Apply the same rule when adding new re-exports below — if the TanStack
// name collides with an existing @tokamak/ui component, prefer the @tokamak/ui
// component and document the omission here.
export type {
  CellContext,
  ColumnDef,
  ColumnFiltersState,
  HeaderContext,
  PaginationState,
  RowSelectionState,
  SortingState,
  VisibilityState,
} from "@tanstack/react-table";
