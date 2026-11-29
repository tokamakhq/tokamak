import { z } from "zod";
import type { UseFormSetError } from "react-hook-form";
import {
  formatDimensionLimit,
  formatWindow,
  positiveIntegerString,
  scopeKindLabels,
} from "./shared";

// Form schema for the usage-limit policy form. Field values stay strings
// (inputs are free-text); toPayload() in shared.ts does the numeric
// conversion on submit.

const optionalDecimal = (label: string) =>
  z.string().refine(
    (raw) => {
      const trimmed = raw.trim();
      if (trimmed === "") return true;
      const value = Number(trimmed);
      return Number.isFinite(value) && value >= 0;
    },
    { message: `${label} must be a non-negative number` },
  );

const optionalInteger = (label: string) =>
  z.string().refine(
    (raw) => {
      const trimmed = raw.trim();
      if (trimmed === "") return true;
      return /^\d+$/.test(trimmed);
    },
    { message: `${label} must be a whole number` },
  );

export const policyFormSchema = z
  .object({
    scope_kind: z.enum(["platform", "organization", "user", "team"]),
    scope_id: z.string(),
    allocation: z.enum(["shared", "per_user"]),
    window_seconds: z.string().refine(
      (raw) => {
        const trimmed = raw.trim();
        return /^\d+$/.test(trimmed) && Number(trimmed) > 0;
      },
      { message: "Window must be a positive number of seconds" },
    ),
    limit_usd: optionalDecimal("Budget"),
    limit_requests: optionalInteger("Requests"),
    limit_total_tokens: optionalInteger("Tokens"),
    provider: z.string(),
    model: z.string(),
    source: z.enum(["any", "proxy", "otlp"]),
    enabled: z.boolean(),
    enforcement_mode: z.enum(["observe", "block"]),
    description: z.string(),
  })
  .superRefine((form, ctx) => {
    if (
      form.scope_kind !== "platform" &&
      !positiveIntegerString(form.scope_id)
    ) {
      ctx.addIssue({
        code: "custom",
        path: ["scope_id"],
        message: "Select a target for this scope",
      });
    }
    if (
      form.limit_usd.trim() === "" &&
      form.limit_requests.trim() === "" &&
      form.limit_total_tokens.trim() === ""
    ) {
      ctx.addIssue({
        code: "custom",
        path: ["limit_usd"],
        message: "Add at least one limit (budget, requests, or tokens)",
      });
    }
  });

export type PolicyFormValues = z.infer<typeof policyFormSchema>;

const dimensionField: Record<
  UsageLimitDimension,
  "limit_usd" | "limit_requests" | "limit_total_tokens"
> = {
  usd: "limit_usd",
  requests: "limit_requests",
  total_tokens: "limit_total_tokens",
};

export function clampViolationMessage(
  violation: UsageLimitClampViolation,
): string {
  const parentLimit = formatDimensionLimit(
    violation.dimension,
    violation.parent_limit,
  );
  const parentScope = scopeKindLabels[violation.parent_scope_kind];
  const window = formatWindow(
    violation.parent_window_seconds,
    violation.parent_window_kind,
  );
  const rateHint = violation.windows_differ ? " (compared by rate)" : "";
  return `Exceeds the ${parentScope} policy: max ${parentLimit} per ${window}${rateHint}`;
}

/** Maps 422 limit_exceeds_parent violations onto the offending limit fields
 * so the form shows them inline. */
export function applyClampViolations(
  violations: UsageLimitClampViolation[],
  setError: UseFormSetError<PolicyFormValues>,
): void {
  const seen = new Set<string>();
  for (const violation of violations) {
    const field = dimensionField[violation.dimension];
    if (!field || seen.has(field)) continue;
    seen.add(field);
    setError(field, {
      type: "server",
      message: clampViolationMessage(violation),
    });
  }
}
