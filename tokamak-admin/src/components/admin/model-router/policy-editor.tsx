import { useState } from "react";
import { ArrowDown, ArrowUp, Loader2, Plus, Trash2 } from "lucide-react";
import {
  Button,
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Switch,
  Textarea,
} from "@tokamak/ui";
import type { ModelRouterPolicyInput, ModelRouterTask, ModelRouterTier } from "@/services/model-router-service";
import { parseBounded, parseModels, pruneStrengths, renameTask, strengthHint, toggleStrength } from "./policy-fields";

const STRONGEST = "__strongest__";

interface PolicyEditorProps {
  open: boolean;
  title: string;
  description: string;
  initial: ModelRouterPolicyInput;
  /** Catalog ids offered for tier candidates (typing any id is also allowed). */
  modelOptions: string[];
  /** Catalog ids of `jev` models offered as classifiers. */
  classifierOptions: string[];
  /** The evaluated kinds of work, offered when routing by kind is switched on. */
  defaultTasks: ModelRouterTask[];
  onCancel: () => void;
  onSave: (policy: ModelRouterPolicyInput) => Promise<void>;
}

// PolicyEditor edits one routing policy: the classifier and its bar, and the
// ordered tiers — each a description the classifier judges the request
// against and the candidate models that serve it. The backend re-validates
// everything (catalog membership included) on save.
export function PolicyEditor({
  open,
  title,
  description,
  initial,
  modelOptions,
  classifierOptions,
  defaultTasks,
  onCancel,
  onSave,
}: PolicyEditorProps) {
  // The parent mounts the editor per edit (keyed), so the draft starts from
  // `initial` without an effect copying it in.
  const [draft, setDraft] = useState<ModelRouterPolicyInput>(initial);
  const [modelText, setModelText] = useState<string[]>(initial.tiers.map((t) => t.models.join(", ")));
  // The numeric fields keep their text so a cleared field stays empty (and
  // blocks Save) instead of becoming 0.
  const [confidenceText, setConfidenceText] = useState(String(initial.min_confidence ?? 0.5));
  const [timeoutText, setTimeoutText] = useState(String(initial.classifier_timeout_ms ?? 1500));
  const [taskFloorText, setTaskFloorText] = useState(String(initial.task_min_confidence ?? 0.5));
  const [stickyOn, setStickyOn] = useState((initial.sticky_min_context_tokens ?? 0) > 0);
  const [stickyText, setStickyText] = useState(String(initial.sticky_min_context_tokens || 20000));
  const [saving, setSaving] = useState(false);

  const minConfidence = parseBounded(confidenceText, 0, 1);
  const classifierTimeout = parseBounded(timeoutText, 100, 10000);
  const taskFloor = parseBounded(taskFloorText, 0, 1);
  const stickyParsed = parseBounded(stickyText, 1000, 2000000);
  const stickyTokens = stickyOn ? (stickyParsed === undefined ? undefined : Math.round(stickyParsed)) : 0;
  const tasks = draft.tasks ?? [];
  const tasksOn = tasks.length > 0;
  const taskNames = tasks.map((t) => t.name.trim().toLowerCase());
  const tasksValid =
    !tasksOn ||
    (tasks.length >= 2 &&
      tasks.length <= 12 &&
      taskFloor !== undefined &&
      new Set(taskNames).size === taskNames.length &&
      tasks.every((t) => /^[a-z0-9][a-z0-9_-]{0,31}$/.test(t.name.trim().toLowerCase()) && t.description.trim() !== ""));

  const tiers: ModelRouterTier[] = draft.tiers.map((t, i) => {
    const models = parseModels(modelText[i] ?? "");
    return { ...t, models, strengths: tasksOn ? pruneStrengths(t.strengths, models, taskNames) : undefined };
  });
  const namesValid = tiers.every((t) => /^[a-z0-9][a-z0-9_-]{0,31}$/.test(t.name.trim().toLowerCase()));
  const valid =
    draft.classifier_model.trim() !== "" &&
    minConfidence !== undefined &&
    classifierTimeout !== undefined &&
    stickyTokens !== undefined &&
    tasksValid &&
    tiers.length >= 2 &&
    tiers.length <= 6 &&
    namesValid &&
    tiers.every((t) => t.description.trim() !== "" && t.models.length > 0);

  function updateTier(index: number, patch: Partial<ModelRouterTier>) {
    setDraft((d) => {
      const previous = d.tiers[index]?.name;
      // A renamed fallback tier stays the fallback under its new name;
      // otherwise the save names a tier that no longer exists.
      const renamedFallback = patch.name !== undefined && previous !== undefined && d.fallback_tier === previous;
      return {
        ...d,
        tiers: d.tiers.map((t, i) => (i === index ? { ...t, ...patch } : t)),
        fallback_tier: renamedFallback ? patch.name : d.fallback_tier,
      };
    });
  }

  function setTasksOn(on: boolean) {
    setDraft((d) => ({ ...d, tasks: on ? defaultTasks.map((t) => ({ ...t })) : [] }));
  }

  function updateTask(index: number, patch: Partial<ModelRouterTask>) {
    setDraft((d) => {
      const previous = d.tasks?.[index]?.name ?? "";
      const next = (d.tasks ?? []).map((t, i) => (i === index ? { ...t, ...patch } : t));
      // A renamed kind stays marked on the models that had it.
      const renamed = patch.name !== undefined ? patch.name.trim().toLowerCase() : previous;
      return { ...d, tasks: next, tiers: d.tiers.map((t) => ({ ...t, strengths: renameTask(t.strengths, previous, renamed) })) };
    });
  }

  function removeTask(index: number) {
    setDraft((d) => ({ ...d, tasks: (d.tasks ?? []).filter((_, i) => i !== index) }));
  }

  function addTask() {
    setDraft((d) => ({ ...d, tasks: [...(d.tasks ?? []), { name: "", description: "" }] }));
  }

  function toggleTierStrength(tierIndex: number, model: string, task: string) {
    setDraft((d) => ({
      ...d,
      tiers: d.tiers.map((t, i) => (i === tierIndex ? { ...t, strengths: toggleStrength(t.strengths, model, task) } : t)),
    }));
  }

  function moveTier(index: number, delta: number) {
    const target = index + delta;
    if (target < 0 || target >= draft.tiers.length) return;
    const swap = <T,>(list: T[]): T[] => {
      const next = [...list];
      [next[index], next[target]] = [next[target], next[index]];
      return next;
    };
    setDraft((d) => ({ ...d, tiers: swap(d.tiers) }));
    setModelText((m) => swap(m));
  }

  function addTier() {
    setDraft((d) => ({ ...d, tiers: [...d.tiers, { name: "", description: "", models: [] }] }));
    setModelText((m) => [...m, ""]);
  }

  function removeTier(index: number) {
    setDraft((d) => ({
      ...d,
      tiers: d.tiers.filter((_, i) => i !== index),
      fallback_tier: d.fallback_tier === d.tiers[index]?.name ? "" : d.fallback_tier,
    }));
    setModelText((m) => m.filter((_, i) => i !== index));
  }

  async function handleSave() {
    if (!valid) return;
    setSaving(true);
    try {
      await onSave({
        ...draft,
        tiers,
        min_confidence: minConfidence,
        classifier_timeout_ms: classifierTimeout,
        tasks: tasksOn ? tasks.map((t) => ({ name: t.name.trim().toLowerCase(), description: t.description.trim() })) : [],
        task_min_confidence: taskFloor ?? 0.5,
        sticky_min_context_tokens: stickyTokens ?? 0,
      });
    } finally {
      setSaving(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={(next) => !next && onCancel()}>
      <DialogContent className="max-w-3xl max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>{description}</DialogDescription>
        </DialogHeader>

        <datalist id="router-model-options">
          {modelOptions.map((m) => (
            <option key={m} value={m} />
          ))}
        </datalist>
        <datalist id="router-classifier-options">
          {classifierOptions.map((m) => (
            <option key={m} value={m} />
          ))}
        </datalist>

        <div className="flex items-center justify-between rounded-md border p-3">
          <div>
            <Label htmlFor="router-enabled" className="font-medium">
              Serve tokamak/auto
            </Label>
            <p className="text-xs text-muted-foreground">
              Off: requests naming tokamak/auto get the same 404 as any unknown model, and it is not listed.
            </p>
          </div>
          <Switch
            id="router-enabled"
            checked={draft.enabled}
            onCheckedChange={(enabled) => setDraft((d) => ({ ...d, enabled }))}
          />
        </div>

        <div className="grid gap-4 sm:grid-cols-2">
          <div className="space-y-1.5 sm:col-span-2">
            <Label htmlFor="router-classifier">Classifier (Jev System One model)</Label>
            <Input
              id="router-classifier"
              list="router-classifier-options"
              value={draft.classifier_model}
              onChange={(e) => setDraft((d) => ({ ...d, classifier_model: e.target.value }))}
              placeholder="jev/jev-latest"
            />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="router-confidence">Confidence floor</Label>
            <Input
              id="router-confidence"
              type="number"
              min="0"
              max="1"
              step="0.05"
              value={confidenceText}
              aria-invalid={minConfidence === undefined}
              onChange={(e) => setConfidenceText(e.target.value)}
            />
            <p className="text-xs text-muted-foreground">
              {minConfidence === undefined ? "Enter a value from 0 to 1." : "Below it the next stronger tier serves."}
            </p>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="router-timeout">Classifier timeout (ms)</Label>
            <Input
              id="router-timeout"
              type="number"
              min="100"
              max="10000"
              step="100"
              value={timeoutText}
              aria-invalid={classifierTimeout === undefined}
              onChange={(e) => setTimeoutText(e.target.value)}
            />
            <p className="text-xs text-muted-foreground">
              {classifierTimeout === undefined ? "Enter 100 to 10000 ms." : "Past it the fallback tier serves."}
            </p>
          </div>
          <div className="space-y-1.5 sm:col-span-2">
            <Label>Fallback tier (classifier unavailable or no human text)</Label>
            <Select
              value={draft.fallback_tier ? draft.fallback_tier : STRONGEST}
              onValueChange={(value) => setDraft((d) => ({ ...d, fallback_tier: value === STRONGEST ? "" : value }))}
            >
              <SelectTrigger aria-label="Fallback tier">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value={STRONGEST}>The strongest tier</SelectItem>
                {tiers
                  .filter((t) => t.name.trim() !== "")
                  .map((t) => (
                    <SelectItem key={t.name} value={t.name}>
                      {t.name}
                    </SelectItem>
                  ))}
              </SelectContent>
            </Select>
          </div>
          <div className="flex items-center justify-between rounded-md border p-3 sm:col-span-2">
            <div>
              <Label htmlFor="router-native-api" className="font-medium">
                Prefer the request&apos;s own API family
              </Label>
              <p className="text-xs text-muted-foreground">
                Within a tier, Claude Code (Messages API) tries anthropic/* models first and Responses API clients
                openai/*; Chat Completions keeps the listed order. A kind-of-work strength outranks it.
              </p>
            </div>
            <Switch
              id="router-native-api"
              checked={draft.prefer_native_api ?? false}
              onCheckedChange={(prefer_native_api) => setDraft((d) => ({ ...d, prefer_native_api }))}
            />
          </div>
        </div>

        <div className="space-y-3 rounded-md border p-3" data-testid="router-follow-ups">
          <div>
            <p className="text-sm font-medium">Follow-up turns</p>
            <p className="text-xs text-muted-foreground">
              With either switch on, the classifier also judges on each follow-up whether it corrects the previous answer
              (same call), and the report counts corrections. The router remembers each session&apos;s previous route.
            </p>
          </div>
          <div className="flex items-center justify-between gap-3">
            <div>
              <Label htmlFor="router-escalate-correction" className="font-medium">
                Escalate when a follow-up says the answer was wrong
              </Label>
              <p className="text-xs text-muted-foreground">
                &ldquo;That didn&apos;t work&rdquo;, &ldquo;try again&rdquo;: start one tier above the tier that gave the
                answer. Off: a correction does not change the tier.
              </p>
            </div>
            <Switch
              id="router-escalate-correction"
              checked={draft.escalate_on_correction ?? false}
              onCheckedChange={(escalate_on_correction) => setDraft((d) => ({ ...d, escalate_on_correction }))}
            />
          </div>
          <div className="flex items-center justify-between gap-3">
            <div>
              <Label htmlFor="router-sticky" className="font-medium">
                Keep long conversations on their model
              </Label>
              <p className="text-xs text-muted-foreground">
                From this size on, a turn stays on the previous turn&apos;s model instead of moving to the same or a
                cheaper tier, so it keeps that model&apos;s prompt cache. A stronger tier still wins.
              </p>
            </div>
            <Switch id="router-sticky" checked={stickyOn} onCheckedChange={setStickyOn} />
          </div>
          {stickyOn && (
            <div className="space-y-1.5 sm:w-64">
              <Label htmlFor="router-sticky-tokens">From (estimated input tokens)</Label>
              <Input
                id="router-sticky-tokens"
                type="number"
                min="1000"
                max="2000000"
                step="1000"
                value={stickyText}
                aria-invalid={stickyTokens === undefined}
                onChange={(e) => setStickyText(e.target.value)}
              />
              <p className="text-xs text-muted-foreground">
                {stickyTokens === undefined ? "Enter 1000 to 2000000 tokens." : "Around 20000 is where a lost cache outweighs a cheaper model."}
              </p>
            </div>
          )}
        </div>

        <div className="space-y-3 rounded-md border p-3" data-testid="router-tasks">
          <div className="flex items-center justify-between gap-3">
            <div>
              <Label htmlFor="router-tasks-on" className="font-medium">
                Route by kind of work
              </Label>
              <p className="text-xs text-muted-foreground">
                The classifier also names the kind of work (same call). In each tier, models marked strong at it go
                first.
              </p>
            </div>
            <Switch id="router-tasks-on" checked={tasksOn} onCheckedChange={setTasksOn} />
          </div>
          {tasksOn && (
            <>
              <div className="flex items-end gap-3">
                <div className="space-y-1.5">
                  <Label htmlFor="router-task-floor">Kind-of-work confidence floor</Label>
                  <Input
                    id="router-task-floor"
                    type="number"
                    min="0"
                    max="1"
                    step="0.05"
                    className="w-32"
                    value={taskFloorText}
                    aria-invalid={taskFloor === undefined}
                    onChange={(e) => setTaskFloorText(e.target.value)}
                  />
                </div>
                <p className="pb-2 text-xs text-muted-foreground">Below it the tier&apos;s own order serves.</p>
              </div>
              <div className="space-y-2">
                {tasks.map((task, i) => (
                  <div key={i} className="flex items-center gap-2">
                    <Input
                      aria-label={`Kind ${i + 1} name`}
                      className="h-8 w-32 font-mono text-sm"
                      value={task.name}
                      placeholder="name"
                      onChange={(e) => updateTask(i, { name: e.target.value })}
                    />
                    <Input
                      aria-label={`Kind ${i + 1} description`}
                      className="h-8 flex-1 text-sm"
                      value={task.description}
                      placeholder="What requests of this kind ask for"
                      onChange={(e) => updateTask(i, { description: e.target.value })}
                    />
                    <Button variant="ghost" size="icon" aria-label={`Remove kind ${i + 1}`} onClick={() => removeTask(i)} disabled={tasks.length <= 2}>
                      <Trash2 className="w-4 h-4" />
                    </Button>
                  </div>
                ))}
                <Button variant="outline" size="sm" onClick={addTask} disabled={tasks.length >= 12}>
                  <Plus className="w-4 h-4 mr-1" />
                  Kind
                </Button>
              </div>
            </>
          )}
        </div>

        <div className="space-y-3">
          <div className="flex items-center justify-between">
            <div>
              <h4 className="text-sm font-semibold">Tiers, cheapest first</h4>
              <p className="text-xs text-muted-foreground">
                The classifier reads each description; the first available model of the chosen tier serves.
              </p>
            </div>
            <Button variant="outline" size="sm" onClick={addTier} disabled={draft.tiers.length >= 6}>
              <Plus className="w-4 h-4 mr-1" />
              Tier
            </Button>
          </div>
          {draft.tiers.map((tier, i) => (
            <div key={i} className="rounded-md border p-3 space-y-2">
              <div className="flex items-center gap-2">
                <Input
                  aria-label={`Tier ${i + 1} name`}
                  className="h-8 max-w-[12rem] font-mono text-sm"
                  value={tier.name}
                  placeholder="name"
                  onChange={(e) => updateTier(i, { name: e.target.value })}
                />
                <span className="text-xs text-muted-foreground">tier {i + 1}</span>
                <div className="ml-auto flex gap-1">
                  <Button variant="ghost" size="icon" aria-label="Move up" onClick={() => moveTier(i, -1)} disabled={i === 0}>
                    <ArrowUp className="w-4 h-4" />
                  </Button>
                  <Button
                    variant="ghost"
                    size="icon"
                    aria-label="Move down"
                    onClick={() => moveTier(i, 1)}
                    disabled={i === draft.tiers.length - 1}
                  >
                    <ArrowDown className="w-4 h-4" />
                  </Button>
                  <Button
                    variant="ghost"
                    size="icon"
                    aria-label="Remove tier"
                    onClick={() => removeTier(i)}
                    disabled={draft.tiers.length <= 2}
                  >
                    <Trash2 className="w-4 h-4" />
                  </Button>
                </div>
              </div>
              <Textarea
                aria-label={`Tier ${i + 1} description`}
                rows={2}
                value={tier.description}
                placeholder="When is this tier enough?"
                onChange={(e) => updateTier(i, { description: e.target.value })}
              />
              <Input
                aria-label={`Tier ${i + 1} models`}
                list="router-model-options"
                className="font-mono text-sm"
                value={modelText[i] ?? ""}
                placeholder="vendor/model, vendor/other-model"
                onChange={(e) => setModelText((m) => m.map((v, j) => (j === i ? e.target.value : v)))}
              />
              {tasksOn && tiers[i].models.length === 1 && (
                <p className="pt-1 text-xs text-muted-foreground">Add a second model to mark strengths: with one candidate there is nothing to choose between.</p>
              )}
              {tasksOn && tiers[i].models.length > 1 && (
                <div className="space-y-1.5 pt-1" data-testid={`tier-${i}-strengths`}>
                  <p className="text-xs text-muted-foreground">Strong at — tried first within this tier for:</p>
                  {tiers[i].models.map((model) => (
                    <div key={model} className="flex flex-wrap items-center gap-1.5">
                      <span className="mr-1 w-56 truncate font-mono text-xs" title={model}>
                        {model}
                      </span>
                      {taskNames
                        .filter((name) => name !== "")
                        .map((name) => {
                          const on = tier.strengths?.[model]?.includes(name) ?? false;
                          return (
                            <button
                              key={name}
                              type="button"
                              aria-pressed={on}
                              onClick={() => toggleTierStrength(i, model, name)}
                              className={
                                on
                                  ? "rounded-full border border-primary bg-primary px-2 py-0.5 text-[11px] text-primary-foreground"
                                  : "rounded-full border border-border px-2 py-0.5 text-[11px] text-muted-foreground hover:bg-muted"
                              }
                            >
                              {name}
                            </button>
                          );
                        })}
                    </div>
                  ))}
                  {strengthHint(tiers[i].models, tiers[i].strengths, draft.prefer_native_api ?? false) && (
                    <p className="text-xs text-amber-600 dark:text-amber-400">
                      {strengthHint(tiers[i].models, tiers[i].strengths, draft.prefer_native_api ?? false)}
                    </p>
                  )}
                </div>
              )}
            </div>
          ))}
        </div>

        <DialogFooter>
          <DialogClose asChild>
            <Button variant="outline" disabled={saving}>
              Cancel
            </Button>
          </DialogClose>
          <Button onClick={handleSave} disabled={!valid || saving}>
            {saving && <Loader2 className="w-4 h-4 mr-2 animate-spin" />}
            Save
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
