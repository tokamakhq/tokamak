import { createFileRoute } from "@tanstack/react-router";
import { GuardrailsOverviewPage } from "@/components/admin/guardrails-overview";

// Platform → Guardrails: the platform-wide enforcement switch, the detection
// ruleset and every organization's guardrail counts (never rules or content).
export const Route = createFileRoute("/guardrails")({ component: GuardrailsOverviewPage });
