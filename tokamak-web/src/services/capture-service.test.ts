import { beforeEach, describe, expect, it, vi } from "vitest";

const { fetchJson } = vi.hoisted(() => ({ fetchJson: vi.fn() }));
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth: (...args: unknown[]) => fetchJson(...args) }));

import { buildQuery, captureService, exportPreviewQuery, selfCaptureService, type ExportRequest } from "./capture-service";

const call = (i = -1) => {
  const c = fetchJson.mock.calls.at(i)!;
  const url = new URL(c[0] as string, "http://localhost");
  const init = (c[1] ?? {}) as { method?: string; body?: string };
  return { url, path: url.pathname, params: url.searchParams, method: init.method ?? "GET", body: init.body ? JSON.parse(init.body) : undefined };
};

const exportRequest: ExportRequest = {
  from: "2026-09-01T00:00:00.000Z",
  to: "2026-09-30T00:00:00.000Z",
  tags: ["task:pick-and-place", " exp-42 "],
  user_ids: [],
  format: "atif",
  filters: { resolved_only: true, max_turns: 100, max_tokens: 0, drop_limit_exits: false, one_per_task: false, strip_ephemeral_system: true },
  media: "ref",
  annotations: false,
};

beforeEach(() => fetchJson.mockReset().mockResolvedValue({ data: {} }));

describe("buildQuery", () => {
  it("drops unset and blank values and joins lists with commas", () => {
    expect(buildQuery({ q: "  ", model: undefined, client: null, tags: [], limit: 50 })).toBe("?limit=50");
    expect(buildQuery({ tags: ["a", " b ", ""], status: "error", stream: false })).toBe("?tags=a%2Cb&status=error&stream=false");
    expect(buildQuery({})).toBe("");
  });
});

describe("capture service requests", () => {
  it("reads and writes settings on the org-admin surface", async () => {
    fetchJson.mockResolvedValue({ data: { available: true, feature_enabled: true } });
    const ov = await captureService.getOverview();
    expect(call().path).toBe("/v1/admin/active-org/capture-settings");
    expect(ov.available).toBe(true);

    await captureService.updateSettings({ mode: "full", default_tags: ["org:acme"] });
    expect(call().method).toBe("PUT");
    expect(call().body).toEqual({ mode: "full", default_tags: ["org:acme"] });
  });

  it("keeps the destination secret in the body only and unwraps the verify verdict", async () => {
    await captureService.saveDestination({ bucket: "b", region: "us-west-2", endpoint: "", prefix: "tokamak/", path_style: true, access_key_id: "AKIA1", secret_access_key: "s3cret" });
    expect(call().path).toBe("/v1/admin/active-org/capture-destination");
    expect(call().method).toBe("PUT");
    expect(call().url.search).toBe("");
    expect(call().body.secret_access_key).toBe("s3cret");

    fetchJson.mockResolvedValue({ data: { bucket: "b", last_error: "403" }, ok: false, error: "AccessDenied" });
    const verdict = await captureService.verifyDestination();
    expect(call().path).toBe("/v1/admin/active-org/capture-destination/verify");
    expect(call().method).toBe("POST");
    expect(verdict).toEqual({ destination: { bucket: "b", last_error: "403" }, ok: false, error: "AccessDenied" });

    fetchJson.mockResolvedValue(undefined);
    await captureService.deleteDestination();
    expect(call().method).toBe("DELETE");
  });

  it("reads retry and purge counts whether or not they are wrapped in data", async () => {
    fetchJson.mockResolvedValue({ requeued: 3 });
    expect(await captureService.retryDeadLetters()).toBe(3);
    expect(call().path).toBe("/v1/admin/active-org/captures/dead-letters/retry");
    fetchJson.mockResolvedValue({ data: { deleted: 12 } });
    expect(await captureService.purge("2026-09-01T00:00:00Z", "2026-09-02T00:00:00Z")).toBe(12);
    expect(call().path).toBe("/v1/admin/active-org/captures/purge");
    expect(call().body).toEqual({ from: "2026-09-01T00:00:00Z", to: "2026-09-02T00:00:00Z" });
    // An agent's purge names its backing principal.
    fetchJson.mockResolvedValue({ data: { deleted: 4 } });
    expect(await captureService.purge("2026-09-01T00:00:00Z", "2026-09-02T00:00:00Z", "77")).toBe(4);
    expect(call().body).toEqual({ from: "2026-09-01T00:00:00Z", to: "2026-09-02T00:00:00Z", user_id: "77" });
  });

  it("lists records with the filters as query params, a default limit and the cursor", async () => {
    fetchJson.mockResolvedValue({ data: null, next_cursor: "c2", summary: { records: 9, sessions: 2, prompt_tokens: 1, completion_tokens: 2, cost_usd: "0.5", failed: 1 } });
    const page = await captureService.list({ q: "gripper torque", tags: ["task:pick", "exp-42"], user_id: "31", model: "claude-opus-5-5", status: "error", from: "2026-09-28T00:00:00Z", to: "2026-09-29T00:00:00Z", cursor: "c1" });
    expect(call().path).toBe("/v1/admin/active-org/captures");
    const p = call().params;
    expect(p.get("q")).toBe("gripper torque");
    expect(p.get("tags")).toBe("task:pick,exp-42");
    expect(p.get("user_id")).toBe("31");
    expect(p.get("model")).toBe("claude-opus-5-5");
    expect(p.get("status")).toBe("error");
    expect(p.get("cursor")).toBe("c1");
    expect(p.get("limit")).toBe("50");
    expect(p.has("client")).toBe(false);
    expect(page).toEqual({ rows: [], nextCursor: "c2", summary: expect.objectContaining({ records: 9 }) });
  });

  it("opens one record under /records/ and escapes the id", async () => {
    fetchJson.mockResolvedValue({ data: { record: { execution_id: "exe_1" }, envelope: {}, raw_url: "https://s3/x" } });
    const detail = await captureService.get("exe/1");
    expect(call().path).toBe("/v1/admin/active-org/captures/records/exe%2F1");
    expect(detail.raw_url).toBe("https://s3/x");
  });

  it("reads sessions, one session and posts labels", async () => {
    fetchJson.mockResolvedValue({ data: [{ session_key: "s1" }], next_cursor: null });
    const list = await captureService.listSessions({ tags: ["exp-42"], from: "2026-09-01T00:00:00Z" });
    expect(call().path).toBe("/v1/admin/active-org/captures/sessions");
    expect(call().params.get("tags")).toBe("exp-42");
    expect(list.rows).toHaveLength(1);

    fetchJson.mockResolvedValue({ data: { session: { session_key: "s1" }, records: null, telemetry: null } });
    const one = await captureService.getSession("s 1");
    expect(call().path).toBe("/v1/admin/active-org/captures/sessions/s%201");
    expect(one.records).toEqual([]);

    await captureService.saveLabels("s1", { labels: ["outcome:success"], resolved: true, reward: 0.9, label_source: "tests", note: "" });
    expect(call().path).toBe("/v1/admin/active-org/captures/sessions/s1/labels");
    expect(call().method).toBe("POST");
    expect(call().body).toEqual({ labels: ["outcome:success"], resolved: true, reward: 0.9, label_source: "tests", note: "" });
  });

  it("creates, lists and reads exports, and flattens the preview query", async () => {
    await captureService.createExport(exportRequest);
    expect(call().path).toBe("/v1/admin/active-org/captures/exports");
    expect(call().method).toBe("POST");
    expect(call().body).toEqual(exportRequest);

    fetchJson.mockResolvedValue({ data: null });
    expect(await captureService.listExports()).toEqual([]);

    fetchJson.mockResolvedValue({ data: { id: "x1", state: "done" } });
    expect((await captureService.getExport("x1")).files).toEqual([]);
    expect(call().path).toBe("/v1/admin/active-org/captures/exports/x1");

    fetchJson.mockResolvedValue({ data: { sessions: 214, steps: 6902, labelled: 150, approx_bytes: 1 } });
    const preview = await captureService.previewExport(exportRequest);
    expect(call().path).toBe("/v1/admin/active-org/captures/exports/preview");
    expect(preview.sessions).toBe(214);
    const p = call().params;
    expect(p.get("tags")).toBe("task:pick-and-place,exp-42");
    expect(p.get("format")).toBe("atif");
    expect(p.get("resolved_only")).toBe("true");
    expect(p.get("max_turns")).toBe("100");
    // A zero cap is "no cap", so it is not sent.
    expect(p.has("max_tokens")).toBe(false);
    expect(p.get("strip_ephemeral_system")).toBe("true");
    expect(p.has("user_ids")).toBe(false);
    expect(p.has("session_keys")).toBe(false);
    expect(exportPreviewQuery(exportRequest)).toContain("media=ref");
  });

  it("previews exactly the sessions an \"Export this session\" request names", async () => {
    await captureService.previewExport({ ...exportRequest, session_keys: ["sess-A", " sess-B "] });
    expect(call().params.get("session_keys")).toBe("sess-A,sess-B");
  });
});

describe("self capture service", () => {
  it("calls the caller-self surface and never sends a person filter or annotations", async () => {
    await selfCaptureService.summary("2026-09-01T00:00:00Z");
    expect(call().path).toBe("/v1/me/captures/summary");
    expect(call().params.get("from")).toBe("2026-09-01T00:00:00Z");

    await selfCaptureService.createExport({ ...exportRequest, user_ids: ["7"], annotations: true });
    expect(call().path).toBe("/v1/me/captures/exports");
    expect(call().method).toBe("POST");
    expect(call().body.user_ids).toEqual([]);
    expect(call().body.annotations).toBe(false);
    expect(call().body.format).toBe("atif");

    await selfCaptureService.previewExport({ ...exportRequest, user_ids: ["7"], annotations: true });
    expect(call().path).toBe("/v1/me/captures/exports/preview");
    expect(call().params.get("user_ids")).toBeNull();
    expect(call().params.get("annotations")).not.toBe("true");
  });

  it("lists and reads only the caller's exports", async () => {
    fetchJson.mockResolvedValue({ data: null });
    expect(await selfCaptureService.listExports()).toEqual([]);
    expect(call().path).toBe("/v1/me/captures/exports");

    fetchJson.mockResolvedValue({ data: { id: "cex_1", files: null } });
    const detail = await selfCaptureService.getExport("cex_1");
    expect(call().path).toBe("/v1/me/captures/exports/cex_1");
    expect(detail.files).toEqual([]);
  });
});
