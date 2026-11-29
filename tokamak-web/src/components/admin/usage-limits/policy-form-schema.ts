import { z } from "zod";
import type { UseFormSetError } from "react-hook-form";
import {
  formatDimensionLimit,
  formatWindow,
  MAX_WINDOW_SECONDS,
  normalizeTagKey,
  positiveIntegerString,
  scopeKindLabels,
  splitTags,
  TAG_KEY_SHAPE,
  TAG_SHAPE,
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
      return (
        /^\d+(\.\d{1,6})?$/.test(trimmed) &&
        Number.isFinite(value) &&
        value >= 0 &&
        value < 1000000
      );
    },
    {
      message: `${label} must be below 1,000,000 with at most 6 decimal places`,
    },
  );

const optionalInteger = (label: string) =>
  z.string().refine(
    (raw) => {
      const trimmed = raw.trim();
      if (trimmed === "") return true;
      return /^\d+$/.test(trimmed) && Number.isSafeInteger(Number(trimmed));
    },
    { message: `${label} must be a whole number` },
  );

export const policyFormSchema = z
  .object({
    scope_kind: z.enum(["platform", "organization", "user", "team", "agent"]),
    scope_id: z.string(),
    allocation: z.enum(["shared", "per_user", "per_tag"]),
    // Agent budgets only: comma-separated required tags, and the key whose
    // every value gets its own allowance (allocation per_tag).
    tag_match: z.string(),
    tag_key: z.string(),
    window_kind: z.enum([
      "fixed",
      "calendar_month",
      "calendar_week",
      "calendar_quarter",
      "calendar_year",
      "rolling",
      "date_range",
    ]),
    rolling_days: z.string(),
    starts_on: z.string(),
    ends_on: z.string(),
    time_zone: z.string().min(1),
    model_ids: z.array(z.string()).max(50),
    model_patterns: z.array(z.string()).max(50),
    alert_thresholds: z.array(z.number().int().min(1).max(100)).max(5),
    name: z.string().max(120, "Name must be at most 120 characters"),
    // Checked in superRefine, and only for a fixed duration: the input is
    // unmounted for every other kind, so a failing rule here would block the
    // save with no visible error.
    window_seconds: z.string(),
    limit_usd: optionalDecimal("Budget"),
    limit_requests: optionalInteger("Requests"),
    limit_total_tokens: optionalInteger("Tokens"),
    provider: z.string(),
    model: z.string(),
    source: z.string(),
    exclude_org_key: z.boolean(),
    enabled: z.boolean(),
    enforcement_mode: z.enum(["observe", "block"]),
    description: z.string(),
  })
  .superRefine((form, ctx) => {
    if (form.window_kind === "fixed") {
      const raw = form.window_seconds.trim();
      if (!/^\d+$/.test(raw) || Number(raw) <= 0 || Number(raw) > MAX_WINDOW_SECONDS)
        ctx.addIssue({
          code: "custom",
          path: ["window_seconds"],
          message: "Window must be a positive number of seconds",
        });
    }
    if (form.window_kind === "rolling") {
      const days = Number(form.rolling_days.trim());
      if (!/^\d+$/.test(form.rolling_days.trim()) || days < 1 || days > 90)
        ctx.addIssue({
          code: "custom",
          path: ["rolling_days"],
          message: "Rolling budgets cover 1 to 90 days",
        });
    }
    if (form.window_kind === "date_range") {
      if (!form.starts_on || !form.ends_on)
        ctx.addIssue({
          code: "custom",
          path: ["ends_on"],
          message: "Pick the first and last day of the range",
        });
      // The last day is inclusive, so a one-day range is starts_on == ends_on.
      else if (form.ends_on < form.starts_on)
        ctx.addIssue({
          code: "custom",
          path: ["ends_on"],
          message: "The last day cannot be before the first",
        });
    }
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
    if (form.scope_kind === "agent") {
      const bad = splitTags(form.tag_match).find((tag) => !TAG_SHAPE.test(tag));
      if (bad)
        ctx.addIssue({
          code: "custom",
          path: ["tag_match"],
          message: `"${bad}" is not a tag: lower-case letters, digits and . _ : / @ -`,
        });
      if (form.allocation === "per_tag" && !TAG_KEY_SHAPE.test(normalizeTagKey(form.tag_key)))
        ctx.addIssue({
          code: "custom",
          path: ["tag_key"],
          message: "Name the tag key before the colon, e.g. user",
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
