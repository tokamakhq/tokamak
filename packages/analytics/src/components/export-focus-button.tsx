import { useState } from "react";
import { Download, Loader2 } from "lucide-react";
import { Button, toast } from "@tokamak/ui";
import type { AnalyticsQuery, AnalyticsSource } from "../types";

// Export the current window as a FOCUS 1.2 CSV — the FinOps Foundation's open
// cost-and-usage shape that FinOps tooling ingests for cloud bills. The button
// fetches with the app's credentials and hands the browser a file; a plain link
// could not carry the bearer token.

export function focusFilename(query: AnalyticsQuery, ext: "csv" | "json"): string {
  const day = (s: string) => s.slice(0, 10);
  return `tokamak-focus-${day(query.window.start)}_${day(query.window.end)}.${ext}`;
}

export function ExportFocusButton({ source, query }: { source: AnalyticsSource; query: AnalyticsQuery }) {
  const [busy, setBusy] = useState(false);
  const exportFocus = source.exportFocus;
  if (!exportFocus) return null;

  const run = async () => {
    setBusy(true);
    try {
      const blob = await exportFocus(query, "csv");
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = focusFilename(query, "csv");
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
      toast.success("FOCUS export downloaded");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Export failed");
    } finally {
      setBusy(false);
    }
  };

  return (
    <Button
      variant="outline"
      size="sm"
      onClick={run}
      disabled={busy}
      title="Download this window as a FOCUS 1.2 CSV (FinOps Open Cost and Usage Specification)"
      data-testid="export-focus"
    >
      {busy ? <Loader2 className="size-3.5 animate-spin" aria-hidden /> : <Download className="size-3.5" aria-hidden />}
      Export FOCUS
    </Button>
  );
}
