// The `tokamak/auto` routing vocabulary (core domain/modelrouter), read as
// sentence fragments. One place, so the request detail and the routing report
// say the same thing about the same decision.

/** Why a request was served from its tier (Decision.Reason). */
export const ROUTE_REASON_LABEL: Record<string, string> = {
  classified: "classified",
  low_confidence_escalated: "low confidence, escalated one tier",
  classifier_failed: "classifier unavailable, fallback tier",
  no_request_text: "no request text, fallback tier",
  classifier_skipped: "not classified (token count), fallback tier",
  continuation: "continues a conversation, same model",
  correction_escalated: "corrects the previous answer, escalated",
};

/** The same reasons as short labels, for lists and charts. */
export const ROUTE_REASON_SHORT: Record<string, string> = {
  classified: "Classified",
  low_confidence_escalated: "Escalated",
  classifier_failed: "Classifier failed",
  no_request_text: "No request text",
  classifier_skipped: "Not classified",
  continuation: "Continuation",
  correction_escalated: "Correction",
};

/** Why a candidate model was passed over (Rejection.Reason). */
export const ROUTE_REJECTION_LABEL: Record<string, string> = {
  unavailable: "not servable",
  not_generative: "a classifier, not a generative model",
  access_policy: "refused by an access policy",
  context_window: "context window too small",
  other_provider: "conversation held by another provider",
};

/** Why a model other than the tier's first servable one served (Decision.PickedBy). */
export const ROUTE_PICKED_BY_LABEL: Record<string, string> = {
  "": "Tier order",
  strength: "Strength",
  native_api: "Native API",
};

export function routePickedByLabel(pickedBy: string | undefined): string {
  return ROUTE_PICKED_BY_LABEL[pickedBy ?? ""] ?? pickedBy ?? "";
}

/** A kind of work for display; "" is a request with none named. */
export function taskLabel(task: string): string {
  if (!task) return "Not classified";
  return task.charAt(0).toUpperCase() + task.slice(1);
}

export function routeReasonLabel(reason: string): string {
  return ROUTE_REASON_LABEL[reason] ?? reason;
}

export function routeReasonShort(reason: string): string {
  return ROUTE_REASON_SHORT[reason] ?? reason;
}

export function routeRejectionLabel(reason: string): string {
  return ROUTE_REJECTION_LABEL[reason] ?? reason;
}
