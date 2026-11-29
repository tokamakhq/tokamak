import { useEffect, useState } from "react";
import type { UsageLimitScopedService } from "@/services/usage-limits-service";
import { parseOptionalInteger } from "./shared";

// Resolves the merged (min-wins) limits that already apply to a prospective
// policy target. This is what makes the hierarchy visible while editing.

export function useEffectiveLimits(
  service: UsageLimitScopedService,
  scopeKind: UsageLimitScopeKind,
  scopeId: string,
  excludePolicyId?: number,
): {
  result: EffectiveLimitsResult | null;
  isLoading: boolean;
  error: boolean;
} {
  const [result, setResult] = useState<EffectiveLimitsResult | null>(null);
  const [error, setError] = useState(false);
  const [isLoading, setIsLoading] = useState(false);
  const numericScopeId =
    scopeKind === "platform" ? undefined : parseOptionalInteger(scopeId);

  useEffect(() => {
    let cancelled = false;

    async function loadEffective() {
      if (scopeKind !== "platform" && !numericScopeId) {
        setResult(null);
        return;
      }
      setIsLoading(true);
      setResult(null);
      setError(false);
      try {
        const data = await service.getEffective(
          scopeKind,
          numericScopeId,
          excludePolicyId,
        );
        if (!cancelled) setResult(data);
      } catch {
        if (!cancelled) {
          setResult(null);
          setError(true);
        }
      } finally {
        if (!cancelled) setIsLoading(false);
      }
    }

    loadEffective();
    return () => {
      cancelled = true;
    };
  }, [service, scopeKind, numericScopeId, excludePolicyId]);

  return { result, isLoading, error };
}

/** Picks the effective group that best matches the form's traffic filters:
 * exact filter match first, then the unfiltered group, then the first. */
export function matchEffectiveGroup(
  result: EffectiveLimitsResult | null,
  provider: string,
  model: string,
  source: string,
): EffectiveLimitGroup | null {
  if (!result?.groups.length) return null;
  const norm = (v: string | null | undefined) => (v ?? "").trim().toLowerCase();
  const formProvider = norm(provider);
  const formModel = norm(model);
  const formSource = source === "any" ? "" : norm(source);
  const exact = result.groups.find(
    (group) =>
      norm(group.provider) === formProvider &&
      norm(group.model) === formModel &&
      norm(group.source) === formSource,
  );
  if (exact) return exact;
  const unfiltered = result.groups.find(
    (group) => !group.provider && !group.model && !group.source && !group.tag_match?.length,
  );
  return unfiltered ?? result.groups[0];
}
