import { useMemo, useState, type ReactNode } from "react";
import { Link } from "@tanstack/react-router";
import { ArrowRight, Download, ExternalLink } from "lucide-react";
import {
  Button,
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
  Skeleton,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
} from "@tokamak/ui";
import { ErrorBanner, formatCurrency, formatInt } from "@tokamak/analytics";

import { useLoaded } from "@/components/people/people-data";
import { captureService, downloadLinkKind, downloadServedFile, servedLinkKind, type CaptureDetail, type CaptureRow } from "@/services/capture-service";
import { buildConversation } from "./capture-conversation-model";
import { ConversationView, ToolsView } from "./capture-conversation";
import { dialectLabel, formatMs, personLabel, rowMarkers, shortDateTime, stopLabel } from "./capture-model";
import { KeyValueList, Pill, StatusPill, TagChips } from "./capture-ui";

// One captured record in a side sheet: the conversation as the client sent it
// and the response it got, the tools it declared, the index metadata and the
// raw envelope. Opening it is audit-logged by the server (GET
// /captures/:executionId); "Open raw JSON" is a 15-minute presigned URL.

type Obj = Record<string, unknown>;
const obj = (v: unknown): Obj => (v && typeof v === "object" && !Array.isArray(v) ? (v as Obj) : {});
const text = (v: unknown): string => (typeof v === "string" ? v : typeof v === "number" ? String(v) : "");

export function CaptureRecordDrawer({ executionId, onClose }: { executionId: string | null; onClose: () => void }) {
  return (
    <Sheet open={executionId !== null} onOpenChange={(open) => !open && onClose()}>
      {executionId !== null ? (
        <SheetContent side="right" className="w-full gap-0 overflow-y-auto sm:max-w-3xl">
          <RecordBody key={executionId} executionId={executionId} onClose={onClose} />
        </SheetContent>
      ) : null}
    </Sheet>
  );
}

function RecordBody({ executionId, onClose }: { executionId: string; onClose: () => void }) {
  const detail = useLoaded(() => captureService.get(executionId), [executionId]);
  const d = detail.data;
  return (
    <>
      <SheetHeader className="border-b border-border pr-12">
        <p className="text-eyebrow text-muted-foreground">Captured record</p>
        <SheetTitle className="break-all font-mono text-sm">{executionId}</SheetTitle>
        <SheetDescription className="sr-only">Request and response recorded through Tokamak.</SheetDescription>
        {d ? <RecordHeader detail={d} onClose={onClose} /> : null}
      </SheetHeader>
      <div className="p-4">
        {detail.error ? <ErrorBanner message={`Could not open this record: ${detail.error}`} onRetry={detail.reload} /> : null}
        {!d && detail.loading ? <Skeleton className="h-64 w-full" /> : null}
        {d ? <RecordTabs detail={d} /> : null}
      </div>
    </>
  );
}

function RecordHeader({ detail, onClose }: { detail: CaptureDetail; onClose: () => void }) {
  const r = detail.record;
  const dialect = text(obj(detail.envelope.routing).dialect);
  return (
    <div className="mt-2 space-y-2">
      <div className="flex flex-wrap items-center gap-1.5">
        <TagChips tags={r.tags} />
        <StatusPill status={r.status} suffix={stopLabel(r)} />
        <Pill tone="info">{dialectLabel(dialect)}{r.stream ? " · stream" : ""}</Pill>
        {rowMarkers(r).map((m) => <Pill key={m} tone="warning">{m}</Pill>)}
      </div>
      <div className="flex flex-wrap gap-2">
        <RawRecordLink url={detail.raw_url} name={`${r.execution_id}.json`} />
        {r.session_key ? (
          <Button asChild variant="outline" size="xs">
            <Link to="/insights/captures/sessions/$sessionKey" params={{ sessionKey: r.session_key }} onClick={onClose}>Session <ArrowRight className="size-3" aria-hidden /></Link>
          </Button>
        ) : null}
      </div>
    </div>
  );
}

function RecordTabs({ detail }: { detail: CaptureDetail }) {
  const conversation = useMemo(() => buildConversation(detail.envelope), [detail.envelope]);
  const [tab, setTab] = useState("conversation");
  const contentOmitted = detail.record.content_omitted || detail.record.capture_mode === "metadata_only";
  return (
    <Tabs value={tab} onValueChange={setTab} className="gap-3 [&>[data-slot=tabs-content]]:mt-0">
      <TabsList aria-label="Record sections">
        <TabsTrigger value="conversation">Conversation</TabsTrigger>
        <TabsTrigger value="tools">Tools ({conversation.tools.length})</TabsTrigger>
        <TabsTrigger value="metadata">Metadata</TabsTrigger>
        <TabsTrigger value="raw">Raw</TabsTrigger>
      </TabsList>
      <TabsContent value="conversation">
        <ConversationView conversation={contentOmitted && !conversation.hasContent ? { ...conversation, hasContent: false } : conversation} />
      </TabsContent>
      <TabsContent value="tools"><ToolsView tools={conversation.tools} /></TabsContent>
      <TabsContent value="metadata">
        <div className="rounded-lg border border-border bg-card p-4"><KeyValueList rows={metadataRows(detail.record, detail.envelope, servedLinkKind(detail.raw_url) === "record_raw")} /></div>
      </TabsContent>
      <TabsContent value="raw">
        <pre className="max-h-[70vh] overflow-auto rounded-lg border border-border bg-muted/40 p-3 font-mono text-xs leading-5">{JSON.stringify(detail.envelope, null, 2)}</pre>
      </TabsContent>
    </Tabs>
  );
}

const mono = (s: string) => <span className="font-mono text-xs">{s}</span>;

/**
 * servedRaw: the API serves this record's raw object itself because its store
 * cannot presign, which is the local-disk store. That is the explicit signal;
 * the bucket name is not (an S3 bucket may be called "local").
 */
function metadataRows(r: CaptureRow, envelope: Obj, servedRaw: boolean): { label: string; value: ReactNode }[] {
  const identity = obj(envelope.identity);
  const client = obj(envelope.client);
  const routing = obj(envelope.routing);
  const response = obj(envelope.response);
  const redaction = obj(envelope.redaction);
  const usage = obj(envelope.usage);
  const cache1h = Number(usage.cache_creation_1h_tokens) || 0;
  const keyId = text(identity.api_key_id);
  return [
    { label: "Person · team · key", value: <>{personLabel(r)}{r.team_id != null ? ` · team ${r.team_id}` : ""}{keyId ? <> · key {mono(keyId)}</> : null}</> },
    { label: "Model", value: mono(`requested ${r.model_requested || "—"} → upstream ${r.model_upstream || "—"}${r.provider ? ` · ${r.provider}` : ""}`) },
    {
      label: "Tokens",
      value: <>in {formatInt(r.prompt_tokens)} (cache read {formatInt(r.cache_read_tokens)} · write {formatInt(r.cache_creation_tokens)}{cache1h ? `, 1h ${formatInt(cache1h)}` : ""}) · out {formatInt(r.completion_tokens)} · <b>{r.cost_usd == null ? "unpriced" : formatCurrency(r.cost_usd)}</b> metered</>,
    },
    { label: "Timing", value: <>TTFT {formatMs(r.ttft_ms)} · total {formatMs(r.duration_ms)}{text(response.terminal_event) ? ` · terminal event ${text(response.terminal_event)}` : ""} · {r.partial ? "partial" : "not partial"} · {shortDateTime(r.created_at)}</> },
    { label: "Status", value: <>{r.status} (upstream {r.upstream_status || "—"}) · {stopLabel(r)}{text(response.reassembly_error) ? ` · reassembly: ${text(response.reassembly_error)}` : ""}</> },
    {
      label: "Session",
      value: mono([r.launch_id && `launch ${r.launch_id}`, r.client_session_id && `session ${r.client_session_id}`, r.client_name, text(client.user_agent)].filter(Boolean).join(" · ") || "—"),
    },
    { label: "Routing", value: mono(`${text(routing.route) || "—"} · ${dialectLabel(text(routing.dialect))}${text(routing.credential_source) ? ` · ${text(routing.credential_source)}` : ""}`) },
    { label: "Capture", value: <>{r.capture_mode}{r.content_omitted ? " · content omitted" : ""}{r.truncated ? " · body truncated" : ""}</> },
    { label: "Storage", value: mono(r.object_key ? (servedRaw ? `local disk: ${r.object_key}` : `s3://${r.bucket ?? ""}/${r.object_key}`) : r.storage_provider || "—") },
    { label: "Redaction", value: <>{r.redactions === 1 ? "1 span redacted" : `${formatInt(r.redactions)} spans redacted`}{redaction.enabled === false ? " · redaction off" : text(redaction.version) ? ` · redactor ${text(redaction.version)}` : ""}</> },
  ];
}

/**
 * The raw record's link: a served route is fetched with the token, an absolute
 * presigned URL opens as a plain link, any other non-empty value gets no link.
 */
export function RawRecordLink({ url, name }: { url: string | undefined | null; name: string }) {
  if (!url) return null;
  const kind = downloadLinkKind(url);
  if (kind === "served") return <RawDownload url={url} name={name} />;
  if (kind === "presigned") {
    return (
      <Button asChild variant="outline" size="xs">
        <a href={url} target="_blank" rel="noreferrer noopener">Open raw JSON <ExternalLink className="size-3" aria-hidden /></a>
      </Button>
    );
  }
  return <span className="text-xs text-muted-foreground" data-testid="download-unavailable">Download unavailable</span>;
}

/**
 * The raw record when the API serves it itself (local capture storage): a
 * plain link would not carry the session token, so the click fetches it and
 * saves the JSON.
 */
function RawDownload({ url, name }: { url: string; name: string }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const onClick = async () => {
    setBusy(true);
    setError(null);
    try {
      await downloadServedFile(url, name);
    } catch (e) {
      setError(e instanceof Error ? e.message : "Download failed");
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      <Button variant="outline" size="xs" onClick={() => void onClick()} disabled={busy}>
        {busy ? "Downloading…" : "Download raw JSON"} <Download className="size-3" aria-hidden />
      </Button>
      {error ? <span role="alert" className="text-xs text-destructive">{error}</span> : null}
    </>
  );
}
