import type { MyTeam } from "@/services/analytics-service";

// A key's team is fixed at creation, so the creation
// form is the only place the question can be answered. This module holds the
// two decisions the forms share so the dialog and the CLI approval page cannot
// drift apart on them.
//
// TeamChoice: `null` means the user has not answered yet; `0` is an explicit
// "no team attribution"; a positive id is a chosen team. Keeping "not asked
// yet" distinct from "declined" is what stops a several-team user from minting
// an unattributed key by never touching a select that silently defaulted.
export type TeamChoice = number | null;

export type TeamDecision =
  // Teams are still loading; the form must not mint yet, or a one-team user
  // who clicks fast ends up with the unattributed key the auto-select was
  // about to prevent.
  | { kind: "loading"; teamId: null }
  // The team lookup failed. A key without a team still works, so the form may
  // proceed — unattributed, and saying so.
  | { kind: "unavailable"; teamId: 0 }
  // The user is on no team in the payer organization.
  | { kind: "none"; teamId: 0 }
  // Exactly one team: taken as the answer without a prompt.
  | { kind: "single"; teamId: number }
  // Several teams and no answer yet: submit stays blocked.
  | { kind: "undecided"; teamId: null }
  // The user explicitly declined attribution — with several teams, or with the
  // one team the form pre-selected.
  | { kind: "declined"; teamId: 0 }
  // Several teams and one was chosen.
  | { kind: "chosen"; teamId: number };

export function decideTeam(
  teams: MyTeam[] | null,
  choice: TeamChoice,
  loadFailed: boolean,
): TeamDecision {
  if (loadFailed) return { kind: "unavailable", teamId: 0 };
  if (teams === null) return { kind: "loading", teamId: null };
  if (teams.length === 0) return { kind: "none", teamId: 0 };
  if (teams.length === 1) {
    // The one team is pre-selected, but "no team attribution" is still on
    // offer; an explicit decline must stick, since the key cannot be re-teamed.
    if (choice === 0) return { kind: "declined", teamId: 0 };
    return { kind: "single", teamId: teams[0].id };
  }
  if (choice === null) return { kind: "undecided", teamId: null };
  if (choice === 0) return { kind: "declined", teamId: 0 };
  return { kind: "chosen", teamId: choice };
}

// True when the form must not submit yet. Everything else is a valid answer,
// including "no team attribution".
export function teamDecisionBlocks(decision: TeamDecision): boolean {
  return decision.kind === "loading" || decision.kind === "undecided";
}

// What an existing key attributes to, as the list should describe it.
//
// `attributed_team_id` is computed by auth on every read: the stored
// default_team_id when one was chosen, else the team derived from the owner's
// live membership for a key that predates the team question (see
// attributedTeamSQL). The two shapes mean different things to the owner —
// a fixed team refuses the key when membership lapses; a derived team simply
// moves — so the list names which one it is. An auth service that predates
// the field reports neither, and a key with a stored team but no attributed
// one is still read as fixed.
export type TeamAttribution =
  | { mode: "fixed"; teamId: number; name?: string }
  | { mode: "derived"; teamId: number; name?: string }
  | { mode: "none" };

export function teamAttribution(
  key: Pick<ApiKey, "default_team_id" | "attributed_team_id" | "organization_id">,
  teams: readonly MyTeam[],
): TeamAttribution {
  const name = (teamId: number) =>
    teams.find(
      (team) => team.id === teamId && team.organization_id === key.organization_id,
    )?.name;
  if (key.default_team_id) {
    return { mode: "fixed", teamId: key.default_team_id, name: name(key.default_team_id) };
  }
  if (key.attributed_team_id) {
    return { mode: "derived", teamId: key.attributed_team_id, name: name(key.attributed_team_id) };
  }
  return { mode: "none" };
}

// The organizations whose team names the list needs, so every key's team can
// be named — not only the ones paid by the browser's active organization.
export function teamNameOrganizations(
  keys: readonly Pick<ApiKey, "organization_id">[],
  activeOrganizationId: number | null | undefined,
): number[] {
  const ids = new Set<number>();
  if (activeOrganizationId) ids.add(activeOrganizationId);
  for (const key of keys) if (key.organization_id) ids.add(key.organization_id);
  return [...ids].sort((a, b) => a - b);
}
