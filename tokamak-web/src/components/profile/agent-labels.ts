// Display helpers for the manual agent classification of API keys. The
// catalog mirrors contract/agentattr on the backend; these are product
// choices, not detected clients.

export const AGENT_TYPE_OPTIONS: { value: AgentType; label: string; hint: string }[] = [
  { value: "claude_code", label: "Claude Code", hint: "Anthropic's coding agent" },
  { value: "codex", label: "Codex", hint: "OpenAI's coding agent" },
  { value: "opencode", label: "OpenCode", hint: "The open-source coding agent" },
  { value: "custom", label: "Custom…", hint: "Name your own agent, for example Support assistant" },
];

export const AGENT_LABEL_MAX = 60;

export function agentTypeLabel(type: string | undefined | null): string {
  switch (type) {
    case "claude_code":
      return "Claude Code";
    case "codex":
      return "Codex";
    case "opencode":
      return "OpenCode";
    case "custom":
      return "Custom agent";
    default:
      return "Unassigned";
  }
}

/** The display name of a key's assignment, or Unassigned. */
export function agentAssignmentLabel(key: Pick<ApiKey, "agent_type" | "agent_label">): string {
  if (!key.agent_type) return "Unassigned";
  if (key.agent_type === "custom") return key.agent_label?.trim() || "Custom agent";
  return agentTypeLabel(key.agent_type);
}

/**
 * Whether the deployment reports agent classification at all. An auth
 * service that predates the field omits agent_revision entirely; treating
 * that as "revision 0" would let a client overwrite an assignment it never
 * saw once the server is upgraded, so the editor is hidden instead.
 */
export function agentClassificationSupported(key: Pick<ApiKey, "agent_revision">): boolean {
  return typeof key.agent_revision === "number";
}

/** Whether the owner may (re)classify this key: live, bound, inference class. */
export function agentAssignmentEditable(key: ApiKey, status: string): boolean {
  return agentClassificationSupported(key) && status !== "revoked" && key.kind !== "management" && !key.unbound;
}
