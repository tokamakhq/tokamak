import { useState } from "react";
import { Play } from "lucide-react";
import {
  Button,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  Textarea,
  ToggleGroup,
  ToggleGroupItem,
} from "@tokamak/ui";
import { EmptyState, ErrorBanner, Panel } from "@tokamak/analytics";

import { errorMessage } from "@/components/capture/capture-access";
import { guardrailService, type GuardrailPolicySummary, type GuardrailTestFormat, type GuardrailTestResult } from "@/services/guardrail-service";
import { ACTIONS, ACTION_PAST, DECISION_LABEL, FORMAT_LABEL, countByAction, prettyJson, sampleInput } from "./guardrail-model";
import { ActionBadge, Callout } from "./guardrail-ui";

// Guardrails → Test: paste text or a full request body and see what a saved
// policy would do. Nothing is sent to a provider, recorded or charged
// (POST …/guardrails/test has no side effect).

const FORMATS: GuardrailTestFormat[] = ["text", "chat", "messages", "responses"];

export function TestTab({ orgId, policies, initialPolicy }: { orgId: number; policies: GuardrailPolicySummary[]; initialPolicy?: string }) {
  const fallback = policies.find((p) => p.is_default) ?? policies[0];
  const [policyId, setPolicyId] = useState<string | undefined>(policies.some((p) => p.id === initialPolicy) ? initialPolicy : fallback?.id);
  const [format, setFormat] = useState<GuardrailTestFormat>("text");
  const [input, setInput] = useState(sampleInput("text"));
  const [touched, setTouched] = useState(false);
  const [running, setRunning] = useState(false);
  const [answer, setAnswer] = useState<{ orgId: number; result: GuardrailTestResult } | null>(null);
  const [error, setError] = useState<string | null>(null);
  // An answer for another organization (a switch mid-run) is never shown.
  const result = answer && answer.orgId === orgId ? answer.result : null;

  if (!policies.length) return <EmptyState title="Nothing to test yet" description="Create a guardrail under Policies, then come back to try it on sample text." />;

  const changeFormat = (next: GuardrailTestFormat) => {
    setFormat(next);
    // Swap the sample with the format until the input was edited by hand.
    if (!touched) setInput(sampleInput(next));
  };
  const run = async () => {
    if (!policyId) return;
    setRunning(true);
    setError(null);
    try {
      const res = await guardrailService.test({ policy_id: policyId, format, input });
      setAnswer({ orgId, result: res });
    } catch (err) {
      setError(errorMessage(err, "The test could not run."));
    } finally {
      setRunning(false);
    }
  };
  const selected = policies.find((p) => p.id === policyId);

  return (
    <>
      <div className="flex flex-wrap items-center gap-3">
        <span className="text-sm font-medium">Policy</span>
        <Select value={policyId} onValueChange={setPolicyId}>
          <SelectTrigger className="w-60 font-mono" aria-label="Policy"><SelectValue placeholder="Choose a policy" /></SelectTrigger>
          <SelectContent>
            {policies.map((p) => (
              <SelectItem key={p.id} value={p.id} className="font-mono">{p.name} · v{p.version}{p.enabled ? "" : " (disabled)"}</SelectItem>
            ))}
          </SelectContent>
        </Select>
        <span className="text-sm font-medium">Format</span>
        <ToggleGroup type="single" variant="segmented" size="sm" value={format} onValueChange={(v) => v && changeFormat(v as GuardrailTestFormat)} aria-label="Format">
          {FORMATS.map((f) => <ToggleGroupItem key={f} value={f}>{FORMAT_LABEL[f]}</ToggleGroupItem>)}
        </ToggleGroup>
        <Button className="ml-auto" size="sm" disabled={running || !policyId || !input.trim()} onClick={() => void run()} data-testid="guardrail-run-test">
          <Play aria-hidden /> {running ? "Running…" : "Run test"}
        </Button>
      </div>
      <p className="text-xs text-muted-foreground">Nothing is sent to a provider, recorded or charged. The test uses the saved version of the policy{selected && !selected.enabled ? ", even though it is disabled" : ""}.</p>

      <div className="grid gap-4 xl:grid-cols-2">
        <div className="space-y-2">
          <div className="flex items-center justify-between gap-3">
            <label htmlFor="guardrail-test-input" className="text-sm font-semibold">Input</label>
            <span className="text-xs text-muted-foreground tabular-nums">{(new Blob([input]).size / 1024).toFixed(1)} KB</span>
          </div>
          <Textarea
            id="guardrail-test-input"
            rows={18}
            value={input}
            onChange={(e) => {
              setInput(e.target.value);
              setTouched(true);
            }}
            className="font-mono text-xs leading-relaxed"
            spellCheck={false}
          />
          <Callout tone="muted" title="Not detected">Personal names without a label are not detected by the built-in rules.</Callout>
        </div>
        <div className="space-y-4">
          {error ? <ErrorBanner message={error} /> : null}
          {result ? <Decision result={result} /> : <p className="rounded-lg border border-dashed border-border p-6 text-center text-sm text-muted-foreground">Run the test to see the decision, each match and what the provider would receive.</p>}
        </div>
      </div>
    </>
  );
}

function Decision({ result }: { result: GuardrailTestResult }) {
  const counts = countByAction(result.matches);
  return (
    <>
      <Panel
        title={DECISION_LABEL[result.action]}
        description={`${result.matches.length} ${result.matches.length === 1 ? "match" : "matches"} · ${result.elapsed_us.toLocaleString("en-US")} µs${result.truncated ? " · input over the scan budget, partly scanned" : ""}`}
        actions={
          <span className="flex flex-wrap gap-1.5">
            {ACTIONS.filter((a) => counts[a]).map((a) => <ActionBadge key={a} action={a}>{counts[a]} {ACTION_PAST[a]}</ActionBadge>)}
          </span>
        }
        bodyClassName="p-0"
      >
        {result.matches.length ? (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Rule · entity</TableHead>
                <TableHead>Where</TableHead>
                <TableHead className="text-right">Score</TableHead>
                <TableHead>Action</TableHead>
                <TableHead>Value</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {result.matches.map((m, i) => (
                <TableRow key={`${m.rule_id}:${m.path}:${m.start}:${i}`}>
                  <TableCell className="whitespace-normal text-sm">{m.rule_id}{m.entity ? ` · ${m.entity}` : ""}</TableCell>
                  <TableCell className="max-w-48 truncate font-mono text-xs" title={m.path}>{m.path || "—"}</TableCell>
                  <TableCell className="text-right tabular-nums">{m.score.toFixed(2)}</TableCell>
                  <TableCell><ActionBadge action={m.action} /></TableCell>
                  <TableCell className="max-w-56 whitespace-normal break-all font-mono text-xs">
                    {m.value}
                    {m.replacement ? <span className="text-muted-foreground"> → {m.replacement}</span> : null}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        ) : (
          <p className="px-4 py-6 text-center text-sm text-muted-foreground">No rule matched. The request would be forwarded unchanged.</p>
        )}
      </Panel>
      {result.refusal ? (
        <section className="space-y-2">
          <h3 className="text-sm font-semibold">What the caller would receive</h3>
          <pre className="max-h-72 overflow-auto rounded-lg border border-destructive/30 bg-destructive/5 p-4 font-mono text-xs leading-relaxed">{prettyJson(result.refusal)}</pre>
          <p className="text-xs text-muted-foreground">The request is refused before a provider sees it, and it is not charged.</p>
        </section>
      ) : (
        <section className="space-y-2">
          <h3 className="text-sm font-semibold">What the provider would receive</h3>
          <pre className="max-h-96 overflow-auto whitespace-pre-wrap break-all rounded-lg border border-border bg-muted/50 p-4 font-mono text-xs leading-relaxed">{result.output}</pre>
          {result.matches.some((m) => m.action === "cloak") ? (
            <p className="text-xs text-muted-foreground">The same value gets the same stand-in every time, so the model sees one person and prompt caching keeps working.</p>
          ) : null}
        </section>
      )}
    </>
  );
}
