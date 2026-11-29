// Model-set pattern helpers for the budget model picker.

/** Model-line and vendor patterns a catalog id belongs to, narrowest first:
 * anthropic/claude-opus-5-5 → anthropic/claude-opus-*, anthropic/claude-*,
 * anthropic/*. A line is a proper prefix of whole name segments that does not
 * end in a version segment, so "claude-opus-5-*" is never offered. */
export function patternsFor(id: string): string[] {
  const slash = id.indexOf("/");
  if (slash <= 0) return [];
  const vendor = id.slice(0, slash);
  const segments = id.slice(slash + 1).split("-");
  const out: string[] = [];
  for (let k = segments.length - 1; k >= 1; k--) {
    if (/^\d/.test(segments[k - 1] ?? "")) continue;
    out.push(`${vendor}/${segments.slice(0, k).join("-")}-*`);
  }
  out.push(`${vendor}/*`);
  return [...new Set(out)];
}

export function patternMatches(pattern: string, id: string): boolean {
  return id.toLowerCase().startsWith(pattern.replace(/\*$/, "").toLowerCase());
}
