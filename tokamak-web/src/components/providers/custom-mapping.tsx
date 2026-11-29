import { useState } from "react";
import { Plus, X } from "lucide-react";
import { Button, Input, Label } from "@tokamak/ui";

import type { ProviderKind } from "@/services/byok-service";
import { customMappingError, type CustomMappingRow } from "./byok-model";

// A custom mapping sends a Tokamak model to an upstream id the template does
// not use, e.g. a pinned snapshot. The Tokamak id must exist in the catalog and
// belong to the key's provider; the server checks both, and these rules catch
// what can be caught before a request.

function MappingInputs({ kind, row, onChange, idPrefix }: { kind: ProviderKind; row: CustomMappingRow; onChange: (row: CustomMappingRow) => void; idPrefix: string }) {
  return (
    <>
      <div className="min-w-0 flex-1 space-y-1">
        <Label htmlFor={`${idPrefix}-model`} className="text-[11px] text-muted-foreground">Tokamak model</Label>
        <Input
          id={`${idPrefix}-model`}
          value={row.model_public_id}
          placeholder={kind === "anthropic" ? "anthropic/claude-sonnet-5" : "openai/gpt-6-sol"}
          onChange={(e) => onChange({ ...row, model_public_id: e.target.value })}
          className="font-mono text-xs"
        />
      </div>
      <div className="min-w-0 flex-1 space-y-1">
        <Label htmlFor={`${idPrefix}-upstream`} className="text-[11px] text-muted-foreground">Sent upstream as</Label>
        <Input
          id={`${idPrefix}-upstream`}
          value={row.upstream_model_id}
          placeholder={kind === "anthropic" ? "claude-sonnet-5-20260801" : "gpt-6-sol-2026-08-01"}
          onChange={(e) => onChange({ ...row, upstream_model_id: e.target.value })}
          className="font-mono text-xs"
        />
      </div>
    </>
  );
}

/** The add-key wizard's custom rows (mock 04). */
export function CustomMappingEditor({ kind, rows, onChange }: { kind: ProviderKind; rows: CustomMappingRow[]; onChange: (rows: CustomMappingRow[]) => void }) {
  return (
    <div className="space-y-3 rounded-xl border border-dashed border-border p-3" data-testid="byok-custom-mapping">
      <div className="flex items-start justify-between gap-3">
        <div>
          <p className="text-sm font-medium">Custom mapping</p>
          <p className="text-xs text-muted-foreground">Map a Tokamak model to a different upstream id, e.g. a pinned snapshot. The Tokamak id must exist in the catalog.</p>
        </div>
        <Button size="sm" variant="outline" onClick={() => onChange([...rows, { model_public_id: "", upstream_model_id: "" }])} data-testid="byok-add-mapping">
          <Plus aria-hidden /> Add mapping
        </Button>
      </div>
      {rows.map((row, i) => {
        const error = customMappingError(kind, row);
        return (
          <div key={i} className="space-y-1">
            <div className="flex items-end gap-2">
              <MappingInputs kind={kind} row={row} idPrefix={`byok-custom-${i}`} onChange={(next) => onChange(rows.map((r, j) => (j === i ? next : r)))} />
              <Button size="icon" variant="ghost" aria-label="Remove mapping" onClick={() => onChange(rows.filter((_, j) => j !== i))}>
                <X aria-hidden />
              </Button>
            </div>
            {error && <p className="text-xs text-destructive">{error}</p>}
          </div>
        );
      })}
    </div>
  );
}

/** One custom row added to an existing key (key detail). */
export function AddMappingForm({ kind, busy, onAdd }: { kind: ProviderKind; busy: boolean; onAdd: (row: CustomMappingRow) => Promise<boolean> }) {
  const [open, setOpen] = useState(false);
  const [row, setRow] = useState<CustomMappingRow>({ model_public_id: "", upstream_model_id: "" });
  const error = customMappingError(kind, row);
  const complete = row.model_public_id.trim() !== "" && row.upstream_model_id.trim() !== "" && !error;
  if (!open) {
    return (
      <Button size="sm" variant="outline" onClick={() => setOpen(true)} data-testid="byok-detail-add-mapping">
        <Plus aria-hidden /> Add mapping
      </Button>
    );
  }
  return (
    <div className="space-y-2 rounded-xl border border-dashed border-border p-3" data-testid="byok-detail-mapping-form">
      <div className="flex items-end gap-2">
        <MappingInputs kind={kind} row={row} idPrefix="byok-detail-mapping" onChange={setRow} />
      </div>
      {error && <p className="text-xs text-destructive">{error}</p>}
      <div className="flex justify-end gap-2">
        <Button size="sm" variant="ghost" onClick={() => setOpen(false)}>Cancel</Button>
        <Button
          size="sm"
          disabled={!complete || busy}
          onClick={async () => {
            if (await onAdd(row)) {
              setRow({ model_public_id: "", upstream_model_id: "" });
              setOpen(false);
            }
          }}
        >
          Save mapping
        </Button>
      </div>
    </div>
  );
}
