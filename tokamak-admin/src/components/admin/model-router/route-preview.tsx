import { useState } from "react";
import { Loader2, Wand2 } from "lucide-react";
import {
  Badge,
  Button,
  Input,
  Label,
  SectionCard,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Textarea,
  toast,
} from "@tokamak/ui";
import {
  modelRouterService,
  type ModelRouterDecision,
  type ModelRouterPreview,
} from "@/services/model-router-service";

const PLATFORM = "__platform__";

const REASON_LABEL: Record<ModelRouterDecision["reason"], string> = {
  classified: "Classified",
  low_confidence_escalated: "Low confidence — escalated one tier",
  classifier_failed: "Classifier unavailable — fallback tier",
  no_request_text: "No human text — fallback tier",
  classifier_skipped: "Not classified (token count) — fallback tier",
  continuation: "Continues a conversation — same model",
  correction_escalated: "Corrects the previous answer — escalated",
};

const REJECTION_LABEL: Record<string, string> = {
  unavailable: "no active provider",
  not_generative: "a classifier, not a generator",
  access_policy: "refused by an access policy",
  context_window: "context window too small",
  other_provider: "conversation held by another provider",
};

interface RoutePreviewProps {
  /** Organizations with their own policy, previewed under it. */
  organizations: Array<{ id: number; name: string }>;
}

// RoutePreview classifies a sample conversation against the saved policy that
// governs an organization (or the platform default) and shows the decision a
// real request would get. Nothing is forwarded to a model.
export function RoutePreview({ organizations }: RoutePreviewProps) {
  const [scope, setScope] = useState<string>(PLATFORM);
  const [earlier, setEarlier] = useState("");
  const [prompt, setPrompt] = useState("");
  const [dialect, setDialect] = useState<"chat" | "messages" | "responses">("chat");
  const [previousModel, setPreviousModel] = useState("");
  const [contextText, setContextText] = useState("");
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<ModelRouterPreview | null>(null);

  const contextParsed = contextText.trim() === "" ? 0 : Number(contextText);
  const contextValid = Number.isInteger(contextParsed) && contextParsed >= 0 && contextParsed <= 10000000;
  const contextTokens = contextValid && contextParsed > 0 ? contextParsed : undefined;

  async function run() {
    if (!prompt.trim() || !contextValid) return;
    setRunning(true);
    try {
      const earlierPrompts = earlier
        .split(/\n{2,}/)
        .map((p) => p.trim())
        .filter((p) => p !== "")
        .slice(-5);
      const res = await modelRouterService.preview({
        prompt,
        earlier_prompts: earlierPrompts.length > 0 ? earlierPrompts : undefined,
        organization_id: scope === PLATFORM ? undefined : Number(scope),
        dialect,
        previous_model: earlierPrompts.length > 0 && previousModel.trim() ? previousModel.trim() : undefined,
        context_tokens: contextTokens,
      });
      setResult(res);
    } catch (err) {
      console.error("Preview failed:", err);
      toast.error(err instanceof Error ? err.message : "Preview failed");
      setResult(null);
    } finally {
      setRunning(false);
    }
  }

  const d = result?.decision;
  const probabilities = d?.probabilities ? Object.entries(d.probabilities).sort(([, a], [, b]) => b - a) : [];

  return (
    <SectionCard
      title="Try a prompt"
      description="Runs the classifier on a sample conversation and shows where tokamak/auto would send it. Nothing is forwarded."
    >
      <div className="grid gap-4 lg:grid-cols-2">
        <div className="space-y-3">
          <div className="space-y-1.5">
            <Label>Policy</Label>
            <Select value={scope} onValueChange={setScope}>
              <SelectTrigger aria-label="Policy to preview">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value={PLATFORM}>Platform default</SelectItem>
                {organizations.map((o) => (
                  <SelectItem key={o.id} value={String(o.id)}>
                    {o.name || `Organization ${o.id}`}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <div className="space-y-1.5">
            <Label>Arrives on</Label>
            <Select value={dialect} onValueChange={(v) => setDialect(v as typeof dialect)}>
              <SelectTrigger aria-label="API the sample arrives on">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="chat">Chat Completions</SelectItem>
                <SelectItem value="messages">Messages (Claude Code)</SelectItem>
                <SelectItem value="responses">Responses (Codex)</SelectItem>
              </SelectContent>
            </Select>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="router-preview-earlier">Earlier prompts (optional, blank line between)</Label>
            <Textarea
              id="router-preview-earlier"
              rows={3}
              value={earlier}
              onChange={(e) => setEarlier(e.target.value)}
              placeholder="We see intermittent double charges under load…"
            />
          </div>
          {earlier.trim() !== "" && (
            <div className="grid gap-3 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="router-preview-previous">Earlier prompts answered by (optional)</Label>
                <Input
                  id="router-preview-previous"
                  value={previousModel}
                  onChange={(e) => setPreviousModel(e.target.value)}
                  placeholder="openai/gpt-5.4-mini"
                  className="font-mono"
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="router-preview-context">Conversation size, tokens (optional)</Label>
                <Input
                  id="router-preview-context"
                  type="number"
                  min="0"
                  step="1000"
                  value={contextText}
                  aria-invalid={!contextValid}
                  onChange={(e) => setContextText(e.target.value)}
                  placeholder="48000"
                />
              </div>
              <p className="text-xs text-muted-foreground sm:col-span-2">
                What a session would remember: with them the preview shows a correction&apos;s escalation and a long
                conversation staying on its model.
              </p>
            </div>
          )}
          <div className="space-y-1.5">
            <Label htmlFor="router-preview-prompt">Prompt</Label>
            <Textarea
              id="router-preview-prompt"
              rows={4}
              value={prompt}
              onChange={(e) => setPrompt(e.target.value)}
              placeholder="yes, do it"
            />
          </div>
          <Button onClick={run} disabled={running || !prompt.trim() || !contextValid}>
            {running ? <Loader2 className="w-4 h-4 mr-2 animate-spin" /> : <Wand2 className="w-4 h-4 mr-2" />}
            Classify
          </Button>
        </div>

        <div className="rounded-md border p-4 text-sm space-y-3" aria-live="polite">
          {!result && <p className="text-muted-foreground">The decision appears here.</p>}
          {result?.error && <p className="text-destructive">{result.error}</p>}
          {d && (
            <>
              <div>
                <div className="text-xs text-muted-foreground">Routed to</div>
                <div className="font-mono text-base font-semibold break-all">{d.model || "—"}</div>
              </div>
              <div className="flex flex-wrap gap-2">
                <Badge>{d.tier || "no tier"}</Badge>
                <Badge variant="secondary">{REASON_LABEL[d.reason] ?? d.reason}</Badge>
                {d.confidence !== undefined && (
                  <Badge variant="outline">confidence {d.confidence.toFixed(2)}</Badge>
                )}
                {d.task && (
                  <Badge variant={d.task_applied ? "default" : "outline"} data-testid="preview-task">
                    {d.task}
                    {d.task_confidence !== undefined && ` · ${d.task_confidence.toFixed(2)}`}
                    {!d.task_applied && " (below the floor)"}
                  </Badge>
                )}
                {d.correction_probability !== undefined && (
                  <Badge variant={d.correction ? "destructive" : "outline"} data-testid="preview-correction">
                    {d.correction ? "corrects the previous answer" : "not a correction"} · {d.correction_probability.toFixed(2)}
                  </Badge>
                )}
                {d.sticky && (
                  <Badge variant="default" data-testid="preview-sticky">
                    kept on its model
                  </Badge>
                )}
              </div>
              {d.previous_model && (
                <p className="text-xs" data-testid="preview-previous">
                  Previous answer from <span className="font-mono">{d.previous_model}</span>
                  {d.previous_tier && ` (${d.previous_tier})`}
                  {d.reason === "correction_escalated" && " — this correction starts a tier above it."}
                  {d.sticky && ` — the conversation stays there for its prompt cache, though the classifier chose ${d.classified_tier}.`}
                </p>
              )}
              {d.picked_by && (
                <p className="text-xs" data-testid="preview-picked-by">
                  {d.picked_by === "strength"
                    ? `Served by the tier's model strong at ${d.task} rather than its first.`
                    : "Served by the model family of the request's API rather than the tier's first."}
                </p>
              )}
              {probabilities.length > 0 && (
                <div className="space-y-1">
                  {probabilities.map(([tier, p]) => (
                    <div key={tier} className="flex items-center gap-2">
                      <span className="w-24 truncate font-mono text-xs">{tier}</span>
                      <div className="h-2 flex-1 rounded bg-muted">
                        <div className="h-2 rounded bg-primary" style={{ width: `${Math.round(p * 100)}%` }} />
                      </div>
                      <span className="w-10 text-right tabular-nums text-xs">{Math.round(p * 100)}%</span>
                    </div>
                  ))}
                </div>
              )}
              <div className="text-xs text-muted-foreground space-y-0.5">
                <div>
                  Classifier {d.classifier_version || d.classifier}
                  {d.classifier_latency_ms !== undefined && ` · ${d.classifier_latency_ms} ms`}
                  {d.classifier_input_tokens !== undefined && ` · ${d.classifier_input_tokens} input tokens`}
                </div>
                <div>
                  {d.policy_scope} policy v{d.policy_version}
                </div>
                {d.baseline_model && d.baseline_model !== d.model && (
                  <div>
                    Strongest-tier alternative <span className="font-mono">{d.baseline_model}</span> (the report's savings baseline)
                  </div>
                )}
                {d.classifier_error && <div className="text-destructive">{d.classifier_error}</div>}
              </div>
              {d.rejected && d.rejected.length > 0 && (
                <div>
                  <div className="text-xs font-medium mb-1">Passed over</div>
                  <ul className="text-xs space-y-0.5">
                    {d.rejected.map((r) => (
                      <li key={`${r.tier}/${r.model}`}>
                        <span className="font-mono">{r.model}</span> ({r.tier}) — {REJECTION_LABEL[r.reason] ?? r.reason}
                      </li>
                    ))}
                  </ul>
                </div>
              )}
            </>
          )}
        </div>
      </div>
    </SectionCard>
  );
}
