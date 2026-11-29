// Flow: Inference through the gateway (qa/flows/08-inference.md)
//
// The product's core path: a key calls a model and is billed for it. Every
// assertion is about the CONTRACT — status, shape, token accounting, stream
// framing — never about what the model wrote, so a run stays deterministic
// while still calling a real model. Requests are capped at a handful of
// output tokens on the cheap model E2E_INFERENCE_MODEL names.
import { test, expect, type APIRequestContext, type APIResponse } from '@playwright/test';
import { anonymousApi, apiWithBearer, credential, credentialVar } from './fixtures';

const MODEL = process.env.E2E_INFERENCE_MODEL?.trim() ?? '';
const PROMPT = 'Reply with the single word: pong';
const MAX_TOKENS = 16;

function requireModel(): void {
  test.skip(!MODEL, 'no E2E_INFERENCE_MODEL: name a cheap model this deployment serves in the environment\'s `env`');
}

function ownerKey(): string {
  const key = credential('E2E_API_KEY');
  // Inference needs a real key: a session JWT from a password login is not an
  // inference credential, and preview tokens are refused by the model routes.
  test.skip(!key, `no ${credentialVar('E2E_API_KEY')}; the inference flow calls models with the owner's key`);
  return key as string;
}

async function body(r: APIResponse): Promise<string> {
  return (await r.text()).slice(0, 400);
}

interface ChatCompletion {
  id?: string;
  object?: string;
  model?: string;
  choices?: { index?: number; message?: { role?: string; content?: string | null }; finish_reason?: string | null }[];
  usage?: { prompt_tokens?: number; completion_tokens?: number; total_tokens?: number };
}

/** The assertions every successful chat completion must satisfy, whichever credential asked. */
function expectCompletion(c: ChatCompletion, label: string): void {
  expect(c.object, `${label}: object`).toBe('chat.completion');
  expect(c.id, `${label}: a completion has an id`).toBeTruthy();
  // An upstream stub (a retired model answering "no longer available" as a
  // 200) arrives with model "model" and zero usage; it is not a completion.
  expect(c.model, `${label}: the served model is named`).toBeTruthy();
  expect(c.model, `${label}: the served model is a real model, not a placeholder`).not.toBe('model');
  const choice = c.choices?.[0];
  expect(choice?.message?.role, `${label}: the first choice is the assistant's`).toBe('assistant');
  expect(typeof choice?.message?.content === 'string' && choice.message.content.length > 0, `${label}: the reply has text`).toBe(true);
  expect(choice?.finish_reason, `${label}: the choice says why it stopped`).toBeTruthy();
  expect(c.usage?.prompt_tokens ?? 0, `${label}: prompt tokens are counted`).toBeGreaterThan(0);
  expect(c.usage?.completion_tokens ?? 0, `${label}: completion tokens are counted`).toBeGreaterThan(0);
}

async function chat(api: APIRequestContext, extra: Record<string, unknown> = {}): Promise<APIResponse> {
  return api.post('/v1/chat/completions', {
    data: { model: MODEL, messages: [{ role: 'user', content: PROMPT }], max_tokens: MAX_TOKENS, ...extra },
    timeout: 90_000,
  });
}

/** Split a text/event-stream body into its events: `event:` name (if any) and the parsed `data:` payload. */
function sse(text: string): { event?: string; data: string }[] {
  const out: { event?: string; data: string }[] = [];
  for (const block of text.split(/\r?\n\r?\n/)) {
    let event: string | undefined;
    const data: string[] = [];
    for (const line of block.split(/\r?\n/)) {
      if (line.startsWith('event:')) event = line.slice(6).trim();
      else if (line.startsWith('data:')) data.push(line.slice(5).trimStart());
    }
    if (data.length || event) out.push({ event, data: data.join('\n') });
  }
  return out;
}

test.describe('Inference through the gateway', () => {
  test.describe.configure({ timeout: 180_000 });

  test('a chat completion is answered and accounted', async () => {
    requireModel();
    const api = await apiWithBearer(ownerKey());
    const r = await chat(api);
    expect(r.status(), `POST /v1/chat/completions (${MODEL}): ${await body(r)}`).toBe(200);
    expect(r.headers()['content-type'] ?? '').toContain('application/json');
    // The two ids an operator correlates a customer report with.
    expect(r.headers()['x-request-id'], 'the gateway names the request').toBeTruthy();
    expect(r.headers()['x-tokamak-execution-id'], 'core names the execution').toBeTruthy();
    const c = (await r.json()) as ChatCompletion;
    expectCompletion(c, MODEL);
    test.info().annotations.push({ type: 'usage', description: `${MODEL}: ${JSON.stringify(c.usage)}` });
    await api.dispose();
  });

  test('a streamed chat completion is framed as server-sent events and ends with usage and [DONE]', async () => {
    requireModel();
    const api = await apiWithBearer(ownerKey());
    const r = await chat(api, { stream: true, stream_options: { include_usage: true } });
    expect(r.status(), `streamed POST /v1/chat/completions: ${await body(r)}`).toBe(200);
    expect(r.headers()['content-type'] ?? '').toContain('text/event-stream');
    const events = sse(await r.text());
    expect(events.length, 'the stream carries events').toBeGreaterThan(1);
    expect(events.at(-1)?.data, 'the stream ends with [DONE]').toBe('[DONE]');
    const chunks = events
      .filter((e) => e.data && e.data !== '[DONE]')
      .map((e) => JSON.parse(e.data) as { object?: string; error?: unknown; choices?: { delta?: { content?: string | null } }[]; usage?: ChatCompletion['usage'] });
    expect(chunks.filter((c) => c.error), 'no error event inside a 200 stream').toEqual([]);
    for (const c of chunks) expect(c.object, 'every chunk is a completion chunk').toBe('chat.completion.chunk');
    const text = chunks.map((c) => c.choices?.[0]?.delta?.content ?? '').join('');
    expect(text.length, 'the deltas carry text').toBeGreaterThan(0);
    const usage = chunks.map((c) => c.usage).filter(Boolean).at(-1);
    expect(usage?.completion_tokens ?? 0, 'include_usage reports completion tokens').toBeGreaterThan(0);
    await api.dispose();
  });

  test('the Anthropic Messages API answers, plain and streamed', async () => {
    requireModel();
    const api = await apiWithBearer(ownerKey());
    const req = { model: MODEL, max_tokens: MAX_TOKENS, messages: [{ role: 'user', content: PROMPT }] };
    const headers = { 'anthropic-version': '2023-06-01' };

    const r = await api.post('/v1/messages', { data: req, headers, timeout: 90_000 });
    expect(r.status(), `POST /v1/messages: ${await body(r)}`).toBe(200);
    const m = (await r.json()) as {
      type?: string;
      role?: string;
      content?: { type?: string; text?: string }[];
      stop_reason?: string | null;
      usage?: { input_tokens?: number; output_tokens?: number };
    };
    expect(m.type).toBe('message');
    expect(m.role).toBe('assistant');
    const text = (m.content ?? []).filter((b) => b.type === 'text').map((b) => b.text ?? '').join('');
    expect(text.length, 'a text block carries the reply').toBeGreaterThan(0);
    expect(m.stop_reason, 'the message says why it stopped').toBeTruthy();
    expect(m.usage?.input_tokens ?? 0).toBeGreaterThan(0);
    expect(m.usage?.output_tokens ?? 0).toBeGreaterThan(0);

    const s = await api.post('/v1/messages', { data: { ...req, stream: true }, headers, timeout: 90_000 });
    expect(s.status(), `streamed POST /v1/messages: ${await body(s)}`).toBe(200);
    const names = sse(await s.text()).map((e) => e.event);
    expect(names[0], 'a message stream opens with message_start').toBe('message_start');
    expect(names.at(-1), 'and closes with message_stop').toBe('message_stop');
    expect(names, 'carrying at least one content delta').toContain('content_block_delta');
    expect(names, 'and no error event').not.toContain('error');
    await api.dispose();
  });

  test('the Responses API answers with a completed response', async () => {
    requireModel();
    const api = await apiWithBearer(ownerKey());
    const r = await api.post('/v1/responses', { data: { model: MODEL, input: PROMPT, max_output_tokens: MAX_TOKENS }, timeout: 90_000 });
    expect(r.status(), `POST /v1/responses: ${await body(r)}`).toBe(200);
    const res = (await r.json()) as {
      object?: string;
      status?: string;
      error?: unknown;
      output?: { type?: string; content?: { type?: string; text?: string }[] }[];
      usage?: { input_tokens?: number; output_tokens?: number };
    };
    expect(res.object).toBe('response');
    expect(res.status).toBe('completed');
    expect(res.error ?? null).toBeNull();
    const text = (res.output ?? [])
      .filter((o) => o.type === 'message')
      .flatMap((o) => o.content ?? [])
      .filter((c) => c.type === 'output_text')
      .map((c) => c.text ?? '')
      .join('');
    expect(text.length, 'an output_text part carries the reply').toBeGreaterThan(0);
    expect(res.usage?.output_tokens ?? 0).toBeGreaterThan(0);
    await api.dispose();
  });

  test('the key also authenticates as x-api-key', async () => {
    requireModel();
    const key = ownerKey();
    const api = await anonymousApi();
    const r = await api.post('/v1/chat/completions', {
      headers: { 'x-api-key': key },
      data: { model: MODEL, messages: [{ role: 'user', content: PROMPT }], max_tokens: MAX_TOKENS },
      timeout: 90_000,
    });
    expect(r.status(), `x-api-key POST /v1/chat/completions: ${await body(r)}`).toBe(200);
    expectCompletion((await r.json()) as ChatCompletion, `${MODEL} via x-api-key`);
    await api.dispose();
  });

  test('an agent key calls models as the agent and reaches no account route', async () => {
    requireModel();
    const key = credential('E2E_AGENT_API_KEY');
    test.skip(!key, `no ${credentialVar('E2E_AGENT_API_KEY')}; provide a key of an existing agent in the organization`);
    const agent = await apiWithBearer(key as string);
    const me = await agent.get('/v1/me/identity');
    expect(me.status(), await body(me)).toBe(200);
    const identity = (await me.json()) as { auth_method?: string; service_account_id?: string | null; is_admin?: boolean };
    expect(identity.auth_method).toBe('api_key');
    expect(identity.service_account_id ?? '', 'the key authenticates as an agent, not a person').toMatch(/^sa_[0-9a-f]+$/);
    expect(identity.is_admin ?? false, 'an agent is never a platform administrator').toBe(false);

    const r = await chat(agent);
    expect(r.status(), `agent POST /v1/chat/completions: ${await body(r)}`).toBe(200);
    expectCompletion((await r.json()) as ChatCompletion, `${MODEL} as the agent`);

    for (const path of ['/v1/me/organizations', '/auth/api-keys', '/v1/admin/active-org/members']) {
      const denied = await agent.get(path);
      expect(denied.status(), `agent key on ${path}: ${await body(denied)}`).toBe(403);
    }
    await agent.dispose();
  });

  test('refusals are typed: no key, a wrong key, no model, an unknown model', async () => {
    requireModel();
    const key = ownerKey();
    const messages = [{ role: 'user', content: 'x' }];
    const cases: { label: string; bearer: string | null; data: Record<string, unknown>; status: number }[] = [
      { label: 'no credential', bearer: null, data: { model: MODEL, messages, max_tokens: 1 }, status: 401 },
      { label: 'a key that does not exist', bearer: 'sk_live_qa_not_a_real_key_000000000000', data: { model: MODEL, messages, max_tokens: 1 }, status: 401 },
      { label: 'no model', bearer: key, data: { messages, max_tokens: 1 }, status: 400 },
      { label: 'a model nobody serves', bearer: key, data: { model: 'qa/does-not-exist', messages, max_tokens: 1 }, status: 404 },
    ];
    for (const c of cases) {
      const api = c.bearer ? await apiWithBearer(c.bearer) : await anonymousApi();
      const r = await api.post('/v1/chat/completions', { data: c.data });
      expect(r.status(), `${c.label}: ${await body(r)}`).toBe(c.status);
      expect(r.headers()['content-type'] ?? '', `${c.label}: the refusal is JSON`).toContain('application/json');
      const b = (await r.json()) as { error?: unknown };
      expect(b.error, `${c.label}: the refusal names an error`).toBeTruthy();
      await api.dispose();
    }
  });
});
