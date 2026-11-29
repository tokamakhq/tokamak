import * as React from "react";
import type { Meta, StoryObj } from "@storybook/react";
import { ArrowUpDown } from "lucide-react";

import { BRAND_ORANGE_A11Y } from "../../.storybook/a11y-overrides";
import { Badge } from "./badge";
import { Button } from "./button";
import { Checkbox } from "./checkbox";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "./table";
import {
  createColumnHelper,
  flexRender,
  getCoreRowModel,
  getFilteredRowModel,
  getPaginationRowModel,
  getSortedRowModel,
  useReactTable,
  type ColumnDef,
  type RowSelectionState,
  type SortingState,
} from "./data-table";

const meta: Meta = {
  title: "Components/DataTable",
  parameters: {
    layout: "padded",
    docs: {
      description: {
        component:
          '@tokamak/ui does not ship a `<DataTable>` wrapper component on purpose — see `data-table.tsx` for the rationale. Instead, the package re-exports the `@tanstack/react-table` APIs you need, and the recipe below shows how to compose them with the existing `Table` primitives. Copy this pattern into your app and customize as needed.\n\n**Do not separately install `@tanstack/react-table` in your app.** Consume the re-exports from `@tokamak/ui` directly (`import { useReactTable, ColumnDef, … } from "@tokamak/ui"`). Dual-installing creates two copies in `node_modules` at potentially different versions, which produces duplicate TypeScript declarations and subtle `ColumnDef<T>` incompatibilities. If you need an API not re-exported here (e.g. `getExpandedRowModel`), add it to the re-export list in `data-table.tsx` rather than installing the package separately.',
      },
    },
  },
};

export default meta;
type Story = StoryObj;

interface Robot {
  id: string;
  name: string;
  environment: string;
  status: "online" | "degraded" | "offline";
  battery: number;
}

const robots: Robot[] = [
  {
    id: "r-1",
    name: "asimov-01",
    environment: "production",
    status: "online",
    battery: 92,
  },
  {
    id: "r-2",
    name: "asimov-02",
    environment: "production",
    status: "online",
    battery: 78,
  },
  {
    id: "r-3",
    name: "asimov-03",
    environment: "staging",
    status: "degraded",
    battery: 41,
  },
  {
    id: "r-4",
    name: "asimov-04",
    environment: "production",
    status: "online",
    battery: 88,
  },
  {
    id: "r-5",
    name: "asimov-05",
    environment: "dev",
    status: "offline",
    battery: 0,
  },
  {
    id: "r-6",
    name: "asimov-06",
    environment: "production",
    status: "online",
    battery: 65,
  },
  {
    id: "r-7",
    name: "asimov-07",
    environment: "staging",
    status: "online",
    battery: 73,
  },
  {
    id: "r-8",
    name: "asimov-08",
    environment: "production",
    status: "degraded",
    battery: 22,
  },
  {
    id: "r-9",
    name: "asimov-09",
    environment: "dev",
    status: "online",
    battery: 51,
  },
  {
    id: "r-10",
    name: "asimov-10",
    environment: "production",
    status: "online",
    battery: 99,
  },
  {
    id: "r-11",
    name: "asimov-11",
    environment: "staging",
    status: "offline",
    battery: 0,
  },
  {
    id: "r-12",
    name: "asimov-12",
    environment: "production",
    status: "online",
    battery: 84,
  },
];

const statusVariant = (s: Robot["status"]) =>
  s === "online" ? "default" : s === "degraded" ? "secondary" : "destructive";

// Minimal table — no sorting, no pagination. The shortest copy-paste-able recipe.
export const Basic: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => {
    const data = React.useMemo(() => robots.slice(0, 5), []);

    const columns = React.useMemo<ColumnDef<Robot>[]>(
      () => [
        { accessorKey: "name", header: "Name" },
        { accessorKey: "environment", header: "Environment" },
        {
          accessorKey: "status",
          header: "Status",
          cell: ({ row }) => (
            <Badge variant={statusVariant(row.original.status)}>
              {row.original.status}
            </Badge>
          ),
        },
      ],
      [],
    );

    const table = useReactTable({
      data,
      columns,
      getCoreRowModel: getCoreRowModel(),
    });

    return (
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            {table.getHeaderGroups().map((headerGroup) => (
              <TableRow key={headerGroup.id}>
                {headerGroup.headers.map((header) => (
                  <TableHead key={header.id} colSpan={header.colSpan}>
                    {header.isPlaceholder
                      ? null
                      : flexRender(
                          header.column.columnDef.header,
                          header.getContext(),
                        )}
                  </TableHead>
                ))}
              </TableRow>
            ))}
          </TableHeader>
          <TableBody>
            {table.getRowModel().rows.map((row) => (
              <TableRow key={row.id}>
                {row.getVisibleCells().map((cell) => (
                  <TableCell key={cell.id}>
                    {flexRender(cell.column.columnDef.cell, cell.getContext())}
                  </TableCell>
                ))}
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </div>
    );
  },
};

// Empty-state row pattern. Spans all visible columns and matches the
// styling of normal rows.
export const Empty: Story = {
  render: () => {
    const columns = React.useMemo<ColumnDef<Robot>[]>(
      () => [
        { accessorKey: "name", header: "Name" },
        { accessorKey: "environment", header: "Environment" },
        { accessorKey: "status", header: "Status" },
      ],
      [],
    );

    const table = useReactTable({
      data: [] as Robot[],
      columns,
      getCoreRowModel: getCoreRowModel(),
    });

    return (
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            {table.getHeaderGroups().map((headerGroup) => (
              <TableRow key={headerGroup.id}>
                {headerGroup.headers.map((header) => (
                  <TableHead key={header.id}>
                    {flexRender(
                      header.column.columnDef.header,
                      header.getContext(),
                    )}
                  </TableHead>
                ))}
              </TableRow>
            ))}
          </TableHeader>
          <TableBody>
            <TableRow>
              <TableCell
                colSpan={table.getVisibleLeafColumns().length}
                className="text-muted-foreground h-24 text-center"
              >
                No robots found. Try adjusting your filters.
              </TableCell>
            </TableRow>
          </TableBody>
        </Table>
      </div>
    );
  },
};

// Full recipe — sortable columns, row selection, pagination, custom cells.
// This is the comprehensive example. Copy and remove the pieces you don't need.
export const Recipe: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => {
    const [sorting, setSorting] = React.useState<SortingState>([]);
    const [rowSelection, setRowSelection] = React.useState<RowSelectionState>(
      {},
    );

    const columns = React.useMemo<ColumnDef<Robot>[]>(
      () => [
        {
          id: "select",
          header: ({ table }) => (
            <Checkbox
              checked={
                table.getIsAllPageRowsSelected() ||
                (table.getIsSomePageRowsSelected() && "indeterminate")
              }
              onCheckedChange={(value) =>
                table.toggleAllPageRowsSelected(!!value)
              }
              aria-label="Select all rows on this page"
            />
          ),
          cell: ({ row }) => (
            <Checkbox
              checked={row.getIsSelected()}
              onCheckedChange={(value) => row.toggleSelected(!!value)}
              aria-label={`Select row ${row.original.name}`}
            />
          ),
          enableSorting: false,
        },
        {
          accessorKey: "name",
          header: ({ column }) => (
            <Button
              variant="ghost"
              size="sm"
              className="-ml-3 h-8"
              onClick={() =>
                column.toggleSorting(column.getIsSorted() === "asc")
              }
            >
              Name
              <ArrowUpDown className="ml-2 size-3.5" />
            </Button>
          ),
        },
        { accessorKey: "environment", header: "Environment" },
        {
          accessorKey: "status",
          header: "Status",
          cell: ({ row }) => (
            <Badge variant={statusVariant(row.original.status)}>
              {row.original.status}
            </Badge>
          ),
        },
        {
          accessorKey: "battery",
          header: ({ column }) => (
            <Button
              variant="ghost"
              size="sm"
              className="-mr-3 ml-auto flex h-8"
              onClick={() =>
                column.toggleSorting(column.getIsSorted() === "asc")
              }
            >
              Battery
              <ArrowUpDown className="ml-2 size-3.5" />
            </Button>
          ),
          cell: ({ row }) => (
            <div className="text-right tabular-nums">
              {row.original.battery}%
            </div>
          ),
        },
      ],
      [],
    );

    const table = useReactTable({
      data: robots,
      columns,
      state: { sorting, rowSelection },
      onSortingChange: setSorting,
      onRowSelectionChange: setRowSelection,
      // initialState is read once on mount. For dynamic pagination control,
      // move this into `state.pagination` and add `onPaginationChange`.
      initialState: { pagination: { pageSize: 5 } },
      getCoreRowModel: getCoreRowModel(),
      getSortedRowModel: getSortedRowModel(),
      getPaginationRowModel: getPaginationRowModel(),
      // Wired up even though no text/faceted filters are demonstrated here —
      // it keeps `getFilteredRowModel()`/`getFilteredSelectedRowModel()` below
      // honest, and lets consumers add filters without restructuring this call.
      getFilteredRowModel: getFilteredRowModel(),
    });

    const selectedCount = table.getFilteredSelectedRowModel().rows.length;
    const totalCount = table.getFilteredRowModel().rows.length;

    return (
      <div className="space-y-3">
        <div className="rounded-md border">
          <Table>
            <TableHeader>
              {table.getHeaderGroups().map((headerGroup) => (
                <TableRow key={headerGroup.id}>
                  {headerGroup.headers.map((header) => (
                    <TableHead key={header.id} colSpan={header.colSpan}>
                      {header.isPlaceholder
                        ? null
                        : flexRender(
                            header.column.columnDef.header,
                            header.getContext(),
                          )}
                    </TableHead>
                  ))}
                </TableRow>
              ))}
            </TableHeader>
            <TableBody>
              {table.getRowModel().rows.length ? (
                table.getRowModel().rows.map((row) => (
                  <TableRow
                    key={row.id}
                    data-state={row.getIsSelected() ? "selected" : undefined}
                  >
                    {row.getVisibleCells().map((cell) => (
                      <TableCell key={cell.id}>
                        {flexRender(
                          cell.column.columnDef.cell,
                          cell.getContext(),
                        )}
                      </TableCell>
                    ))}
                  </TableRow>
                ))
              ) : (
                <TableRow>
                  <TableCell
                    colSpan={table.getVisibleLeafColumns().length}
                    className="text-muted-foreground h-24 text-center"
                  >
                    No results.
                  </TableCell>
                </TableRow>
              )}
            </TableBody>
          </Table>
        </div>

        <div className="flex items-center justify-between text-sm">
          <span className="text-muted-foreground">
            {selectedCount > 0
              ? `${selectedCount} of ${totalCount} row(s) selected.`
              : `${totalCount} row(s)`}
          </span>
          <div className="flex items-center gap-2">
            <span className="text-muted-foreground tabular-nums">
              Page {table.getState().pagination.pageIndex + 1} of{" "}
              {Math.max(table.getPageCount(), 1)}
            </span>
            <Button
              variant="outline"
              size="sm"
              onClick={() => table.previousPage()}
              disabled={!table.getCanPreviousPage()}
            >
              Previous
            </Button>
            <Button
              variant="outline"
              size="sm"
              onClick={() => table.nextPage()}
              disabled={!table.getCanNextPage()}
            >
              Next
            </Button>
          </div>
        </div>
      </div>
    );
  },
};

// `createColumnHelper` — typed column builder. Trade plain `ColumnDef<T>[]`
// for a helper that knows your data shape, so `accessor('namee', …)` is a
// typecheck error and `cell` callbacks get typed `getValue()` for free. Same
// runtime behavior; meaningfully better authoring DX on tables with many
// columns or non-trivial cell types.
export const TypedColumns: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => {
    const columnHelper = React.useMemo(() => createColumnHelper<Robot>(), []);

    const columns = React.useMemo(
      () => [
        columnHelper.accessor("name", { header: "Name" }),
        columnHelper.accessor("environment", { header: "Environment" }),
        columnHelper.accessor("status", {
          header: "Status",
          cell: ({ getValue }) => (
            <Badge
              variant={
                getValue() === "online"
                  ? "default"
                  : getValue() === "degraded"
                    ? "secondary"
                    : "destructive"
              }
            >
              {getValue()}
            </Badge>
          ),
        }),
        columnHelper.accessor("battery", {
          header: () => <div className="text-right">Battery</div>,
          cell: ({ getValue }) => (
            <div className="text-right tabular-nums">{getValue()}%</div>
          ),
        }),
        columnHelper.display({
          id: "actions",
          header: () => <div className="text-right">Actions</div>,
          cell: ({ row }) => (
            <div className="text-right">
              <Button
                size="sm"
                variant="ghost"
                onClick={() => console.log("inspect", row.original.id)}
              >
                Inspect
              </Button>
            </div>
          ),
        }),
      ],
      [columnHelper],
    );

    const data = React.useMemo(() => robots.slice(0, 5), []);

    const table = useReactTable({
      data,
      columns,
      getCoreRowModel: getCoreRowModel(),
    });

    return (
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            {table.getHeaderGroups().map((headerGroup) => (
              <TableRow key={headerGroup.id}>
                {headerGroup.headers.map((header) => (
                  <TableHead key={header.id} colSpan={header.colSpan}>
                    {header.isPlaceholder
                      ? null
                      : flexRender(
                          header.column.columnDef.header,
                          header.getContext(),
                        )}
                  </TableHead>
                ))}
              </TableRow>
            ))}
          </TableHeader>
          <TableBody>
            {table.getRowModel().rows.map((row) => (
              <TableRow key={row.id}>
                {row.getVisibleCells().map((cell) => (
                  <TableCell key={cell.id}>
                    {flexRender(cell.column.columnDef.cell, cell.getContext())}
                  </TableCell>
                ))}
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </div>
    );
  },
};
