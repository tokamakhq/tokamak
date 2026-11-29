// Tokamak's end-to-end suite on tester-army/e2e.
//
// The environment is supplied from outside: set APP_URL (and QA_BASE_URL).
// No app.command here, so nothing is booted twice.
// A replay never has a model key; every agent.act replays from the recorded
// cache under --strict-cache, and a test that needs a live judgment is tagged
// `judgment` and excluded from replay.
import type { E2EConfig } from 'e2e';
import { web } from '@e2e-dev/web';
import { createOpenAICompatible } from '@ai-sdk/openai-compatible';

// Model phases only (recording, explore). Any OpenAI-compatible endpoint —
// a Tokamak router, Ollama, vLLM, a provider's compatible endpoint — named
// EXPLICITLY by LLM_BASE_URL: there is no default, and in particular not the
// production router, which the suite never targets. A replay
// sets neither variable; with --strict-cache every agent step comes from the
// committed cache and the provider is never asked for anything, and a cache
// miss is a named REPLAY_STALE failure rather than a quiet model call.
const llm = createOpenAICompatible({
  name: 'llm',
  baseURL: process.env.LLM_BASE_URL ?? 'http://llm.unset.invalid/v1',
  apiKey: process.env.LLM_API_KEY ?? 'unset-in-replay',
  supportsStructuredOutputs: true,
});

const apiKey = process.env.E2E_API_KEY?.trim();

export default {
  projectId: 'tokamak-qa',
  tests: ['tests/**/*.e2e.ts'],
  targets: [
    {
      name: 'web',
      engine: web({ browser: 'chromium' }),
      app: { url: process.env.APP_URL ?? process.env.QA_BASE_URL ?? 'http://127.0.0.1:3001', identity: 'tokamak-web' },
    },
  ],
  // Registered so the value is redacted from reports, traces and the model
  // prompt even where a test reads it from the environment to sign API
  // requests. Spread conditionally: a static secret must be at least six
  // characters, so an empty value would fail config load in a replay.
  ...(apiKey ? { secrets: { 'api-key': apiKey } } : {}),
  agents: {
    default: {
      model: llm.chatModel(process.env.QA_MODEL ?? 'claude-haiku-4-5-20251001'),
      system: 'You are QA for the Tokamak console. Act only through visible controls and verify every outcome on screen.',
      context: 'Create nothing and spend no credits. Sessions come from a preview login or an API key; there is no password login here. The navigation rail has a Workspace group (Home, Analytics, People, Agents) and an Organization group.',
    },
  },
  timeout: 120_000,
  retries: 0,
  video: 'off',
  trace: 'retain-on-failure',
  cache: process.env.CI ? 'read-only' : 'read-write',
} satisfies E2EConfig;
