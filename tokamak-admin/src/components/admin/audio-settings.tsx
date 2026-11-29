import { useCallback, useEffect, useMemo, useState } from "react";
import { AlertTriangle, AudioLines, Loader2, Mic, RefreshCw, RotateCcw, Save, Zap } from "lucide-react";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  Badge,
  Button,
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
  Input,
  Label,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Switch,
  toast,
} from "@tokamak/ui";
import {
  audioSettingsService,
  type AudioField,
  type AudioSettings,
  type AudioSettingsResponse,
} from "@/services/audio-settings-service";
import { providerModelService } from "@/services/admin-service";
import { settingsAccess, usePlatformRbacStore } from "@/stores/platform-rbac-store";
import {
  FIELD_META,
  REALTIME_FIELDS,
  SPEECH_FIELDS,
  describeChange,
  formatPerMinute,
  isUnservable,
  modelOptions,
  toDraft,
  validateDraft,
  type Draft,
  type DraftErrors,
  type ModelOption,
} from "./audio-settings-model";

// Audio — every speech and Realtime setting on one page: the model text is
// read aloud with (a Realtime model; mini is the recommended default), its
// fallback, voice, format and retries, and the Realtime session limits. A
// dedicated page rather than thirteen rows in Platform settings because the
// model fields need the catalog beside them (which models can serve, at what
// price per minute), and a save is validated whole.

const EMPTY = "__none__";

export function AudioSettingsPage() {
  const loadPlatformAccess = usePlatformRbacStore((s) => s.loadPlatformAccess);
  const access = usePlatformRbacStore(settingsAccess);
  const accessError = usePlatformRbacStore((s) => s.lastError);
  useEffect(() => {
    void loadPlatformAccess();
  }, [loadPlatformAccess]);
  if (access === "error") {
    return (
      <div className="space-y-2 text-sm text-muted-foreground">
        <p>Could not load your platform permissions: {accessError}</p>
        <Button variant="outline" size="sm" onClick={() => void loadPlatformAccess(true)}>
          <RefreshCw className="mr-2 h-4 w-4" />
          Retry
        </Button>
      </div>
    );
  }
  if (access === "loading") {
    return (
      <div className="flex items-center justify-center py-12" aria-label="Loading permissions">
        <Loader2 className="h-6 w-6 animate-spin text-muted-foreground" />
      </div>
    );
  }
  if (access === "denied") {
    return <p className="text-sm text-muted-foreground">Platform settings permission is required.</p>;
  }
  return <AudioSettingsForm />;
}

function AudioSettingsForm() {
  const [current, setCurrent] = useState<AudioSettingsResponse | null>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [realtimeModels, setRealtimeModels] = useState<ModelOption[]>([]);
  const [transcriptionModels, setTranscriptionModels] = useState<ModelOption[]>([]);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [confirming, setConfirming] = useState(false);

  const load = useCallback(async () => {
    try {
      const [settings, models] = await Promise.all([
        audioSettingsService.get(),
        providerModelService.listProviderModels({ active: true, limit: 500 }).catch(() => ({ data: [] })),
      ]);
      setLoadError(null);
      setCurrent(settings);
      setDraft(toDraft(settings.settings));
      setRealtimeModels(modelOptions(models.data ?? [], "realtime"));
      setTranscriptionModels(modelOptions(models.data ?? [], "transcription"));
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : String(err));
    }
  }, []);
  useEffect(() => {
    // Initial data fetch, the console-wide idiom (no query cache in this
    // app). Every state update inside load() happens after the first await.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    void load();
  }, [load]);

  const result = useMemo(
    () => (draft && current ? validateDraft(draft, current) : { errors: {} as DraftErrors, changes: {} }),
    [draft, current],
  );
  const changed = Object.keys(result.changes) as AudioField[];
  const invalid = Object.keys(result.errors).length > 0;
  const overridden = current ? Object.values(current.sources).some((s) => s === "admin") : false;

  async function save() {
    setSaving(true);
    try {
      const updated = await audioSettingsService.update(result.changes);
      setCurrent(updated);
      setDraft(toDraft(updated.settings));
      toast.success(updated.hot ? "Audio settings saved — they apply to the next request." : "Audio settings saved.");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
      setConfirming(false);
    }
  }

  async function reset() {
    setSaving(true);
    try {
      const updated = await audioSettingsService.reset();
      setCurrent(updated);
      setDraft(toDraft(updated.settings));
      toast.success("Audio settings restored to the deployment values.");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  }

  if (loadError) {
    return (
      <div className="space-y-2 text-sm text-muted-foreground">
        <p>Could not load the audio settings: {loadError}</p>
        <Button variant="outline" size="sm" onClick={() => void load()}>
          <RefreshCw className="mr-2 h-4 w-4" />
          Retry
        </Button>
      </div>
    );
  }
  if (!current || !draft) {
    return (
      <div className="flex items-center justify-center py-12" aria-label="Loading audio settings">
        <Loader2 className="h-6 w-6 animate-spin text-muted-foreground" />
      </div>
    );
  }

  const setField = (field: AudioField, value: string | boolean) => setDraft((d) => (d ? { ...d, [field]: value } : d));
  const field = (name: AudioField) => (
    <AudioFieldRow
      key={name}
      name={name}
      value={draft[name]}
      error={result.errors[name]}
      current={current}
      changed={name in result.changes}
      options={FIELD_META[name].models === "transcription" ? transcriptionModels : realtimeModels}
      onChange={(v) => setField(name, v)}
    />
  );

  return (
    <div className="space-y-6">
      <PageHeader
        title="Audio"
        description="Text to speech and the Realtime API: which model reads, in which voice, and the session limits."
        actions={
          <div className="flex items-center gap-2">
            {current.hot && (
              <Badge variant="secondary" className="gap-1">
                <Zap className="h-3 w-3" />
                Applies immediately
              </Badge>
            )}
            <Button variant="outline" onClick={() => void reset()} disabled={saving || !overridden}>
              <RotateCcw className="mr-2 h-4 w-4" />
              Restore defaults
            </Button>
            <Button onClick={() => setConfirming(true)} disabled={saving || invalid || changed.length === 0}>
              {saving ? <Loader2 className="mr-2 h-4 w-4 animate-spin" /> : <Save className="mr-2 h-4 w-4" />}
              Save{changed.length > 0 ? ` (${changed.length})` : ""}
            </Button>
          </div>
        }
      />

      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            <AudioLines className="h-5 w-5" />
            Text to speech
          </CardTitle>
          <CardDescription>
            POST /v1/audio/speech. A Realtime model reads each sentence; its read-back is checked against the text and
            retried when it differs. Every sentence and retry is billed as a Realtime turn.
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-5">{SPEECH_FIELDS.map(field)}</CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            <Mic className="h-5 w-5" />
            Realtime
          </CardTitle>
          <CardDescription>
            Voice sessions over WebSocket and WebRTC. Each turn is admitted before it starts and settled from its own
            usage.
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-5">{REALTIME_FIELDS.map(field)}</CardContent>
      </Card>

      <AlertDialog open={confirming} onOpenChange={setConfirming}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Save audio settings?</AlertDialogTitle>
            <AlertDialogDescription asChild>
              <div className="space-y-1 text-sm">
                <p>These apply to the next request on every server (within about 30 seconds on the others):</p>
                <ul className="list-disc space-y-0.5 pl-5">
                  {changed.map((f) => (
                    <li key={f}>{describeChange(f, result.changes[f] as AudioSettings[AudioField], current)}</li>
                  ))}
                </ul>
              </div>
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction onClick={() => void save()}>Save</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}

function AudioFieldRow(props: {
  name: AudioField;
  value: string | boolean;
  error?: string;
  current: AudioSettingsResponse;
  changed: boolean;
  options: ModelOption[];
  onChange: (value: string | boolean) => void;
}) {
  const { name, value, error, current, changed, options, onChange } = props;
  const meta = FIELD_META[name];
  const id = `audio-${name}`;
  const source = current.sources[name];
  const bound = current.bounds[name];
  let control: React.ReactNode;
  switch (meta.kind) {
    case "bool":
      control = <Switch id={id} checked={Boolean(value)} onCheckedChange={(v) => onChange(v)} />;
      break;
    case "int":
      control = (
        <div className="flex items-center gap-2">
          <Input
            id={id}
            inputMode="numeric"
            className="w-40"
            value={String(value)}
            onChange={(e) => onChange(e.target.value)}
            aria-invalid={Boolean(error)}
          />
          {meta.unit && <span className="text-sm text-muted-foreground">{meta.unit}</span>}
          {bound && (
            <span className="text-xs text-muted-foreground">
              {bound.min.toLocaleString()}–{bound.max.toLocaleString()}
            </span>
          )}
        </div>
      );
      break;
    case "select": {
      const choices = name === "speech_voice" ? current.options.voices : current.options.formats;
      control = (
        <Select value={String(value)} onValueChange={(v) => onChange(v)}>
          <SelectTrigger id={id} className="w-56">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {choices.map((c) => (
              <SelectItem key={c} value={c}>
                {c}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      );
      break;
    }
    case "model": {
      const text = String(value);
      const listed = options.some((o) => o.id === text);
      control = (
        <div className="space-y-1">
          <Select value={text === "" ? EMPTY : text} onValueChange={(v) => onChange(v === EMPTY ? "" : v)}>
            <SelectTrigger id={id} className="w-full max-w-xl">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {meta.emptyLabel && <SelectItem value={EMPTY}>{meta.emptyLabel}</SelectItem>}
              {options.map((o) => (
                <SelectItem key={o.id} value={o.id}>
                  {o.id} <span className="text-muted-foreground">{formatPerMinute(o.perMinute)}</span>
                  {name === "speech_model" && o.id.endsWith("-mini") ? " · recommended" : ""}
                </SelectItem>
              ))}
              {text !== "" && !listed && <SelectItem value={text}>{text} (not in the catalog)</SelectItem>}
            </SelectContent>
          </Select>
          {isUnservable(text, options) && (
            <p className="flex items-center gap-1 text-xs text-amber-600">
              <AlertTriangle className="h-3 w-3" />
              Not an active, priced model in the catalog: requests that need it are answered 404.
            </p>
          )}
        </div>
      );
      break;
    }
  }
  return (
    <div className="grid gap-2 md:grid-cols-[16rem_1fr] md:items-start">
      <div className="space-y-1">
        <Label htmlFor={id} className="flex items-center gap-2">
          {meta.label}
          {source === "admin" && (
            <Badge variant="outline" className="text-[10px]">
              Admin override
            </Badge>
          )}
          {changed && (
            <Badge variant="secondary" className="text-[10px]">
              Unsaved
            </Badge>
          )}
        </Label>
        <p className="text-xs text-muted-foreground">{meta.hint}</p>
      </div>
      <div className="space-y-1">
        {control}
        {error && <p className="text-xs text-destructive">{error}</p>}
      </div>
    </div>
  );
}
