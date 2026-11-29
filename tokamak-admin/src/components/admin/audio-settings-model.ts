import type { AudioField, AudioSettings, AudioSettingsResponse } from "@/services/audio-settings-service";

// Audio settings — the page's pure logic (no React), tested on its own.

export type FieldKind = "bool" | "int" | "model" | "select";

export interface FieldMeta {
  label: string;
  hint: string;
  kind: FieldKind;
  /** model fields: which catalog models fit (Realtime or transcription). */
  models?: "realtime" | "transcription";
  /** model fields that may be empty, and what empty means. */
  emptyLabel?: string;
  unit?: string;
}

export const SPEECH_FIELDS: AudioField[] = [
  "speech_enabled",
  "speech_model",
  "speech_fallback_model",
  "speech_voice",
  "speech_format",
  "speech_retries",
  "speech_max_input_chars",
];

export const REALTIME_FIELDS: AudioField[] = [
  "realtime_enabled",
  "realtime_transcription_model",
  "realtime_max_session_seconds",
  "realtime_idle_timeout_seconds",
  "realtime_output_cap",
  "realtime_max_sessions_per_org",
];

export const FIELD_META: Record<AudioField, FieldMeta> = {
  speech_enabled: {
    label: "Text to speech",
    hint: "Serve POST /v1/audio/speech. Off answers 404.",
    kind: "bool",
  },
  speech_model: {
    label: "Default model",
    hint: "Reads speech when a request names an OpenAI TTS model (tts-1, gpt-4o-mini-tts) or none.",
    kind: "model",
    models: "realtime",
  },
  speech_fallback_model: {
    label: "Fallback model",
    hint: "Tried once for a sentence the default model did not read back verbatim.",
    kind: "model",
    models: "realtime",
    emptyLabel: "None — retry on the default model only",
  },
  speech_voice: {
    label: "Default voice",
    hint: "Used when a request names no voice.",
    kind: "select",
  },
  speech_format: {
    label: "Default format",
    hint: "Used when a request names no response_format. mp3, opus, aac and flac are not served.",
    kind: "select",
  },
  speech_retries: {
    label: "Retries per sentence",
    hint: "Attempts after the first when the read-back does not match the text. Every attempt is billed.",
    kind: "int",
  },
  speech_max_input_chars: {
    label: "Longest input",
    hint: "Characters per request (OpenAI's limit is 4,096).",
    kind: "int",
    unit: "characters",
  },
  realtime_enabled: {
    label: "Realtime API",
    hint: "WebSocket sessions, WebRTC calls and client secrets. Off answers 404; open sessions run on.",
    kind: "bool",
  },
  realtime_transcription_model: {
    label: "Transcription model",
    hint: "What a transcription-only session is admitted on before its client names a model.",
    kind: "model",
    models: "transcription",
    emptyLabel: "Built-in order (gpt-live-transcribe, gpt-realtime-whisper, gpt-transcribe)",
  },
  realtime_max_session_seconds: {
    label: "Session length",
    hint: "A session or call closes after this long. Applies to sessions opened after a change.",
    kind: "int",
    unit: "seconds",
  },
  realtime_idle_timeout_seconds: {
    label: "Idle timeout",
    hint: "A WebSocket session with no event in either direction this long is closed.",
    kind: "int",
    unit: "seconds",
  },
  realtime_output_cap: {
    label: "Output cap per response",
    hint: "The most output tokens one response may produce, and the bound its credit hold is priced at.",
    kind: "int",
    unit: "tokens",
  },
  realtime_max_sessions_per_org: {
    label: "Sessions per organization",
    hint: "Open calls across the platform, and WebSocket sessions on each server. 0 is no cap.",
    kind: "int",
  },
};

/** The form's values: numbers as typed strings, so a blank stays blank. */
export type Draft = Record<AudioField, string | boolean>;

export function toDraft(settings: AudioSettings): Draft {
  const draft = {} as Draft;
  for (const field of [...SPEECH_FIELDS, ...REALTIME_FIELDS]) {
    const v = settings[field];
    draft[field] = typeof v === "number" ? String(v) : v;
  }
  return draft;
}

export type DraftErrors = Partial<Record<AudioField, string>>;

/** Validates the draft against the server's bounds and options, and answers
 * the fields that differ from what is applied. */
export function validateDraft(
  draft: Draft,
  current: AudioSettingsResponse,
): { errors: DraftErrors; changes: Partial<AudioSettings> } {
  const errors: DraftErrors = {};
  const changes: Partial<AudioSettings> = {};
  const set = <K extends AudioField>(field: K, value: AudioSettings[K]) => {
    if (current.settings[field] !== value) changes[field] = value;
  };
  for (const field of [...SPEECH_FIELDS, ...REALTIME_FIELDS]) {
    const meta = FIELD_META[field];
    const raw = draft[field];
    switch (meta.kind) {
      case "bool":
        set(field, Boolean(raw) as never);
        break;
      case "int": {
        const text = String(raw).trim();
        const bound = current.bounds[field];
        if (!/^\d+$/.test(text)) {
          errors[field] = "Enter a whole number.";
          break;
        }
        const n = Number(text);
        if (bound && (n < bound.min || n > bound.max)) {
          errors[field] = `Between ${bound.min.toLocaleString()} and ${bound.max.toLocaleString()}.`;
          break;
        }
        set(field, n as never);
        break;
      }
      case "model": {
        const text = String(raw).trim();
        if (text === "" && !meta.emptyLabel) {
          errors[field] = "Choose a model.";
          break;
        }
        if (/\s/.test(text)) {
          errors[field] = "A model id has no spaces.";
          break;
        }
        set(field, text as never);
        break;
      }
      case "select": {
        const text = String(raw);
        const allowed = field === "speech_voice" ? current.options.voices : current.options.formats;
        if (!allowed.includes(text)) {
          errors[field] = "Choose one of the listed values.";
          break;
        }
        set(field, text as never);
        break;
      }
    }
  }
  return { errors, changes };
}

/** A change shown in the confirm dialog, in display terms. */
export function describeChange(field: AudioField, value: AudioSettings[AudioField], current: AudioSettingsResponse): string {
  const show = (v: unknown) => {
    if (typeof v === "boolean") return v ? "on" : "off";
    if (v === "") return FIELD_META[field].emptyLabel ?? "empty";
    return String(v);
  };
  return `${FIELD_META[field].label}: ${show(current.settings[field])} → ${show(value)}`;
}

// ── Model options ──────────────────────────────────────────────────────────

interface PricedModel {
  model_public_id: string;
  model_display_name?: string;
  active?: boolean;
  pricing?: { lines?: { unit: string; amount_micro_usd: number }[] };
}

export interface ModelOption {
  id: string;
  label: string;
  /** USD per minute of audio, at list rates; undefined when not priced. */
  perMinute?: number;
}

// A Realtime model speaks 20 audio tokens per second (measured 2026-11-03),
// so a minute of speech is 1.2 thousand audio output tokens.
const AUDIO_OUT_K_PER_MINUTE = 1.2;

/** The active catalog models a model field may name: Realtime models (priced
 * on audio output) or transcription models (priced per second). */
export function modelOptions(models: PricedModel[], kind: "realtime" | "transcription"): ModelOption[] {
  const out: ModelOption[] = [];
  const seen = new Set<string>();
  for (const m of models) {
    if (m.active === false || seen.has(m.model_public_id)) continue;
    const lines = m.pricing?.lines ?? [];
    const unit = kind === "realtime" ? "per_1k_audio_output_tokens" : "per_1k_audio_input_seconds";
    const line = lines.find((l) => l.unit === unit);
    if (!line) continue;
    seen.add(m.model_public_id);
    // µUSD per 1K → USD per minute: realtime 1.2K tokens a minute,
    // transcription 60 seconds = 0.06K.
    const perK = line.amount_micro_usd / 1_000_000;
    const perMinute = kind === "realtime" ? perK * AUDIO_OUT_K_PER_MINUTE : perK * 0.06;
    out.push({ id: m.model_public_id, label: m.model_display_name || m.model_public_id, perMinute });
  }
  return out.sort((a, b) => (a.perMinute ?? 0) - (b.perMinute ?? 0) || a.id.localeCompare(b.id));
}

export function formatPerMinute(perMinute: number | undefined): string {
  if (perMinute === undefined) return "";
  return `≈ $${perMinute < 0.01 ? perMinute.toFixed(4) : perMinute.toFixed(3)}/min`;
}

/** True when the configured model is not an active, priced catalog model —
 * requests would then be answered 404, so the page warns. */
export function isUnservable(model: string, options: ModelOption[]): boolean {
  return model.trim() !== "" && !options.some((o) => o.id === model.trim());
}
