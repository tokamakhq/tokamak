import type {
  SignInMethod,
  SignInMethodId,
  SignInMethodsPatch,
  SignInMethodsResponse,
} from "@/services/sign-in-methods-service";

// The pure half of the Sign-in methods page: turning the server's answer into
// an editable draft, working out what a save changes, and refusing a draft
// that would leave nobody able to sign in. The server enforces the same rules;
// repeating the lockout check here lets the page say so before the request.

export type Draft = Record<SignInMethodId, boolean>;

/** The four ways in. Self sign-up is a modifier, not a way in by itself. */
export const WAYS_IN: SignInMethodId[] = ["google", "microsoft", "password", "email_code"];

/** Every switch the page edits, in the order the page lists them. */
export const ALL_SWITCHES: SignInMethodId[] = [...WAYS_IN, "self_signup"];

export function allMethods(resp: SignInMethodsResponse): SignInMethod[] {
  return [...resp.methods, resp.self_signup];
}

export function stateToDraft(resp: SignInMethodsResponse): Draft {
  const draft = {} as Draft;
  for (const m of allMethods(resp)) draft[m.id] = m.enabled;
  return draft;
}

export function changedIds(resp: SignInMethodsResponse, draft: Draft): SignInMethodId[] {
  return allMethods(resp)
    .filter((m) => draft[m.id] !== m.enabled)
    .map((m) => m.id);
}

/** The request body: only what the operator actually changed. */
export function buildPatch(resp: SignInMethodsResponse, draft: Draft): SignInMethodsPatch {
  const patch: SignInMethodsPatch = {};
  for (const id of changedIds(resp, draft)) patch[id] = draft[id];
  return patch;
}

/**
 * Why this draft cannot be saved, or null. A method the deployment cannot
 * serve never counts as "on", because the server would not let it be.
 */
export function draftProblem(resp: SignInMethodsResponse, draft: Draft): string | null {
  const byId = new Map(allMethods(resp).map((m) => [m.id, m]));
  for (const id of changedIds(resp, draft)) {
    const m = byId.get(id);
    if (m && draft[id] && !m.available) {
      return `${m.label} cannot be turned on: ${m.reason || "the deployment is not configured for it"}`;
    }
  }
  const anyWayIn = WAYS_IN.some((id) => draft[id] && byId.get(id)?.available !== false);
  if (!anyWayIn) {
    return "At least one way to sign in must stay on, or nobody could sign in.";
  }
  return null;
}

/** A line per change, for the confirmation dialog. */
export function describeChanges(resp: SignInMethodsResponse, draft: Draft): string[] {
  return allMethods(resp)
    .filter((m) => draft[m.id] !== m.enabled)
    .map((m) => `${draft[m.id] ? "Turn on" : "Turn off"}: ${m.label}`);
}

/** Whether any switch is currently held by a console override. */
export function hasConsoleOverride(resp: SignInMethodsResponse): boolean {
  return allMethods(resp).some((m) => m.source === "console");
}

/** Turning one of these off ends sign-in for people who rely on it today. */
export function isRisky(resp: SignInMethodsResponse, draft: Draft): boolean {
  return changedIds(resp, draft).some((id) => !draft[id] && id !== "self_signup");
}
