import { describe, expect, it } from "vitest";
import type { AudioSettingsResponse } from "@/services/audio-settings-service";
import {
  REALTIME_FIELDS,
  SPEECH_FIELDS,
  describeChange,
  formatPerMinute,
  isUnservable,
  modelOptions,
  toDraft,
  validateDraft,
} from "./audio-settings-model";

const settings = {
  speech_enabled: true,
  speech_model: "openai/gpt-realtime-2.1-mini",
  speech_fallback_model: "",
  speech_voice: "marin",
  speech_format: "wav",
  speech_retries: 2,
  speech_max_input_chars: 4096,
  realtime_enabled: true,
  realtime_transcription_model: "",
  realtime_max_session_seconds: 900,
  realtime_idle_timeout_seconds: 300,
  realtime_output_cap: 4096,
  realtime_max_sessions_per_org: 20,
};

const response: AudioSettingsResponse = {
  settings,
  defaults: settings,
  sources: Object.fromEntries(Object.keys(settings).map((k) => [k, "env"])) as AudioSettingsResponse["sources"],
  bounds: {
    speech_retries: { min: 0, max: 5 },
    speech_max_input_chars: { min: 1, max: 4096 },
    realtime_max_session_seconds: { min: 60, max: 3600 },
    realtime_idle_timeout_seconds: { min: 30, max: 3600 },
    realtime_output_cap: { min: 64, max: 4096 },
    realtime_max_sessions_per_org: { min: 0, max: 1000 },
  },
  options: { voices: ["alloy", "marin", "cedar"], formats: ["wav", "pcm"] },
  hot: true,
};

describe("audio settings model", () => {
  it("covers all thirteen settings, each once", () => {
    const all = [...SPEECH_FIELDS, ...REALTIME_FIELDS];
    expect(new Set(all).size).toBe(13);
    expect(all.sort()).toEqual(Object.keys(settings).sort());
  });

  it("answers no change for an untouched form", () => {
    const { errors, changes } = validateDraft(toDraft(settings), response);
    expect(errors).toEqual({});
    expect(changes).toEqual({});
  });

  it("answers only the fields that moved, typed", () => {
    const draft = toDraft(settings);
    draft.speech_model = "openai/gpt-realtime-2.1";
    draft.speech_retries = "3";
    draft.realtime_enabled = false;
    expect(validateDraft(draft, response).changes).toEqual({
      speech_model: "openai/gpt-realtime-2.1",
      speech_retries: 3,
      realtime_enabled: false,
    });
  });

  it("refuses values outside the server's bounds and options", () => {
    const draft = toDraft(settings);
    draft.speech_retries = "9";
    draft.realtime_output_cap = "abc";
    draft.speech_voice = "nobody";
    draft.speech_model = "";
    const { errors, changes } = validateDraft(draft, response);
    expect(Object.keys(errors).sort()).toEqual(["realtime_output_cap", "speech_model", "speech_retries", "speech_voice"]);
    expect(changes).toEqual({});
  });

  it("lets an optional model be cleared", () => {
    const current = { ...response, settings: { ...settings, speech_fallback_model: "openai/gpt-realtime-2.1" } };
    const draft = toDraft(current.settings);
    draft.speech_fallback_model = "";
    expect(validateDraft(draft, current).changes).toEqual({ speech_fallback_model: "" });
    expect(describeChange("speech_fallback_model", "", current)).toBe(
      "Fallback model: openai/gpt-realtime-2.1 → None — retry on the default model only",
    );
  });

  it("offers active priced models, cheapest first, priced per minute", () => {
    const models = [
      { model_public_id: "openai/gpt-realtime-2.1", active: true, pricing: { lines: [{ unit: "per_1k_audio_output_tokens", amount_micro_usd: 64000 }] } },
      { model_public_id: "openai/gpt-realtime-2.1-mini", active: true, pricing: { lines: [{ unit: "per_1k_audio_output_tokens", amount_micro_usd: 20000 }] } },
      { model_public_id: "openai/gpt-transcribe", active: true, pricing: { lines: [{ unit: "per_1k_audio_input_seconds", amount_micro_usd: 75000 }] } },
      { model_public_id: "openai/gpt-old", active: false, pricing: { lines: [{ unit: "per_1k_audio_output_tokens", amount_micro_usd: 1 }] } },
      { model_public_id: "openai/gpt-5", active: true, pricing: { lines: [{ unit: "per_1k_prompt_tokens", amount_micro_usd: 1 }] } },
    ];
    const realtime = modelOptions(models, "realtime");
    expect(realtime.map((o) => o.id)).toEqual(["openai/gpt-realtime-2.1-mini", "openai/gpt-realtime-2.1"]);
    expect(formatPerMinute(realtime[0].perMinute)).toBe("≈ $0.024/min");
    const transcription = modelOptions(models, "transcription");
    expect(transcription.map((o) => o.id)).toEqual(["openai/gpt-transcribe"]);
    expect(formatPerMinute(transcription[0].perMinute)).toBe("≈ $0.0045/min");
    expect(isUnservable("openai/gpt-old", realtime)).toBe(true);
    expect(isUnservable("", realtime)).toBe(false);
  });
});
