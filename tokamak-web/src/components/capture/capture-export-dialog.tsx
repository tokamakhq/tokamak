import { useEffect, useMemo, useState } from "react";
import { useNavigate } from "@tanstack/react-router";
import { Lock } from "lucide-react";
import {
  Button,
  Checkbox,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
  ToggleGroup,
  ToggleGroupItem,
  toast,
} from "@tokamak/ui";
import { formatInt } from "@tokamak/analytics";

import { captureService, selfCaptureService, type CaptureExport, type ExportFormat, type ExportMedia, type ExportPreview, type ExportRequest, type ExportScope } from "@/services/capture-service";
import { errorMessage } from "./capture-access";
import { formatBytes } from "./capture-model";
import { Choice, TagInput } from "./capture-ui";

// Export training dataset: one trajectory per session, written to the
// organization's destination under exports/<id>/ with a dataset card and a
// manifest written last. Filters are flags; nothing is deleted. The preview
// line asks the server what the current choice would write, debounced.

const FORMATS: { value: ExportFormat; title: string; body: string }[] = [
  { value: "atif", title: "ATIF v1.8", body: "Lossless. System step, tool definitions, compaction, subagents. SkyRL, NeMo, ADP." },
  { value: "trl", title: "TRL / OpenAI", body: "{messages, tools} JSONL, assistant-only loss. SFTTrainer, OpenAI SFT." },
  { value: "lerobot", title: "LeRobot parquet", body: "Episode = session, frame = request. openpi, GR00T loaders." },
  { value: "sharegpt", title: "ShareGPT", body: "Legacy, lossy." },
  { value: "native", title: "Native", body: "Raw records, blocks rehydrated." },
];

const MAX_TURNS = 100;
const MAX_TOKENS = 80_000;

export interface ExportDefaults {
  from: string;
  to: string;
  tags: string[];
  userIds: string[];
  /** Export exactly these sessions (the session page's "Export this session"). */
  sessionKeys?: string[];
}

/** YYYY-MM-DD in local time for a date input. */
function dayOf(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

/** Local day bounds as RFC3339: the start of `from`, the end of `to`. */
function dayBounds(from: string, to: string): { from: string; to: string } {
  const start = new Date(`${from}T00:00:00`);
  const end = new Date(`${to}T00:00:00`);
  end.setDate(end.getDate() + 1);
  return { from: start.toISOString(), to: end.toISOString() };
}

/** The two export surfaces: an administrator's (org) and a member's own (self). */
const SURFACE: Record<ExportScope, { create: (req: ExportRequest) => Promise<CaptureExport>; preview: (req: ExportRequest) => Promise<ExportPreview> }> = {
  org: { create: captureService.createExport, preview: captureService.previewExport },
  self: { create: selfCaptureService.createExport, preview: selfCaptureService.previewExport },
};

export interface ExportDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  defaults: ExportDefaults;
  title?: string;
  /**
   * self: the member's own requests only — no person filter, no annotations,
   * the /v1/me/captures surface; the server pins the subject either way.
   */
  scope?: ExportScope;
  /** Called with the queued export instead of opening the organization's exports list. */
  onCreated?: (created: CaptureExport) => void;
}

export function ExportDialog({ open, onOpenChange, defaults, title, scope = "org", onCreated }: ExportDialogProps) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      {open ? (
        <DialogContent className="max-h-[92vh] overflow-y-auto sm:max-w-2xl">
          <ExportForm defaults={defaults} title={title ?? (scope === "self" ? "Export my data" : "Export training dataset")} scope={scope} onCreated={onCreated} onDone={() => onOpenChange(false)} />
        </DialogContent>
      ) : null}
    </Dialog>
  );
}

function ExportForm({ defaults, title, scope, onCreated, onDone }: { defaults: ExportDefaults; title: string; scope: ExportScope; onCreated?: (created: CaptureExport) => void; onDone: () => void }) {
  const self = scope === "self";
  const navigate = useNavigate();
  const [format, setFormat] = useState<ExportFormat>("atif");
  const [fromDay, setFromDay] = useState(dayOf(defaults.from));
  const [toDay, setToDay] = useState(dayOf(defaults.to));
  const [tags, setTags] = useState(defaults.tags);
  const [resolvedOnly, setResolvedOnly] = useState(false);
  const [capTurns, setCapTurns] = useState(false);
  const [capTokens, setCapTokens] = useState(false);
  const [dropLimitExits, setDropLimitExits] = useState(false);
  const [onePerTask, setOnePerTask] = useState(false);
  const [stripEphemeral, setStripEphemeral] = useState(false);
  const [media, setMedia] = useState<ExportMedia>("ref");
  const [annotations, setAnnotations] = useState(false);
  const [busy, setBusy] = useState(false);

  const valid = Boolean(fromDay && toDay && fromDay <= toDay);
  const request: ExportRequest | null = useMemo(() => {
    if (!valid) return null;
    return {
      ...dayBounds(fromDay, toDay),
      tags,
      user_ids: self ? [] : defaults.userIds,
      ...(defaults.sessionKeys?.length ? { session_keys: defaults.sessionKeys } : {}),
      format,
      filters: {
        resolved_only: resolvedOnly,
        max_turns: capTurns ? MAX_TURNS : 0,
        max_tokens: capTokens ? MAX_TOKENS : 0,
        drop_limit_exits: dropLimitExits,
        one_per_task: onePerTask,
        strip_ephemeral_system: stripEphemeral,
      },
      media,
      annotations: self ? false : annotations,
    };
  }, [valid, fromDay, toDay, tags, defaults.userIds, defaults.sessionKeys, format, resolvedOnly, capTurns, capTokens, dropLimitExits, onePerTask, stripEphemeral, media, annotations, self]);

  const preview = useExportPreview(scope, request);

  const start = async () => {
    if (!request) return;
    setBusy(true);
    try {
      const created = await SURFACE[scope].create(request);
      toast.success(`Export ${created.id} queued`);
      onDone();
      if (onCreated) onCreated(created);
      else void navigate({ to: "/insights/captures/exports" });
    } catch (err) {
      toast.error(errorMessage(err, "The export could not be started."));
    } finally {
      setBusy(false);
    }
  };

  const flag = (id: string, label: string, checked: boolean, set: (v: boolean) => void) => (
    <label htmlFor={id} className="flex cursor-pointer items-center gap-2 text-sm">
      <Checkbox id={id} checked={checked} onCheckedChange={(v) => set(v === true)} />
      {label}
    </label>
  );

  return (
    <>
      <DialogHeader>
        <DialogTitle>{title}</DialogTitle>
        <DialogDescription>
          {self ? (
            <>One trajectory per session you worked in. Written to your organization&apos;s destination under <code className="font-mono text-xs">exports/&lt;id&gt;/</code>; its administrators can see it too.</>
          ) : (
            <>One trajectory per session. Written to your destination under <code className="font-mono text-xs">exports/&lt;id&gt;/</code> with a dataset card and a manifest written last.</>
          )}
        </DialogDescription>
      </DialogHeader>

      <div className="space-y-5">
        {self ? (
          <p data-testid="self-scope-banner" className="flex items-start gap-2 rounded-lg border border-border bg-muted/40 px-3 py-2.5 text-sm">
            <Lock className="mt-0.5 size-4 shrink-0 text-muted-foreground" aria-hidden />
            <span><b>Only your requests.</b> <span className="text-muted-foreground">Requests other people sent are never included, but each of yours keeps the history your client sent with it. Requests recorded as metadata only are left out.</span></span>
          </p>
        ) : null}
        <fieldset className="space-y-2">
          <legend className="text-sm font-medium">Format</legend>
          <div role="radiogroup" aria-label="Format" className="grid gap-2 sm:grid-cols-3">
            {FORMATS.map((f) => (
              <Choice key={f.value} active={format === f.value} onClick={() => setFormat(f.value)} title={f.title} body={f.body} />
            ))}
          </div>
        </fieldset>

        <div className="grid gap-4 sm:grid-cols-2">
          <div className="space-y-1.5">
            <Label>Range</Label>
            <div className="flex items-center gap-2">
              <Input type="date" aria-label="From" value={fromDay} onChange={(e) => setFromDay(e.target.value)} />
              <span className="text-muted-foreground">–</span>
              <Input type="date" aria-label="To" value={toDay} onChange={(e) => setToDay(e.target.value)} />
            </div>
            {!valid ? <p className="text-xs text-destructive">Choose a start on or before the end.</p> : null}
          </div>
          <div className="space-y-1.5">
            <Label>Tags</Label>
            <TagInput value={tags} onChange={setTags} ariaLabel="Export tags" placeholder="Any tag" />
          </div>
        </div>

        <fieldset className="space-y-2">
          <legend className="text-sm font-medium">Filters (flags, nothing is deleted)</legend>
          <div className="flex flex-wrap gap-x-5 gap-y-2">
            {flag("exp-resolved", "Resolved sessions only", resolvedOnly, setResolvedOnly)}
            {flag("exp-turns", `≤ ${MAX_TURNS} turns`, capTurns, setCapTurns)}
            {flag("exp-tokens", `≤ ${MAX_TOKENS / 1000}K tokens`, capTokens, setCapTokens)}
            {flag("exp-limit", "Drop limit exits", dropLimitExits, setDropLimitExits)}
            {flag("exp-task", "One per task", onePerTask, setOnePerTask)}
            {flag("exp-ephemeral", "Strip ephemeral system blocks", stripEphemeral, setStripEphemeral)}
          </div>
        </fieldset>

        <div className="space-y-1.5">
          <Label>Media</Label>
          <ToggleGroup type="single" variant="segmented" size="sm" value={media} onValueChange={(v) => v && setMedia(v as ExportMedia)} aria-label="Media">
            <ToggleGroupItem value="ref">Reference</ToggleGroupItem>
            <ToggleGroupItem value="inline">Inline base64</ToggleGroupItem>
            <ToggleGroupItem value="omit">Omit</ToggleGroupItem>
          </ToggleGroup>
        </div>

        {self ? null : (
          <div className="space-y-1.5">
            <Label>Annotations</Label>
            {flag("exp-annotations", "Attach Insights session summaries (machine-generated)", annotations, setAnnotations)}
          </div>
        )}

        <PreviewLine preview={preview} />
      </div>

      <DialogFooter>
        <Button variant="ghost" onClick={onDone}>Cancel</Button>
        <Button onClick={() => void start()} disabled={!request || busy}>{busy ? "Starting…" : "Start export"}</Button>
      </DialogFooter>
    </>
  );
}

type PreviewState = { kind: "idle" } | { kind: "loading" } | { kind: "ready"; data: ExportPreview } | { kind: "error"; message: string };

/** Asks for a preview 400 ms after the last change; an answer for an older choice is never shown. */
function useExportPreview(scope: ExportScope, request: ExportRequest | null): PreviewState {
  const [answer, setAnswer] = useState<{ key: string; state: PreviewState } | null>(null);
  const key = request ? JSON.stringify(request) : null;
  useEffect(() => {
    if (!key) return;
    let cancelled = false;
    const t = setTimeout(() => {
      SURFACE[scope].preview(JSON.parse(key) as ExportRequest).then(
        (data) => !cancelled && setAnswer({ key, state: { kind: "ready", data } }),
        (err: unknown) => !cancelled && setAnswer({ key, state: { kind: "error", message: errorMessage(err, "Preview unavailable.") } }),
      );
    }, 400);
    return () => {
      cancelled = true;
      clearTimeout(t);
    };
  }, [key, scope]);
  if (!key) return { kind: "idle" };
  return answer && answer.key === key ? answer.state : { kind: "loading" };
}

function PreviewLine({ preview }: { preview: PreviewState }) {
  const body = (() => {
    switch (preview.kind) {
      case "idle":
        return "Choose a range to preview.";
      case "loading":
        return "Counting…";
      case "error":
        return preview.message;
      case "ready": {
        const p = preview.data;
        const labelled = p.sessions ? Math.round((p.labelled / p.sessions) * 100) : 0;
        const metadataOnly = p.metadata_only ? ` · ${formatInt(p.metadata_only)} metadata-only ${p.metadata_only === 1 ? "step" : "steps"} left out` : "";
        return `${p.upper_bound ? "Up to " : ""}${formatInt(p.sessions)} ${p.sessions === 1 ? "session" : "sessions"} · ${formatInt(p.steps)} ${p.steps === 1 ? "step" : "steps"} · ~${formatBytes(p.approx_bytes)} · labels on ${labelled}%${metadataOnly}`;
      }
    }
  })();
  return (
    <p role="status" aria-live="polite" className="rounded-lg border border-dashed border-border bg-muted/30 px-3 py-2.5 text-sm">
      <b>Preview</b> · <span className={preview.kind === "error" ? "text-destructive" : "text-muted-foreground"}>{body}</span>
    </p>
  );
}
