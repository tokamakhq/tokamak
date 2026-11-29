// The A2b org-binding affordance on an API key, as pure functions.
//
// A2b (contract PB-1…PB-12) makes the billing organization a property of every
// inference-capable principal. A key with no binding is FREE-MODELS-ONLY and
// excluded from billing enrolment, and every other property of it is frozen
// until it is bound. None of that is visible on the key list today, which is the
// gap A2b recorded and this closes.
//
// THE THREE STATES ARE NOT TWO. `pending_org` and `legacy_unbound` both mean "no
// payer" and mean opposite things — "not yet" versus "never, by grandfather" —
// so collapsing them into one "unbound" flag would tell a user whose personal
// org is mid-provisioning to go and bind a key that the system is about to bind
// itself.

export type BindingTone = "ok" | "pending" | "action-needed" | "unknown";

export interface BindingPresentation {
  /** A stable id, so a test names the state rather than matching prose. */
  state: ApiKeyBindingState | "unknown";
  tone: BindingTone;
  /** The badge text, or null when the key needs no badge at all. */
  label: string | null;
  /** What this means for the key's owner. */
  explanation: string;
  /** Whether to offer the bind action. */
  canBind: boolean;
}

/**
 * bindingPresentation reads a key's binding state.
 *
 * `binding_state` is ABSENT on a deployment whose auth service predates A2b,
 * and absence is reported as `unknown` rather than assumed to be either
 * extreme. Assuming "bound" would hide a real problem; assuming "unbound" would
 * put a migrate button on every key in a deployment that has no such endpoint.
 */
export function bindingPresentation(key: ApiKey): BindingPresentation {
  const state = key.binding_state;

  if (state === undefined || state === null) {
    return {
      state: "unknown",
      tone: "unknown",
      label: null,
      explanation:
        "This deployment does not report key binding state, so nothing can be " +
        "said about which organization this key spends against.",
      canBind: false,
    };
  }

  switch (state) {
    case "bound":
      return {
        state,
        tone: "ok",
        label: null,
        explanation: key.billing_subject_id
          ? `Spends against ${key.billing_subject_id}.`
          : "Bound to an organization.",
        canBind: false,
      };

    case "pending_org":
      return {
        state,
        tone: "pending",
        label: "Provisioning",
        explanation:
          "An organization is being provisioned for this key. Until it is ready " +
          "the key cannot serve any request — not even a free model — and its " +
          "settings cannot be changed. Nothing is required of you.",
        // NO BIND BUTTON. The platform is already binding this key; offering the
        // action would invite the user to race it, and the loser gets a 409.
        canBind: false,
      };

    case "legacy_unbound":
      return {
        state,
        tone: "action-needed",
        label: "Not bound",
        explanation:
          "This key predates organization binding. It can call free models only, " +
          "it is excluded from billing, and its settings cannot be changed until " +
          "it is bound. Binding is permanent.",
        canBind: true,
      };

    default:
      // A state this build has not learned. It is reported as unknown rather
      // than defaulted, because defaulting to "bound" would hide a key that
      // cannot serve traffic.
      return {
        state: "unknown",
        tone: "unknown",
        label: String(state),
        explanation:
          "This key reports a binding state this version of the app does not " +
          "recognise. Refresh, or ask support.",
        canBind: false,
      };
  }
}

/**
 * bindingDeadlineNote renders the migration deadline, when one is announced.
 *
 * Absent means no deadline has been set — which is NOT the same as "no deadline
 * exists", and the copy says so rather than implying the key is safe forever.
 */
export function bindingDeadlineNote(key: ApiKey): string | null {
  if (!key.binding_required_after) return null;
  try {
    const when = new Date(key.binding_required_after);
    if (Number.isNaN(when.getTime())) return null;
    return `Must be bound by ${when.toLocaleDateString("en-US", {
      month: "short",
      day: "numeric",
      year: "numeric",
    })}.`;
  } catch {
    return null;
  }
}

/**
 * explainBindingFailure turns A2b's refusal codes into something a user can act
 * on.
 *
 * Each of these is a 4xx the backend deliberately gave a STABLE CODE so a UI
 * could react to it specifically. Rendering the raw message instead would show
 * "binding is immutable" — true, and useless to somebody who does not know that
 * a key binds exactly once.
 */
export function explainBindingFailure(error: unknown): string {
  const e = error as { status?: number; code?: string; message?: string } | null;
  switch (e?.code) {
    case "binding_immutable":
      return (
        "This key is already bound to an organization, and a binding cannot be " +
        "changed — it is what every charge against the key is attributed to. " +
        "Create a new key if it belongs to a different organization."
      );
    case "api_key_binding_required":
      return (
        "This key must be bound to an organization before it can be changed or " +
        "used for anything but free models."
      );
    case "organization_required":
      return (
        "Choose the organization this key should spend against. The system will " +
        "not guess: the binding is permanent and decides who pays."
      );
    case "not_org_member":
      return (
        "You are not a member of that organization, so you cannot bind a key to it."
      );
    case "org_provisioning_pending":
      return (
        "The organization is still being provisioned. This usually clears in a " +
        "moment — try again shortly."
      );
    default:
      return (
        e?.message ||
        "The key could not be bound. Try again, or contact support if it persists."
      );
  }
}
