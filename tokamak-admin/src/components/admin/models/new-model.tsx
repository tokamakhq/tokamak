import { useState } from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { ArrowLeft, Loader2 } from "lucide-react";
import { Button, Checkbox, Input, Label, PageHeader, Textarea } from "@tokamak/ui";

import { catalogAdminService } from "@/services/admin-service";
import {
  errorText,
  CAPABILITIES,
  attributesFromDraft,
  emptyAttributesDraft,
  emptyPriceDraft,
  pricingFromDraft,
  type AttributesDraft,
  type PriceDraftRow,
} from "./catalog-model";
import { CatalogAccessGate } from "./catalog-access";
import { PriceEditor } from "./price-editor";
import { ReasonInput } from "./reason-dialog";

// The fields of a model, shared by the create page and the edit dialog.
export function ModelAttributesFields({
  draft,
  onChange,
  publicIdLocked,
}: {
  draft: AttributesDraft;
  onChange: (next: AttributesDraft) => void;
  publicIdLocked?: boolean;
}) {
  const text = (key: "public_id" | "display_name" | "family" | "context_length" | "max_completion_tokens" | "requires_feature_flag") =>
    (e: React.ChangeEvent<HTMLInputElement>) => onChange({ ...draft, [key]: e.target.value });

  return (
    <div className="grid gap-4">
      <div className="grid gap-1.5">
        <Label htmlFor="model-public-id">Public id</Label>
        <Input
          id="model-public-id"
          value={draft.public_id}
          onChange={text("public_id")}
          placeholder="vendor/model"
          disabled={publicIdLocked}
        />
        <p className="text-xs text-muted-foreground">
          {publicIdLocked
            ? "Fixed: the model has left draft."
            : "What callers send as the model. It can change while the model is a draft, and is fixed once it goes live."}
        </p>
      </div>
      <div className="grid gap-4 sm:grid-cols-2">
        <div className="grid gap-1.5">
          <Label htmlFor="model-display-name">Display name</Label>
          <Input id="model-display-name" value={draft.display_name} onChange={text("display_name")} />
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor="model-family">Family</Label>
          <Input id="model-family" value={draft.family} onChange={text("family")} />
        </div>
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor="model-description">Description</Label>
        <Textarea
          id="model-description"
          rows={2}
          value={draft.description}
          onChange={(e) => onChange({ ...draft, description: e.target.value })}
        />
      </div>
      <div className="grid gap-4 sm:grid-cols-3">
        <div className="grid gap-1.5">
          <Label htmlFor="model-context">Context length</Label>
          <Input id="model-context" inputMode="numeric" value={draft.context_length} onChange={text("context_length")} />
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor="model-max-out">Max output tokens</Label>
          <Input
            id="model-max-out"
            inputMode="numeric"
            value={draft.max_completion_tokens}
            onChange={text("max_completion_tokens")}
          />
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor="model-flag">Requires feature flag</Label>
          <Input id="model-flag" value={draft.requires_feature_flag} onChange={text("requires_feature_flag")} />
        </div>
      </div>
      <fieldset className="grid gap-2">
        <legend className="mb-1 text-sm font-medium">Capabilities</legend>
        <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
          {CAPABILITIES.map(([key, label]) => (
            <label key={key} className="flex items-center gap-2 text-sm">
              <Checkbox checked={draft[key]} onCheckedChange={(c) => onChange({ ...draft, [key]: c === true })} />
              {label}
            </label>
          ))}
        </div>
      </fieldset>
    </div>
  );
}

// Creates a draft model. Started from the discovery inbox it carries
// the discovered row, whose attributes prefill what is left empty here; it
// does not map the row; that is done on the model's page.
export function NewModel({ discoveredId, suggestedId }: { discoveredId?: number; suggestedId?: string }) {
  return (
    <CatalogAccessGate>
      <NewModelBody discoveredId={discoveredId} suggestedId={suggestedId} />
    </CatalogAccessGate>
  );
}

function NewModelBody({ discoveredId, suggestedId }: { discoveredId?: number; suggestedId?: string }) {
  const navigate = useNavigate();
  const [draft, setDraft] = useState<AttributesDraft>(() => ({
    ...emptyAttributesDraft(),
    public_id: suggestedId ?? "",
  }));
  const [withPrice, setWithPrice] = useState(false);
  const [priceRows, setPriceRows] = useState<PriceDraftRow[]>(emptyPriceDraft);
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const attrs = attributesFromDraft(draft);
  const price = pricingFromDraft(priceRows);
  const errors = [...attrs.errors, ...(withPrice ? price.errors : [])];
  const touched = draft.public_id !== "" || priceRows.some((r) => r.amount !== "");

  async function create() {
    setBusy(true);
    setError(null);
    try {
      const { public_id, ...rest } = attrs.value;
      // From a discovered row, an unticked capability means "take the
      // discovered value", not "no".
      if (discoveredId) {
        for (const [key] of CAPABILITIES) if (!rest[key]) delete rest[key];
      }
      const model = await catalogAdminService.createModel({
        ...rest,
        public_id: public_id ?? "",
        discovered_model_id: discoveredId,
        default_price: withPrice ? price.pricing : undefined,
        reason: reason.trim(),
      });
      await navigate({ to: "/models/$modelId", params: { modelId: String(model.id) } });
    } catch (err) {
      setError(errorText(err));
      setBusy(false);
    }
  }

  return (
    <div className="max-w-3xl space-y-6">
      <Button variant="ghost" size="sm" asChild>
        <Link to="/models">
          <ArrowLeft className="mr-2 h-4 w-4" />
          Models
        </Link>
      </Button>
      <PageHeader
        title="New model"
        description={
          discoveredId
            ? `Starts as a draft, prefilled from discovered model ${discoveredId}. Map the discovered model as an offering on the next page.`
            : "Starts as a draft: not listed, not served. Map offerings and set prices, then take it live."
        }
      />
      <ModelAttributesFields draft={draft} onChange={setDraft} />

      <div className="space-y-3 rounded-lg border p-4">
        <label className="flex items-center gap-2 text-sm font-medium">
          <Checkbox checked={withPrice} onCheckedChange={(c) => setWithPrice(c === true)} />
          Set a default sell price now
        </label>
        {withPrice && <PriceEditor rows={priceRows} onChange={setPriceRows} idPrefix="new-default" />}
      </div>

      <ReasonInput value={reason} onChange={setReason} id="new-model-reason" />
      {touched && errors.length > 0 && (
        <ul className="list-disc pl-5 text-sm text-destructive">
          {errors.map((e) => (
            <li key={e}>{e}</li>
          ))}
        </ul>
      )}
      {error && <p className="text-sm text-destructive" role="alert">{error}</p>}
      <Button onClick={() => void create()} disabled={busy || errors.length > 0 || reason.trim() === ""}>
        {busy && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
        Create draft model
      </Button>
    </div>
  );
}
