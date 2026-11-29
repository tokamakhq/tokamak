// Field parsing for the routing-policy editor, kept apart from the dialog so
// it can be tested without a DOM.

/** parseModels splits a comma- or whitespace-separated list of catalog ids. */
export function parseModels(text: string): string[] {
  return text
    .split(/[\s,]+/)
    .map((m) => m.trim())
    .filter((m) => m !== "");
}

/**
 * parseBounded reads a numeric field. An empty, non-numeric or out-of-range
 * value is undefined — never 0, which `Number("")` would give and which the
 * backend accepts as a real confidence floor that switches escalation off.
 */
export function parseBounded(text: string, min: number, max: number): number | undefined {
  if (text.trim() === "") return undefined;
  const value = Number(text);
  if (!Number.isFinite(value) || value < min || value > max) return undefined;
  return value;
}

/**
 * pruneStrengths keeps only strengths of models still in the tier and kinds
 * of work the policy still names, and drops empty lists — the save then
 * never carries one the backend would refuse.
 */
export function pruneStrengths(
  strengths: Record<string, string[]> | undefined,
  models: string[],
  tasks: string[],
): Record<string, string[]> | undefined {
  if (!strengths) return undefined;
  const inTier = new Set(models);
  const named = new Set(tasks);
  const out: Record<string, string[]> = {};
  for (const [model, kinds] of Object.entries(strengths)) {
    if (!inTier.has(model)) continue;
    const kept = [...new Set(kinds.filter((k) => named.has(k)))];
    if (kept.length > 0) out[model] = kept;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

/** renameTask carries a renamed kind of work through a tier's strengths. */
export function renameTask(
  strengths: Record<string, string[]> | undefined,
  from: string,
  to: string,
): Record<string, string[]> | undefined {
  if (!strengths || from === to) return strengths;
  return Object.fromEntries(Object.entries(strengths).map(([m, kinds]) => [m, kinds.map((k) => (k === from ? to : k))]));
}

/** toggleStrength adds or removes one kind of work for one model. */
export function toggleStrength(
  strengths: Record<string, string[]> | undefined,
  model: string,
  task: string,
): Record<string, string[]> {
  const next = { ...(strengths ?? {}) };
  const kinds = next[model] ?? [];
  next[model] = kinds.includes(task) ? kinds.filter((k) => k !== task) : [...kinds, task];
  if (next[model].length === 0) delete next[model];
  return next;
}

/**
 * strengthHint names a tier whose strengths cannot change which model serves
 * — the "dead cell" of a routing matrix: one candidate only, or strengths on
 * the first model alone while no API preference could move another ahead.
 */
export function strengthHint(models: string[], strengths: Record<string, string[]> | undefined, preferNativeAPI: boolean): string | null {
  const marked = Object.keys(strengths ?? {}).filter((m) => (strengths?.[m] ?? []).length > 0 && models.includes(m));
  if (marked.length === 0) return null;
  if (models.length < 2) return "One candidate: its strengths change nothing.";
  if (!preferNativeAPI && marked.length === 1 && marked[0] === models[0]) {
    return "Only the first model has strengths, and it goes first anyway: they change nothing.";
  }
  return null;
}
