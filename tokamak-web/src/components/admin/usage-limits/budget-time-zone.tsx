import { useState } from "react";
import { Globe } from "lucide-react";
import { Button, toast } from "@tokamak/ui";
import { commonTimeZones } from "./shared";

// The organization's default zone for new budgets. Changing it never moves an
// existing budget: each budget keeps the zone it was written with.
export function BudgetTimeZoneControl({
  zone,
  save,
  onSaved,
}: {
  zone: string;
  save: (zone: string) => Promise<string>;
  onSaved: () => void;
}) {
  const [editing, setEditing] = useState(false);
  const [value, setValue] = useState(zone);
  const [pending, setPending] = useState(false);
  const zones = [...new Set([zone, Intl.DateTimeFormat().resolvedOptions().timeZone, ...commonTimeZones])];
  if (!editing)
    return (
      <p className="flex items-center gap-1.5 text-xs text-muted-foreground" data-testid="budget-default-zone">
        <Globe className="size-3.5" aria-hidden="true" />
        New budgets use <span className="font-medium text-foreground">{zone}</span>
        <button
          type="button"
          className="underline"
          onClick={() => {
            // Start from the zone as it is now, not as it was on first render.
            setValue(zone);
            setEditing(true);
          }}
        >
          change
        </button>
      </p>
    );
  return (
    <div className="flex flex-wrap items-center gap-2 text-xs">
      <label htmlFor="budget-default-zone" className="text-muted-foreground">
        Default time zone
      </label>
      <select
        id="budget-default-zone"
        className="h-8 rounded-md border border-input bg-background px-2 text-sm"
        value={value}
        onChange={(e) => setValue(e.target.value)}
      >
        {zones.map((z) => (
          <option key={z} value={z}>
            {z}
          </option>
        ))}
      </select>
      <Button
        type="button"
        size="sm"
        disabled={pending}
        onClick={async () => {
          setPending(true);
          try {
            await save(value);
            toast.success("Default time zone saved. Existing budgets keep theirs.");
            setEditing(false);
            onSaved();
          } catch (e) {
            toast.error(e instanceof Error ? e.message : "Time zone could not be saved");
          } finally {
            setPending(false);
          }
        }}
      >
        Save
      </Button>
      <Button type="button" size="sm" variant="ghost" disabled={pending} onClick={() => setEditing(false)}>
        Cancel
      </Button>
    </div>
  );
}
