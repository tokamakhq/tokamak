import { fetchJsonWithAuth, fetchWithAuth } from "@/lib/api-client";
import { apiOrigin } from "@/lib/api-origin";

// Data capture, organization side: the active organization's capture
// settings and destination, the captured records an administrator browses,
// session labels and training-dataset exports. Every route sits on the
// org-admin surface (`/v1/admin/active-org/…`, gated org.admin) and answers
// `{ "data": … }`; a few carry siblings next to `data` (a cursor, a summary,
// a verify verdict), so each call unwraps exactly what it reads.
// Contract: todos/data-capture-impl/api-contract.md (PR C) and
// tokamak-services/docs/reference/data-capture.md.
//
// Secrets are WRITE-ONLY: a destination's secret access key leaves this module
// only in a PUT body; responses carry `secret_set` and a masked key id.
// Opening a record is audit-logged by the server; nothing here caches bodies.

declare const TOKAMAK_API_BASE_URL: string;

const ADMIN = `${TOKAMAK_API_BASE_URL}v1/admin/active-org`;
const CAPTURES = `${ADMIN}/captures`;
/** The caller's own captured data in their active organization (any member). */
const ME = `${TOKAMAK_API_BASE_URL}v1/me/captures`;

export type CaptureMode = "off" | "metadata_only" | "full";
export type CaptureImages = "sidecar" | "inline" | "drop";

export interface CaptureSettings {
  organization_id: number;
  mode: CaptureMode;
  images: CaptureImages;
  raw_sse: boolean;
  retention_days: number;
  member_opt_out_allowed: boolean;
  /** Members may export the requests they sent themselves. */
  member_self_export: boolean;
  require_tag: boolean;
  redact: boolean;
  default_tags: string[];
  dropped_count: number;
  updated_at: string;
}

export type CaptureSettingsPatch = Partial<
  Pick<CaptureSettings, "mode" | "images" | "raw_sse" | "retention_days" | "member_opt_out_allowed" | "member_self_export" | "require_tag" | "redact" | "default_tags">
>;

export interface CaptureDestination {
  bucket: string;
  region: string;
  endpoint: string;
  prefix: string;
  path_style: boolean;
  /** Masked by the server (AKIA••••7QXF). */
  access_key_id: string;
  secret_set: boolean;
  verified_at?: string | null;
  last_error?: string | null;
  updated_at: string;
}

export interface CaptureDestinationInput {
  bucket: string;
  region: string;
  endpoint: string;
  prefix: string;
  path_style: boolean;
  access_key_id: string;
  /** Empty keeps the stored secret. */
  secret_access_key: string;
}

export interface CaptureStats {
  records_24h: number;
  records_7d: number;
  stored_bytes_7d: number;
  staged: number;
  oldest_staged_seconds: number;
  dead_letters: number;
  last_dead_letter_error?: string | null;
  dropped: number;
  last_upload_at?: string | null;
  total_records: number;
}

export interface CaptureOverview {
  /** The deployment runs capture at all (CAPTURE_ENABLED). */
  available: boolean;
  /** The platform operator switched `data_capture` on for this organization. */
  feature_enabled: boolean;
  settings: CaptureSettings;
  destination: CaptureDestination | null;
  destination_kind: "platform" | "org";
  platform_bucket: { bucket: string; prefix: string; quota_bytes: number } | null;
  stats: CaptureStats;
  cipher_available: boolean;
}

export interface CaptureRow {
  execution_id: string;
  created_at: string;
  user_id: string;
  user_email: string;
  user_name: string;
  team_id: number | null;
  model_requested: string;
  model_upstream: string;
  provider: string;
  client_name: string;
  tags: string[];
  status: number;
  upstream_status: number;
  error_class: string;
  finish_reason: string;
  stream: boolean;
  partial: boolean;
  truncated: boolean;
  content_omitted: boolean;
  prompt_tokens: number;
  completion_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  duration_ms: number;
  ttft_ms: number;
  cost_usd: string | null;
  session_key: string;
  client_session_id: string;
  launch_id: string;
  preview: string;
  capture_mode: CaptureMode;
  storage_provider: string;
  bucket?: string;
  object_key?: string;
  redactions: number;
}

export interface CaptureSummary {
  records: number;
  sessions: number;
  prompt_tokens: number;
  completion_tokens: number;
  cost_usd: string;
  failed: number;
}

export interface CapturePage {
  rows: CaptureRow[];
  nextCursor: string | null;
  summary: CaptureSummary | null;
}

/** The stored record as the server rehydrated it; shape varies by dialect. */
export type CaptureEnvelope = Record<string, unknown>;

export interface CaptureDetail {
  record: CaptureRow;
  envelope: CaptureEnvelope;
  /**
   * Presigned and valid for 15 minutes, or, when the deployment stores
   * captures on local disk, a served API path (see isServedLink).
   */
  raw_url: string;
}

export type LabelSource = "tests" | "user" | "llm_judge" | "heuristic";

export interface SessionRow {
  session_key: string;
  user_id: string;
  user_email: string;
  user_name: string;
  client_name: string;
  tags: string[];
  labels: string[];
  resolved: boolean | null;
  reward: number | null;
  label_source: LabelSource | null;
  note: string | null;
  label_time: string | null;
  record_count: number;
  first_at: string;
  last_at: string;
  prompt_tokens: number;
  completion_tokens: number;
  cost_usd: string | null;
  models: string[];
  title: string;
}

export interface SessionTelemetry {
  prompts: number;
  /** Tool permission decisions the client reported (no accept/reject split). */
  tool_decisions: number;
  tool_results: number;
  api_errors: number;
  pull_requests: number;
  lines_added: number;
  lines_removed: number;
  commits: number;
  active_minutes: number;
  repository: string;
}

export interface SessionDetail {
  session: SessionRow;
  /** Ascending time. */
  records: CaptureRow[];
  telemetry: SessionTelemetry | null;
}

export interface SessionLabelsInput {
  labels: string[];
  resolved: boolean | null;
  reward: number | null;
  label_source: LabelSource;
  note: string;
}

export type ExportFormat = "atif" | "trl" | "sharegpt" | "lerobot" | "native";
export type ExportMedia = "ref" | "inline" | "omit";
export type ExportState = "queued" | "running" | "done" | "failed";
/** org: an administrator's export; self: a member's export of their own requests. */
export type ExportScope = "org" | "self";

export interface ExportFilters {
  resolved_only: boolean;
  /** 0: no limit. */
  max_turns: number;
  /** 0: no limit. */
  max_tokens: number;
  drop_limit_exits: boolean;
  one_per_task: boolean;
  strip_ephemeral_system: boolean;
}

export interface ExportRequest {
  from: string;
  to: string;
  tags: string[];
  user_ids: string[];
  /** Exact sessions to export ("Export this session"); empty means all that match. */
  session_keys?: string[];
  format: ExportFormat;
  filters: ExportFilters;
  media: ExportMedia;
  annotations: boolean;
}

export interface CaptureExport {
  id: string;
  format: ExportFormat;
  state: ExportState;
  sessions: number;
  steps: number;
  /** Records selected but unreadable from the bucket, left out of the dataset. */
  skipped: number;
  bytes: number;
  error: string | null;
  request: ExportRequest;
  object_prefix: string;
  /** Older servers omit it: read a missing scope as "org". */
  scope?: ExportScope;
  /** The requester's email, when known. */
  created_by_email?: string;
  created_at: string;
  started_at: string | null;
  finished_at: string | null;
}

export interface CaptureExportDetail extends CaptureExport {
  files: { name: string; bytes: number; url: string }[];
}

export interface ExportPreview {
  sessions: number;
  steps: number;
  labelled: number;
  approx_bytes: number;
  /** True when a body-level filter is set: the export may select fewer. */
  upper_bound?: boolean;
  /** Steps recorded without content (metadata-only), left out of an export. */
  metadata_only?: number;
}

export interface SelfCaptureCounts {
  sessions: number;
  records: number;
  content_records: number;
  active_exports: number;
}

/** The member's view of data capture in their active organization. */
export interface SelfCaptureSummary {
  enabled: boolean;
  mode: CaptureMode;
  /** The administrators allow members' own exports. */
  member_export: boolean;
  /** member_export and mode full: what "Export my data" needs. */
  can_export: boolean;
  retention_days: number;
  redact: boolean;
  from: string;
  to: string;
  counts: SelfCaptureCounts | null;
}

export interface CaptureListQuery {
  q?: string;
  tags?: string[];
  user_id?: string;
  model?: string;
  client?: string;
  session?: string;
  status?: "ok" | "error";
  from?: string;
  to?: string;
  cursor?: string | null;
  limit?: number;
}

export interface SessionListQuery {
  q?: string;
  tags?: string[];
  user_id?: string;
  from?: string;
  to?: string;
  cursor?: string | null;
}

type QueryValue = string | number | boolean | string[] | null | undefined;

/**
 * `?a=1&tags=x,y` from a record, dropping empty values: an unset filter is
 * absent, never `model=` (which the server would read as "model is empty").
 * Lists travel comma-separated.
 */
export function buildQuery(params: Record<string, QueryValue>): string {
  const out = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v === undefined || v === null) continue;
    if (Array.isArray(v)) {
      const items = v.map((s) => s.trim()).filter(Boolean);
      if (items.length) out.set(k, items.join(","));
      continue;
    }
    if (typeof v === "string" && v.trim() === "") continue;
    out.set(k, typeof v === "string" ? v.trim() : String(v));
  }
  const s = out.toString();
  return s ? `?${s}` : "";
}

/** The export request flattened into preview query params (filters inline). */
export function exportPreviewQuery(req: ExportRequest): string {
  return buildQuery({
    from: req.from,
    to: req.to,
    tags: req.tags,
    user_ids: req.user_ids,
    // "Export this session": without it the preview would count every match.
    session_keys: req.session_keys,
    format: req.format,
    media: req.media,
    annotations: req.annotations,
    resolved_only: req.filters.resolved_only,
    max_turns: req.filters.max_turns || undefined,
    max_tokens: req.filters.max_tokens || undefined,
    drop_limit_exits: req.filters.drop_limit_exits,
    one_per_task: req.filters.one_per_task,
    strip_ephemeral_system: req.filters.strip_ephemeral_system,
  });
}

const seg = (s: string) => encodeURIComponent(s);

// One path segment as core's url.PathEscape writes it: unreserved and
// sub-delim characters or a %XX escape, never a raw "/", "?", "#" or "\".
const SEG = String.raw`(?:[A-Za-z0-9\-._~!$&'()*+,;=:@]|%[0-9A-Fa-f]{2})+`;

/**
 * The only routes core serves capture bytes from (download.go). Anything else,
 * even another `v1/` path, is not a served capture link.
 */
const SERVED_ROUTES: Record<ServedLinkKind, RegExp> = {
  admin_export_file: new RegExp(`^v1/admin/active-org/captures/exports/${SEG}/files/${SEG}(?:/${SEG})*$`),
  self_export_file: new RegExp(`^v1/me/captures/exports/${SEG}/files/${SEG}(?:/${SEG})*$`),
  record_raw: new RegExp(`^v1/admin/active-org/captures/records/${SEG}/raw$`),
};

export type ServedLinkKind = "admin_export_file" | "self_export_file" | "record_raw";

/**
 * Which served capture route a link is, or null. A served link is a path
 * relative to the API base, returned when the capture store cannot presign
 * (local disk); it needs the bearer token, so it is fetched, never opened as a
 * plain href. A presigned bucket URL is absolute and never matches.
 *
 * Checked on the raw string (exact route shape, no "." or ".." segment, no
 * percent-encoded dot, slash or backslash the browser could normalise into
 * traversal) and again after resolving against the API base (same origin,
 * unchanged path), so the token is only ever sent to these routes.
 */
export function servedLinkKind(url: string | undefined | null): ServedLinkKind | null {
  const resolved = resolveServedLink(url);
  return resolved ? resolved.kind : null;
}

function resolveServedLink(url: string | undefined | null): { kind: ServedLinkKind; href: string } | null {
  if (!url || typeof url !== "string") return null;
  if (/%(?:2e|2f|5c)/i.test(url)) return null;
  if (url.split("/").some((s) => s === "." || s === "..")) return null;
  const kind = (Object.keys(SERVED_ROUTES) as ServedLinkKind[]).find((k) => SERVED_ROUTES[k].test(url));
  if (!kind) return null;
  let base: URL;
  let resolved: URL;
  try {
    base = new URL(apiOrigin());
    resolved = new URL(url, base);
  } catch {
    return null;
  }
  if (resolved.origin !== base.origin) return null;
  if (resolved.pathname !== base.pathname + url) return null;
  if (resolved.search || resolved.hash) return null;
  return { kind, href: resolved.href };
}

/** True for a link one of the served capture routes answers (see servedLinkKind). */
export function isServedLink(url: string | undefined | null): url is string {
  return servedLinkKind(url) !== null;
}

export type DownloadLinkKind = "served" | "presigned" | "unavailable";

/**
 * How a capture download link may be offered. "served": one of core's served
 * routes, fetched with the bearer token. "presigned": an absolute http(s)
 * object-store URL, opened as a plain anchor (no token). Anything else is
 * "unavailable": a relative or malformed link that failed the served-route
 * check would resolve against the web app, not the API, so it gets no link.
 */
export function downloadLinkKind(url: string | undefined | null): DownloadLinkKind {
  if (isServedLink(url)) return "served";
  if (!url || !/^https?:\/\//i.test(url)) return "unavailable";
  try {
    const u = new URL(url);
    return (u.protocol === "https:" || u.protocol === "http:") && u.host ? "presigned" : "unavailable";
  } catch {
    return "unavailable";
  }
}

/** The last path segment of a file name, for the saved file. */
export function downloadName(name: string): string {
  const base = name.split("/").filter(Boolean).pop();
  return base || "download";
}

/** Fetches a served link with the caller's token. */
export async function fetchServedFile(url: string): Promise<Blob> {
  const served = resolveServedLink(url);
  if (!served) throw new Error("not a served capture link");
  const res = await fetchWithAuth(served.href);
  if (!res.ok) {
    let message = `Download failed (${res.status})`;
    try {
      const body = (await res.json()) as { error?: string; message?: string };
      message = body.message || body.error || message;
    } catch {
      // not JSON: keep the status message
    }
    throw new Error(message);
  }
  return res.blob();
}

/** Fetches a served link with the caller's token and saves it as filename. */
export async function downloadServedFile(url: string, filename: string): Promise<void> {
  const blob = await fetchServedFile(url);
  const href = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = href;
  a.download = downloadName(filename);
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(href), 1000);
}

async function data<T>(url: string, init?: { method: string; body?: unknown }): Promise<T> {
  const res = await fetchJsonWithAuth<{ data: T } | undefined>(url, init ? { method: init.method, ...(init.body !== undefined ? { body: JSON.stringify(init.body) } : {}) } : undefined);
  return res?.data as T;
}

/** A body that is `{data: {...}}` on one route and flat on another reads the same. */
function unwrap<T>(res: unknown): T {
  if (res && typeof res === "object" && "data" in res && (res as { data: unknown }).data && typeof (res as { data: unknown }).data === "object" && !Array.isArray((res as { data: unknown }).data)) {
    return (res as { data: T }).data;
  }
  return res as T;
}

export interface CaptureFacets {
  users: { id: string; email: string; name: string }[];
  models: string[];
  clients: string[];
  tags: string[];
}

export const captureService = {
  /** Filter values present in the window (default: the last 30 days). */
  facets: (from?: string, to?: string) =>
    data<CaptureFacets>(`${ADMIN}/captures/facets${from || to ? `?${new URLSearchParams({ ...(from ? { from } : {}), ...(to ? { to } : {}) })}` : ""}`),
  // ---- settings and destination ----------------------------------------
  getOverview: () => data<CaptureOverview>(`${ADMIN}/capture-settings`),
  updateSettings: (patch: CaptureSettingsPatch) => data<CaptureSettings>(`${ADMIN}/capture-settings`, { method: "PUT", body: patch }),
  /** Verified on save: read verified_at / last_error off the answer. */
  saveDestination: (input: CaptureDestinationInput) => data<CaptureDestination>(`${ADMIN}/capture-destination`, { method: "PUT", body: input }),
  deleteDestination: async (): Promise<void> => {
    await fetchJsonWithAuth<void>(`${ADMIN}/capture-destination`, { method: "DELETE" });
  },
  verifyDestination: async (): Promise<{ destination: CaptureDestination; ok: boolean; error?: string }> => {
    const res = await fetchJsonWithAuth<{ data: CaptureDestination; ok: boolean; error?: string }>(`${ADMIN}/capture-destination/verify`, { method: "POST" });
    return { destination: res.data, ok: res.ok, error: res.error };
  },
  retryDeadLetters: async (): Promise<number> => {
    const res = await fetchJsonWithAuth<unknown>(`${CAPTURES}/dead-letters/retry`, { method: "POST" });
    return unwrap<{ requeued?: number }>(res)?.requeued ?? 0;
  },
  /** userId narrows the purge to one principal: a person, or an agent's principal_user_id. */
  purge: async (from: string, to: string, userId?: string): Promise<number> => {
    const res = await fetchJsonWithAuth<unknown>(`${CAPTURES}/purge`, { method: "POST", body: JSON.stringify({ from, to, ...(userId ? { user_id: userId } : {}) }) });
    return unwrap<{ deleted?: number }>(res)?.deleted ?? 0;
  },

  // ---- browse ----------------------------------------------------------
  list: async (query: CaptureListQuery): Promise<CapturePage> => {
    const res = await fetchJsonWithAuth<{ data: CaptureRow[] | null; next_cursor: string | null; summary?: CaptureSummary }>(
      `${CAPTURES}${buildQuery({ ...query, limit: query.limit ?? 50 })}`,
    );
    return { rows: res.data ?? [], nextCursor: res.next_cursor ?? null, summary: res.summary ?? null };
  },
  /** Audit-logged by the server. `records/` keeps the id clear of the `sessions` and `exports` segments. */
  get: async (executionId: string): Promise<CaptureDetail> => unwrap<CaptureDetail>(await fetchJsonWithAuth<unknown>(`${CAPTURES}/records/${seg(executionId)}`)),
  listSessions: async (query: SessionListQuery): Promise<{ rows: SessionRow[]; nextCursor: string | null }> => {
    const res = await fetchJsonWithAuth<{ data: SessionRow[] | null; next_cursor: string | null }>(`${CAPTURES}/sessions${buildQuery({ ...query })}`);
    return { rows: res.data ?? [], nextCursor: res.next_cursor ?? null };
  },
  getSession: async (sessionKey: string): Promise<SessionDetail> => {
    const detail = unwrap<SessionDetail>(await fetchJsonWithAuth<unknown>(`${CAPTURES}/sessions/${seg(sessionKey)}`));
    return { ...detail, records: detail.records ?? [], telemetry: detail.telemetry ?? null };
  },
  saveLabels: (sessionKey: string, input: SessionLabelsInput) => data<SessionRow>(`${CAPTURES}/sessions/${seg(sessionKey)}/labels`, { method: "POST", body: input }),

  // ---- exports ---------------------------------------------------------
  createExport: (req: ExportRequest) => data<CaptureExport>(`${CAPTURES}/exports`, { method: "POST", body: req }),
  listExports: async (): Promise<CaptureExport[]> => (await data<CaptureExport[] | null>(`${CAPTURES}/exports`)) ?? [],
  getExport: async (id: string): Promise<CaptureExportDetail> => {
    const detail = await data<CaptureExportDetail>(`${CAPTURES}/exports/${seg(id)}`);
    return { ...detail, files: detail.files ?? [] };
  },
  previewExport: async (req: ExportRequest): Promise<ExportPreview> => unwrap<ExportPreview>(await fetchJsonWithAuth<unknown>(`${CAPTURES}/exports/preview${exportPreviewQuery(req)}`)),
};

/**
 * The member's own captured data (/v1/me/captures). The server pins the
 * subject to the caller: these never send user_ids or annotations.
 */
export const selfCaptureService = {
  summary: (from?: string, to?: string) =>
    data<SelfCaptureSummary>(`${ME}/summary${from || to ? `?${new URLSearchParams({ ...(from ? { from } : {}), ...(to ? { to } : {}) })}` : ""}`),
  createExport: (req: ExportRequest) => data<CaptureExport>(`${ME}/exports`, { method: "POST", body: selfExportRequest(req) }),
  listExports: async (): Promise<CaptureExport[]> => (await data<CaptureExport[] | null>(`${ME}/exports`)) ?? [],
  getExport: async (id: string): Promise<CaptureExportDetail> => {
    const detail = await data<CaptureExportDetail>(`${ME}/exports/${seg(id)}`);
    return { ...detail, files: detail.files ?? [] };
  },
  previewExport: async (req: ExportRequest): Promise<ExportPreview> =>
    unwrap<ExportPreview>(await fetchJsonWithAuth<unknown>(`${ME}/exports/preview${exportPreviewQuery(selfExportRequest(req))}`)),
};

/** A member's request: no person filter and no annotations (the server refuses both). */
export function selfExportRequest(req: ExportRequest): ExportRequest {
  return { ...req, user_ids: [], annotations: false };
}

export const CAPTURE_MODE_LABEL: Record<CaptureMode, string> = {
  off: "Off",
  metadata_only: "Metadata only",
  full: "Full",
};

export const EXPORT_FORMAT_LABEL: Record<ExportFormat, string> = {
  atif: "ATIF v1.8",
  trl: "TRL / OpenAI",
  lerobot: "LeRobot parquet",
  sharegpt: "ShareGPT",
  native: "Native",
};
