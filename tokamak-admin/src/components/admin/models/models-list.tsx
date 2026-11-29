import { useEffect, useState } from "react";
import { Link } from "@tanstack/react-router";
import { Inbox, Loader2, Plus, RefreshCw, Search } from "lucide-react";
import {
  Badge,
  Button,
  Input,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@tokamak/ui";

import { useCatalogAdminStore } from "@/stores/catalog-admin-store";
import { microToDisplay, summarisePrice, unitLabel } from "./catalog-model";
import { CatalogAccessGate } from "./catalog-access";

export function LifecycleBadge({ lifecycle }: { lifecycle: CatalogLifecycle }) {
  const variant = lifecycle === "live" ? "default" : lifecycle === "draft" ? "secondary" : "outline";
  return <Badge variant={variant}>{lifecycle}</Badge>;
}

function costRangeText(ranges: CatalogUnitRange[]): string {
  if (ranges.length === 0) return "No cost";
  return ranges
    .map((r) => {
      const min = microToDisplay(r.unit, r.min_amount_micro_usd);
      const max = microToDisplay(r.unit, r.max_amount_micro_usd);
      return `${unitLabel(r.unit)} $${min === max ? min : `${min}–${max}`}`;
    })
    .join(" · ");
}

const ALL = "all";

// The Models area's front page: every model, its lifecycle, its
// default sell price, what its offerings cost, and how many can serve.
export function ModelsList() {
  return (
    <CatalogAccessGate>
      <ModelsListBody />
    </CatalogAccessGate>
  );
}

function ModelsListBody() {
  const models = useCatalogAdminStore((s) => s.models);
  const status = useCatalogAdminStore((s) => s.listStatus);
  const listError = useCatalogAdminStore((s) => s.listError);
  const filters = useCatalogAdminStore((s) => s.filters);
  const loadModels = useCatalogAdminStore((s) => s.loadModels);
  const [query, setQuery] = useState(filters.q ?? "");

  useEffect(() => {
    void loadModels();
  }, [loadModels]);

  // Search as the operator types, a beat after they stop.
  useEffect(() => {
    if ((filters.q ?? "") === query) return;
    const t = setTimeout(() => void loadModels({ ...filters, q: query }), 300);
    return () => clearTimeout(t);
  }, [query, filters, loadModels]);

  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Models"
        description="What the platform sells. In the default sync mode a provider's sync still adds models and offerings that are served; in inbox mode it only discovers them and an admin maps offerings. Here an admin sets prices, orders offerings, and takes models live or retires them."
        actions={
          <div className="flex gap-2">
            <Button variant="outline" asChild>
              <Link to="/models/discovery">
                <Inbox className="mr-2 h-4 w-4" />
                Discovery inbox
              </Link>
            </Button>
            <Button asChild>
              <Link to="/models/new">
                <Plus className="mr-2 h-4 w-4" />
                New model
              </Link>
            </Button>
          </div>
        }
      />

      <div className="flex flex-wrap items-center gap-3">
        <div className="relative min-w-[220px] max-w-sm flex-1">
          <Search className="absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" />
          <Input
            className="pl-9"
            placeholder="Search by id or name"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
          />
        </div>
        <Select
          value={filters.lifecycle ?? ALL}
          onValueChange={(v) =>
            void loadModels({ ...filters, lifecycle: v === ALL ? undefined : (v as CatalogLifecycle) })
          }
        >
          <SelectTrigger className="w-40" aria-label="Lifecycle">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value={ALL}>Every lifecycle</SelectItem>
            <SelectItem value="draft">Draft</SelectItem>
            <SelectItem value="live">Live</SelectItem>
            <SelectItem value="retired">Retired</SelectItem>
          </SelectContent>
        </Select>
        <Button variant="outline" onClick={() => void loadModels()}>
          <RefreshCw className="mr-2 h-4 w-4" />
          Refresh
        </Button>
      </div>

      {status === "error" && (
        <p className="text-sm text-destructive" role="alert">
          {listError}
        </p>
      )}

      <div className="overflow-hidden rounded-lg border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Model</TableHead>
              <TableHead>Lifecycle</TableHead>
              <TableHead>Default sell price</TableHead>
              <TableHead>Cost across offerings</TableHead>
              <TableHead className="text-right">Eligible / offerings</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {status === "loading" && models.length === 0 ? (
              <TableRow>
                <TableCell colSpan={5} className="py-10 text-center">
                  <Loader2 className="mx-auto h-5 w-5 animate-spin text-muted-foreground" />
                </TableCell>
              </TableRow>
            ) : models.length === 0 ? (
              <TableRow>
                <TableCell colSpan={5} className="py-10 text-center text-muted-foreground">
                  No model matches.
                </TableCell>
              </TableRow>
            ) : (
              models.map((m) => (
                <TableRow key={m.id}>
                  <TableCell>
                    <Link
                      to="/models/$modelId"
                      params={{ modelId: String(m.id) }}
                      className="font-medium hover:underline"
                    >
                      <code className="text-sm">{m.public_id}</code>
                    </Link>
                    {m.display_name !== m.public_id && (
                      <div className="text-xs text-muted-foreground">{m.display_name}</div>
                    )}
                  </TableCell>
                  <TableCell>
                    <LifecycleBadge lifecycle={m.lifecycle} />
                  </TableCell>
                  <TableCell className="text-xs">{summarisePrice(m.default_sell_price)}</TableCell>
                  <TableCell className="text-xs text-muted-foreground">{costRangeText(m.cost_range)}</TableCell>
                  <TableCell className="text-right tabular-nums">
                    <span className={m.lifecycle === "live" && m.eligible_offering_count === 0 ? "text-destructive" : ""}>
                      {m.eligible_offering_count}
                    </span>{" "}
                    / {m.offering_count}
                  </TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
    </div>
  );
}
