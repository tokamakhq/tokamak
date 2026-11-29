import type { InsightsReconciliation } from "./types";

export function ReconciliationPanel({ counts, loading = false, error = false }: { counts?: InsightsReconciliation; loading?: boolean; error?: boolean }) {
  if (loading || error) {
    return (
      <section aria-label="Session reconciliation" className="space-y-2 rounded-lg border p-4">
        <h2 className="text-sm font-semibold">Session reconciliation</h2>
        <p role={error ? "alert" : "status"}>{error ? "Could not load reconciliation counts" : "Loading reconciliation counts…"}</p>
      </section>
    );
  }
  const gaps = [
    { label: "Usage without telemetry", missing: counts?.usage_without_telemetry, total: counts?.usage_sessions },
    { label: "Telemetry without usage", missing: counts?.telemetry_without_usage, total: counts?.telemetry_sessions },
  ];
  return (
    <section aria-label="Session reconciliation" className="space-y-2 rounded-lg border p-4">
      <h2 className="text-sm font-semibold">Session reconciliation</h2>
      <div className="grid gap-3 sm:grid-cols-2">
        {gaps.map(({ label, missing, total }) => (
          <div key={label}>
            <p className="text-sm">{label}</p>
            <p className="font-semibold">{total && missing != null ? `${(100 * missing / total).toFixed(1)}%` : "Not available"}</p>
            <p className="text-xs text-muted-foreground">{total != null && missing != null ? `${missing} of ${total} sessions` : "Reconciliation counts unavailable"}</p>
          </div>
        ))}
      </div>
      <p className="text-xs text-muted-foreground">Selected window and filters. Usage means linked gateway-metered requests; telemetry means accepted client records. Reconciliation may lag. These gaps are not billing errors or wallet debits.</p>
    </section>
  );
}
