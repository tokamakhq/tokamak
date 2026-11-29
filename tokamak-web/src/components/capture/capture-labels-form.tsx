import { useState } from "react";
import { Button, Input, Label, Textarea, ToggleGroup, ToggleGroupItem, toast } from "@tokamak/ui";
import { Panel } from "@tokamak/analytics";

import { captureService, type LabelSource, type SessionRow } from "@/services/capture-service";
import { errorMessage } from "./capture-access";
import { TagInput } from "./capture-ui";

// Post-hoc labels for one captured session: free labels, resolved yes/no/
// unknown, a 0..1 reward, where the verdict came from and a note. Labels never
// delete a session; exports filter on them with flags.

const SOURCES: { value: LabelSource; label: string }[] = [
  { value: "tests", label: "tests" },
  { value: "user", label: "user" },
  { value: "llm_judge", label: "llm_judge" },
  { value: "heuristic", label: "heuristic" },
];

type Resolved = "yes" | "no" | "unknown";

const toResolved = (v: boolean | null): Resolved => (v === true ? "yes" : v === false ? "no" : "unknown");

/** "0.9" → 0.9; "" → null; anything outside 0..1 → undefined (invalid). */
function parseReward(raw: string): number | null | undefined {
  if (raw.trim() === "") return null;
  const n = Number(raw);
  return Number.isFinite(n) && n >= 0 && n <= 1 ? n : undefined;
}

export function LabelsForm({ session, onSaved }: { session: SessionRow; onSaved: (next: SessionRow) => void }) {
  const [labels, setLabels] = useState(session.labels ?? []);
  const [resolved, setResolved] = useState<Resolved>(toResolved(session.resolved));
  const [reward, setReward] = useState(session.reward == null ? "" : String(session.reward));
  const [source, setSource] = useState<LabelSource>(session.label_source ?? "user");
  const [note, setNote] = useState(session.note ?? "");
  const [busy, setBusy] = useState(false);
  const rewardValue = parseReward(reward);

  const save = async () => {
    if (rewardValue === undefined) return;
    setBusy(true);
    try {
      const next = await captureService.saveLabels(session.session_key, {
        labels,
        resolved: resolved === "yes" ? true : resolved === "no" ? false : null,
        reward: rewardValue,
        label_source: source,
        note: note.trim(),
      });
      toast.success("Labels saved");
      onSaved(next ?? session);
    } catch (err) {
      toast.error(errorMessage(err, "The labels could not be saved."));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Panel title="Add labels" bodyClassName="space-y-4">
      <div className="space-y-1.5">
        <Label>Labels</Label>
        <TagInput value={labels} onChange={setLabels} ariaLabel="Session labels" placeholder="outcome:success…" />
      </div>
      <div className="space-y-1.5">
        <Label>Resolved</Label>
        <ToggleGroup type="single" variant="segmented" size="sm" value={resolved} onValueChange={(v) => v && setResolved(v as Resolved)} aria-label="Resolved">
          <ToggleGroupItem value="yes">Yes</ToggleGroupItem>
          <ToggleGroupItem value="no">No</ToggleGroupItem>
          <ToggleGroupItem value="unknown">Unknown</ToggleGroupItem>
        </ToggleGroup>
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="capture-reward">Reward (0–1)</Label>
        <Input id="capture-reward" inputMode="decimal" value={reward} onChange={(e) => setReward(e.target.value)} placeholder="—" className="w-28" aria-invalid={rewardValue === undefined} />
        {rewardValue === undefined ? <p className="text-xs text-destructive">A number from 0 to 1, or empty.</p> : null}
      </div>
      <div className="space-y-1.5">
        <Label>Source</Label>
        <ToggleGroup type="single" variant="segmented" size="sm" value={source} onValueChange={(v) => v && setSource(v as LabelSource)} aria-label="Label source">
          {SOURCES.map((s) => <ToggleGroupItem key={s.value} value={s.value}>{s.label}</ToggleGroupItem>)}
        </ToggleGroup>
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="capture-note">Note</Label>
        <Textarea id="capture-note" value={note} onChange={(e) => setNote(e.target.value)} rows={2} />
      </div>
      <p className="text-xs text-muted-foreground">Labels are post-hoc and never delete a session; exports filter on them with flags.</p>
      <Button onClick={() => void save()} disabled={busy || rewardValue === undefined}>{busy ? "Saving…" : "Save labels"}</Button>
    </Panel>
  );
}
