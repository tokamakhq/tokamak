#!/usr/bin/env node
// ──────────────────────────────────────────────────────────────────────
// mock-api-server.mjs — Lightweight mock Tokamak API for E2E CLI tests
//
// Serves the minimum endpoints needed to test the CLI auth + commands
// without a real backend or browser.
//
// Endpoints:
//   GET  /auth/me           → user info
//   POST /auth/api-keys     → create API key
//   GET  /v1/models         → model list
//   GET  /v1/usage/me       → usage stats
//   GET  /v1/usage/limits/current → usage limit status
//   GET  /v1/mcp-tools      → skills list
//   GET  /v1/pm/projects    → project list
//   POST /auth/validate-api-key → validate key
//   GET  /health            → health check
//
// Usage:
//   node mock-api-server.mjs [port]       # default port 18932
//   MOCK_PORT=9999 node mock-api-server.mjs
//
// Environment:
//   MOCK_PORT     — port to listen on (default: 18932)
//   MOCK_API_KEY  — accepted API key (default: "tok_e2e_mock_key")
//   MOCK_EMAIL    — user email (default: "e2e@test.example.com")
// ──────────────────────────────────────────────────────────────────────

import http from "node:http";
import { randomUUID } from "node:crypto";

const workloadRuns = new Map();

const PORT = parseInt(process.argv[2] || process.env.MOCK_PORT || "18932", 10);
const MOCK_API_KEY = process.env.MOCK_API_KEY || "tok_e2e_mock_key";
const MOCK_EMAIL = process.env.MOCK_EMAIL || "e2e@test.example.com";

// A valid-looking JWT with base64url-encoded segments
// Header: {"alg":"HS256","typ":"JWT"}
// Payload: {"sub":"e2e-user","email":"e2e@test.example.com","preferred_username":"e2e-user","iat":1700000000,"exp":2700000000}
const MOCK_ACCESS_TOKEN = [
  "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
  Buffer.from(
    JSON.stringify({
      sub: "e2e-user",
      email: MOCK_EMAIL,
      preferred_username: "e2e-user",
      iat: 1700000000,
      exp: 2700000000,
    }),
  ).toString("base64url"),
  "mock_signature_for_testing",
].join(".");

const MOCK_MODELS = [
  { id: "mock-model-opus", owned_by: "tokamak" },
  { id: "mock-model-sonnet", owned_by: "tokamak" },
  { id: "mock-model-haiku", owned_by: "tokamak" },
];

function json(res, status, body, headers = {}) {
  res.writeHead(status, { "Content-Type": "application/json", ...headers });
  res.end(JSON.stringify(body));
}

function authCheck(req, res) {
  const auth = req.headers.authorization || "";
  const token = auth.replace(/^Bearer\s+/i, "");
  if (!token || (token !== MOCK_API_KEY && token !== MOCK_ACCESS_TOKEN)) {
    json(res, 401, { error: "unauthorized", message: "Invalid token" });
    return false;
  }
  return true;
}

function readBody(req) {
  return new Promise((resolve) => {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => resolve(Buffer.concat(chunks).toString()));
  });
}

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url, `http://localhost:${PORT}`);
  const path = url.pathname;
  const method = req.method.toUpperCase();

  // Health check (no auth)
  if (path === "/health") {
    return json(res, 200, { status: "ok", mock: true });
  }

  // Workload-run lifecycle used by the CLI orchestration boundary.
  if (method === "POST" && path === "/v1/workload-runs") {
    if (!authCheck(req, res)) return;
    let body;
    try { body = JSON.parse(await readBody(req)); }
    catch { return json(res, 400, { error: "invalid JSON" }); }
    if (!body.external_id || !body.workload || !body.acceptance) {
      return json(res, 400, { error: "missing run declaration" });
    }
    const existing = [...workloadRuns.values()].find(run => run.external_id === body.external_id);
    if (existing) return json(res, 200, existing);
    const run = { id: randomUUID(), ...body, state: "running" };
    workloadRuns.set(run.id, run);
    return json(res, 201, run);
  }
  const runMatch = path.match(/^\/v1\/workload-runs\/([0-9a-f-]{36})(\/end)?$/);
  if (runMatch) {
    if (!authCheck(req, res)) return;
    const run = workloadRuns.get(runMatch[1]);
    if (!run) return json(res, 404, { error: "run not found" });
    if (method === "GET" && !runMatch[2]) return json(res, 200, run);
    if (method === "POST" && runMatch[2]) {
      let body;
      try { body = JSON.parse(await readBody(req)); }
      catch { return json(res, 400, { error: "invalid JSON" }); }
      if (!["completed", "failed", "cancelled"].includes(body.state)) {
        return json(res, 400, { error: "invalid end state" });
      }
      run.state = body.state;
      return json(res, 200, run);
    }
  }

  // GET /auth/me
  if (method === "GET" && path === "/auth/me") {
    if (!authCheck(req, res)) return;
    return json(res, 200, {
      id: "1",
      email: MOCK_EMAIL,
      username: "e2e-user",
      preferred_username: "e2e-user",
      name: "E2E Test User",
    });
  }

  // POST /auth/api-keys
  if (method === "POST" && path === "/auth/api-keys") {
    if (!authCheck(req, res)) return;
    const body = await readBody(req);
    let name = "cli-key";
    try {
      const parsed = JSON.parse(body);
      name = parsed.name || name;
    } catch {}
    return json(res, 201, {
      id: "mock-key-id-1",
      name,
      key: MOCK_API_KEY,
      prefix: MOCK_API_KEY.slice(0, 8),
      suffix: MOCK_API_KEY.slice(-4),
      source: "cli",
      created_at: new Date().toISOString(),
      expires_at: new Date(Date.now() + 365 * 86400000).toISOString(),
      status: "active",
    });
  }

  // POST /auth/validate-api-key
  if (method === "POST" && path === "/auth/validate-api-key") {
    const body = await readBody(req);
    let apiKey = "";
    try {
      apiKey = JSON.parse(body).api_key || "";
    } catch {}
    if (apiKey === MOCK_API_KEY) {
      return json(res, 200, {
        valid: true,
        user_id: "1",
        email: MOCK_EMAIL,
      });
    }
    return json(res, 200, { valid: false, error: "invalid api key" });
  }

  // GET /v1/models
  if (method === "GET" && path === "/v1/models") {
    if (!authCheck(req, res)) return;
    // `tokamak launch claude` refuses to start unless the server says native
    // Claude routing is configured (src/claude/routing.rs), so say so.
    return json(res, 200, { data: MOCK_MODELS }, { "x-tokamak-native-claude-routing": "configured" });
  }

  // GET /v1/usage/limits/current
  if (method === "GET" && path === "/v1/usage/limits/current") {
    if (!authCheck(req, res)) return;
    const provider = url.searchParams.get("provider") || "codex";
    const source = url.searchParams.get("source") || "otlp";
    const teamId = url.searchParams.get("team_id");
    const now = new Date();
    const reset = new Date(now.getTime() + 2 * 60 * 60 * 1000);
    return json(res, 200, {
      allowed: true,
      decisions: [
        {
          policy: {
            id: 42,
            scope_kind: teamId ? "team" : "user",
            scope_id: teamId ? Number(teamId) : 1,
            allocation: teamId ? "shared" : "per_user",
            window_seconds: 18000,
            limit_usd: "25",
            limit_requests: 100,
            limit_total_tokens: 500000,
            provider,
            model: url.searchParams.get("model"),
            source,
            enabled: true,
            enforcement_mode: "observe",
            description: "Mock five-hour usage limit",
          },
          window: {
            id: 1001,
            policy_id: 42,
            subject_key: teamId ? "shared" : "user:1",
            window_start: now.toISOString(),
            window_end: reset.toISOString(),
            used_requests: 12,
            used_total_tokens: 120000,
            used_cost_usd: "6.5",
            reserved_requests: 1,
            reserved_total_tokens: 5000,
            reserved_cost_usd: "0.25",
            status: "active",
          },
          subject_key: teamId ? "shared" : "user:1",
          would_exceed: false,
          remaining: {
            requests: 87,
            total_tokens: 375000,
            cost_usd: "18.25",
          },
          used: {
            requests: 12,
            total_tokens: 120000,
            cost_usd: "6.5",
          },
          reserved: {
            requests: 1,
            total_tokens: 5000,
            cost_usd: "0.25",
          },
          limit: {
            requests: 100,
            total_tokens: 500000,
            cost_usd: "25",
          },
        },
      ],
    });
  }

  // GET /v1/usage/me
  if (method === "GET" && (path === "/v1/usage/me" || path.startsWith("/v1/usage"))) {
    if (!authCheck(req, res)) return;
    return json(res, 200, {
      total_requests: 42,
      total_tokens: 100000,
      period: url.searchParams.get("period") || "day",
      usage: [
        {
          date: new Date().toISOString().split("T")[0],
          requests: 42,
          input_tokens: 60000,
          output_tokens: 40000,
        },
      ],
    });
  }

  // GET /v1/mcp-tools
  if (method === "GET" && path === "/v1/mcp-tools") {
    if (!authCheck(req, res)) return;
    return json(res, 200, {
      data: [
        { id: "mock-tool-1", name: "Mock Search", enabled: true },
        { id: "mock-tool-2", name: "Mock Browse", enabled: false },
      ],
    });
  }

  // GET /v1/pm/projects
  if (method === "GET" && path === "/v1/pm/projects") {
    if (!authCheck(req, res)) return;
    return json(res, 200, {
      data: [
        { id: "proj-1", name: "Mock Project", key: "MOCK" },
      ],
    });
  }

  // ── Agent Pool endpoints ────────────────────────────────────────

  // POST /v1/agent-pool/contribute
  if (method === "POST" && path === "/v1/agent-pool/contribute") {
    if (!authCheck(req, res)) return;
    const body = JSON.parse(await readBody(req));
    const hint = (body.token || "").slice(-4);
    const tokenType = (body.token || "").startsWith("sk-ant-") ? "api_key" : "session";
    return json(res, 201, {
      id: 1,
      token_type: tokenType,
      token_hint: hint,
      usage_limit_percent: body.usage_limit_percent || 100,
      shared: body.shared || false,
      status: "active",
      created_at: new Date().toISOString(),
    });
  }

  // GET /v1/agent-pool/status
  if (method === "GET" && path === "/v1/agent-pool/status") {
    if (!authCheck(req, res)) return;
    return json(res, 200, {
      id: 1,
      token_type: "api_key",
      token_hint: "Ab3x",
      usage_limit_percent: 100,
      shared: false,
      status: "active",
      total_requests: 42,
      total_tokens_served: 125000,
      last_used_at: new Date().toISOString(),
      created_at: new Date().toISOString(),
      updated_at: new Date().toISOString(),
    });
  }

  // POST /v1/agent-pool/pause
  if (method === "POST" && path === "/v1/agent-pool/pause") {
    if (!authCheck(req, res)) return;
    return json(res, 200, { status: "paused" });
  }

  // POST /v1/agent-pool/resume
  if (method === "POST" && path === "/v1/agent-pool/resume") {
    if (!authCheck(req, res)) return;
    return json(res, 200, { status: "active" });
  }

  // POST /v1/agent-pool/revoke
  if (method === "POST" && path === "/v1/agent-pool/revoke") {
    if (!authCheck(req, res)) return;
    return json(res, 200, { status: "revoked" });
  }

  // GET /v1/agent-pool/stats
  if (method === "GET" && path === "/v1/agent-pool/stats") {
    if (!authCheck(req, res)) return;
    return json(res, 200, {
      contribution_status: "active",
      usage_limit_percent: 100,
      token_hint: "Ab3x",
      total_tokens_served: 125000,
      total_requests_served: 42,
      total_tokens_consumed: 89000,
      total_requests_made: 31,
    });
  }

  // GET /v1/agent-pool/team-summary
  if (method === "GET" && path === "/v1/agent-pool/team-summary") {
    if (!authCheck(req, res)) return;
    return json(res, 200, {
      total_contributors: 5,
      active_contributors: 4,
      total_tokens_served: 1250000,
      total_requests_served: 420,
    });
  }

  // PUT /v1/agent-pool/usage-limit
  if (method === "PUT" && path === "/v1/agent-pool/usage-limit") {
    if (!authCheck(req, res)) return;
    const body = JSON.parse(await readBody(req));
    return json(res, 200, { usage_limit_percent: body.usage_limit_percent });
  }

  // ── Anthropic Messages API mock ────────────────────────────────────

  // POST /v1/messages — Anthropic native format (used by `tokamak run claude`)
  if (method === "POST" && path === "/v1/messages") {
    if (!authCheck(req, res)) return;
    const body = JSON.parse(await readBody(req));

    // Simulate rate limit if requested via header
    if (req.headers["x-simulate-rate-limit"] === "true") {
      return json(res, 429, {
        type: "error",
        error: { type: "rate_limit_error", message: "Rate limit exceeded" },
      });
    }

    // Return Anthropic-format response with pool source header
    res.setHeader("X-Pool-Source", "own");
    return json(res, 200, {
      id: "msg_mock_001",
      type: "message",
      role: "assistant",
      model: body.model || "claude-sonnet-4-20250514",
      content: [{ type: "text", text: "pong" }],
      stop_reason: "end_turn",
      usage: { input_tokens: 10, output_tokens: 1 },
    });
  }

  // Fallback
  json(res, 404, { error: "not_found", path, method });
});

server.listen(PORT, "127.0.0.1", () => {
  // Print machine-readable startup line for test scripts to detect
  console.log(`MOCK_API_READY|port=${PORT}|key=${MOCK_API_KEY}|email=${MOCK_EMAIL}|token=${MOCK_ACCESS_TOKEN}`);
});

// Graceful shutdown
process.on("SIGTERM", () => server.close());
process.on("SIGINT", () => server.close());
