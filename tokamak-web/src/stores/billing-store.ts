import { create } from "zustand";

import {
  BillingScopeError,
  billingService,
  canonicalAmount,
  newClientOperationKey,
} from "@/services/billing-service";
import { useOrganizationStore } from "@/stores/organization-store";

// The billing screen's state: the wallet read, the deposits this browser knows
// about, and the one purchase attempt in flight.
//
// EVERYTHING HERE IS KEYED BY ORGANIZATION, AND BY GENERATION. A user can
// switch orgs without a page load, and a balance is the most misleading thing a
// UI can show for the wrong tenant: showing org A's $500 while the user is
// acting as org B is worse than showing nothing, because it is actionable and
// wrong.
//
// The org id alone is not enough to decide whether a late response is stale —
// A → B → A returns the same id while a newer A read is already in flight, so an
// older one completing afterwards would overwrite the newer answer. Every slice
// therefore carries a GENERATION that increments on every switch, and a
// completion must match both.

// How long a credits read is reused before it is fetched again. Short, because
// the balance moves with every settled request — but non-zero, because the
// screen reads it from several places and a per-mount fetch would hammer the
// gateway.
const CACHE_TTL_MS = 15_000;

// ── The account's history, and this browser's note of it ────────────────────
//
// THE SERVER LIST IS THE SOURCE OF TRUTH. `GET /v1/billing/deposits` (D2) is
// scoped to the caller's billing subject and returns every purchase the account
// made, keyset-paginated, newest first. Before it existed this store kept a
// localStorage list of deposit ids and read them back one at a time, and the
// screen had to say so: a history that is per-device is not a history, and a
// purchase made on a phone, by a colleague, or before a cache clear was simply
// absent — which is what a customer hunting a missing payment reads as "you
// never took my money".
//
// THE LOCAL RECORD IS KEPT, DEMOTED TO A FALLBACK, AND NEVER BLENDED IN. The
// judgement, stated here because the next reader will otherwise assume it is
// dead weight:
//
//   * It is NOT a second history. When the list read succeeds, the list is what
//     is rendered — the whole of it and nothing else. A local id the account's
//     own list does not contain is either on a page nobody has asked for yet or
//     not this account's purchase, and appending it to the authoritative answer
//     would produce a list whose provenance a customer cannot reason about.
//   * It IS the answer when the list read FAILS. A 503 on the list must not
//     render as "no purchases": that is the exact claim this endpoint was added
//     to stop this screen from making. What this browser recorded itself is
//     still true, still readable one id at a time, and is shown under an
//     explicit label saying it is only what this browser knows.
//   * It also covers the checkout return, which reads ONE deposit by id off the
//     return URL and must be able to show it before — or without — any list.
//
// What it deliberately does NOT do any more is decide what the history is. It
// is a cache with a stated provenance, and the UI states it.
const LOCAL_DEPOSITS_PREFIX = "tokamak-billing-deposits";
const MAX_REMEMBERED_DEPOSITS = 25;

// How many purchases to ASK for in one page of the account's history.
//
// It is a request and not an assumption: the service clamps it (25 default, 100
// ceiling), so a client that counted the rows it got back against this number
// would decide "was that the whole page" against a limit that may have been
// capped on the way in. Nothing here does that — whether more history exists is
// read off `next`, which the service publishes only for a page that came back
// full. That is why this number can change without becoming a correctness
// question.
const DEPOSIT_PAGE_SIZE = 25;

function depositsKey(orgId: number): string {
  return `${LOCAL_DEPOSITS_PREFIX}:${orgId}`;
}

/** intentKey identifies one purchase INTENT, independent of how it was typed. */
function intentKey(orgId: number, amount: string, currency: string): string {
  return `${orgId}|${canonicalAmount(amount)}|${currency.toUpperCase()}`;
}

/**
 * DepositOptions is the D2 card-entry half of a purchase request.
 *
 * NONE OF IT IS PART OF THE INTENT. The intent — and so the operation key — is
 * (organization, amount, currency); how the customer pays for it is not a
 * different purchase. A retry that picks a different saved card replays the
 * same deposit, and the service decides what to do with the new card on a
 * replay. Making the card part of the key would let "try my other card" mint a
 * second payable intent for the same money.
 */
export interface DepositOptions {
  reviewedQuoteId?: string;
  /** Which leg the client intends; absent means the deployment's default. */
  mode?: BillingCardEntry;
  /** A SAVED card to charge server-side, instead of entering one. */
  paymentMethodId?: string;
  /** Ask the service to keep the card entered for later purchases. */
  savePaymentMethod?: boolean;
}

interface BillingState {
  /** The organization every field below belongs to. */
  orgId: number | null;
  /**
   * Increments on every organization change. A response must match BOTH the org
   * and the generation, so an A → B → A round trip cannot let a stale A read
   * overwrite a newer one.
   */
  generation: number;

  credits: BillingCredits | null;
  /** True once a credits read for this slice has completed. */
  creditsLoaded: boolean;
  isLoading: boolean;
  /**
   * True only while the held balance came from a read that SUCCEEDED.
   *
   * `lastError` cannot answer this: it is cleared when the next read starts, so
   * for the duration of a retry the retained figures looked current again and
   * the screen went back to saying "Billing is active" and "Spendable now"
   * about a balance nobody had managed to re-read.
   */
  creditsFresh: boolean;
  lastCheckedAt: number | null;
  /** The refusal or failure the last read produced, kept whole. */
  lastError: unknown;

  /** Deposit ids this browser started for `orgId`, newest first. */
  rememberedDepositIds: string[];
  deposits: Record<string, BillingDeposit>;
  /**
   * Deposit ids from the ACCOUNT'S OWN LIST, in the order the service returned
   * them (newest first), across every page loaded so far.
   *
   * This is the history. `rememberedDepositIds` is not, and the two are kept
   * apart rather than merged so the screen can say which one it is showing.
   */
  depositOrder: string[];
  /**
   * The keyset cursor for the next page, or null when the loaded pages are the
   * whole history.
   *
   * Null is a POSITIVE statement — the service publishes `next` only when a page
   * came back full, so its absence means "that was the end" rather than "ask
   * again to find out". The converse does NOT hold: a full LAST page carries a
   * cursor too, so following one can legitimately return nothing.
   */
  depositsCursor: BillingDepositCursor | null;
  /**
   * The failure of the last LIST read, kept whole; null when it succeeded.
   *
   * It is the difference between "this account has no purchases" and "nobody
   * could ask". Rendering the first from the second is the accuracy failure the
   * list endpoint exists to remove.
   */
  depositsListError: unknown;
  /** True once the account list has answered — successfully or not — for this slice. */
  depositsListed: boolean;
  /** True while a FURTHER page is being fetched, distinct from the first read. */
  depositsPaging: boolean;
  /**
   * The failure of the last "load more", kept SEPARATE from `depositsListError`.
   *
   * They are different facts and folding them together was a real bug: the
   * screen falls back to this browser's local record when the account's list
   * could not be read, so a page-two failure recorded as a list failure would
   * throw away the pages that HAD loaded and replace the account's history with
   * whatever this browser happened to remember. A page that failed to load says
   * nothing about the pages that did.
   */
  depositsPagingError: unknown;
  /** Ids whose read failed for a reason that does NOT mean "gone". */
  unreadableDepositIds: string[];
  depositsLoading: boolean;
  /** True once the list (or, failing that, every remembered id) has settled. */
  depositsLoaded: boolean;

  isDepositing: boolean;
  depositError: unknown;
  /**
   * The purchase this browser started and has not seen finish, if any.
   *
   * It survives the navigation to the payment provider, which is the whole
   * point: without it, "cancel, then click again" started a SECOND payable
   * session for the same intent.
   */
  pendingPurchase: PendingPurchase | null;
  /**
   * True when the open purchase could NOT be written to local storage.
   *
   * That record is the only thing standing between one uncertain attempt and
   * two payable sessions across a reload. When it is missing the customer is
   * told, rather than left assuming a protection that is not there.
   */
  pendingPurchaseUnsaved: boolean;
  /**
   * The BROWSER-WIDE block, if any, independent of the active organization.
   *
   * It has to be visible whatever tenant is on screen: the reload that follows
   * the switch which caused it usually lands somewhere else, and a customer who
   * can only see "blocked" with no way to acknowledge it is stuck.
   */
  unverifiedPurchase: UnverifiedBlock | null;

  /**
   * fetchCredits reads the wallet. Resolves TRUE only when this call leaves the
   * slice holding a FRESH balance.
   *
   * The boolean matters because a caller that has just announced a credit needs
   * to know whether the figure beside it is the post-credit one. Swallowing the
   * failure and resolving anyway is how "Credit added" ended up next to a stale
   * balance, described as authoritative.
   */
  fetchCredits: (orgId: number, force?: boolean) => Promise<boolean>;
  startDeposit: (
    orgId: number,
    amount: string,
    currency: string,
    options?: DepositOptions,
  ) => Promise<BillingDepositCreated>;
  /**
   * loadDeposit reads one purchase. `force` bypasses the single-flight entry,
   * which is what an explicit retry needs: joining the promise left behind by a
   * request that hung would make "Try again" do nothing, forever.
   */
  loadDeposit: (
    orgId: number,
    depositId: string,
    force?: boolean,
  ) => Promise<void>;
  /**
   * loadDeposits reads the ACCOUNT'S purchase history — the first page of it —
   * and falls back to this browser's local record only if that read fails.
   *
   * The fallback is not a merge. Either the account answered, in which case its
   * answer is the history, or it did not, in which case the screen says so and
   * shows what this browser happens to know.
   */
  loadDeposits: (orgId: number, options?: { force?: boolean }) => Promise<void>;
  /**
   * loadMoreDeposits appends the next keyset page.
   *
   * It appends rather than replaces because the cursor is exclusive and the
   * pages are disjoint by construction — and because a customer who has scrolled
   * back through six months of purchases must not have them vanish when the
   * seventh page arrives.
   */
  loadMoreDeposits: (orgId: number) => Promise<void>;
  /**
   * loadRememberedDeposits reads back the ids THIS BROWSER recorded, one at a
   * time.
   *
   * It is no longer the history. It runs when the account's own list could not
   * be read, and what it produces is labelled as this browser's note rather than
   * presented as the account's purchases.
   */
  loadRememberedDeposits: (
    orgId: number,
    options?: { force?: boolean },
  ) => Promise<void>;
  /**
   * adoptDeposit takes a deposit id THIS BROWSER HAS NOT VOUCHED FOR — one read
   * off the checkout return URL — and files it locally only if the scoped read
   * confirms it belongs to this organization.
   *
   * Resolves with the deposit AS THIS CALL READ IT, or null. Returning the row
   * rather than a flag matters: the caller must render the answer it received,
   * not whatever the history sweep later left in the map for the same id.
   *
   * An id that 403s, 404s or cannot be read leaves NOTHING behind: writing it
   * first meant a user who switched tenant with the return URL still in the
   * address bar filed another organization's purchase into this one's record,
   * permanently.
   */
  adoptDeposit: (
    orgId: number,
    depositId: string,
  ) => Promise<BillingDeposit | null>;
  rememberDeposit: (orgId: number, depositId: string) => void;
  /**
   * forgetPendingPurchase abandons the open session so the NEXT purchase is a
   * new one. It is an explicit act, never a side effect: forgetting it silently
   * is exactly how the same intent became two payable sessions.
   */
  forgetPendingPurchase: (orgId: number, opKey: string) => Promise<void>;
  /**
   * acknowledgeUnverifiedPurchase releases the BROWSER-WIDE block, and only for
   * the id the customer was actually shown.
   *
   * It is separate from `forgetPendingPurchase` on purpose: abandoning an
   * ordinary session in one organization must not silently release a block
   * about a purchase that may belong to another.
   */
  acknowledgeUnverifiedPurchase: (depositId: string) => Promise<void>;
  reset: () => void;
}

function readRememberedIds(orgId: number | null): string[] {
  if (orgId === null || typeof window === "undefined") return [];
  try {
    const raw = window.localStorage.getItem(depositsKey(orgId));
    if (!raw) return [];
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    return parsed.filter((v): v is string => typeof v === "string");
  } catch {
    // Quota, privacy mode, or a value some other build wrote. An unreadable
    // local record is an empty one, never an error the customer sees: it is a
    // convenience, and the purchases it points at are unaffected.
    return [];
  }
}

function writeRememberedIds(orgId: number, ids: string[]): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.setItem(depositsKey(orgId), JSON.stringify(ids));
  } catch {
    // See readRememberedIds.
  }
}

/** rememberInStorage records a purchase under ITS OWN org, active or not. */
function rememberInStorage(orgId: number, depositId: string): string[] {
  const existing = readRememberedIds(orgId).filter((id) => id !== depositId);
  const ids = [depositId, ...existing].slice(0, MAX_REMEMBERED_DEPOSITS);
  writeRememberedIds(orgId, ids);
  return ids;
}

// The keys of purchase intents that are OUTSTANDING — created, or attempted and
// left uncertain by a lost response.
//
// A map rather than one slot, because switching to a different amount must not
// discard the key of an attempt whose outcome nobody knows: retrying THAT intent
// later has to replay it, not buy a second time. An entry is removed only when
// its purchase has demonstrably been created.
const outstandingKeys = new Map<string, string>();

// ── The purchase that is still open ─────────────────────────────────────────
//
// A checkout session the customer walked away from IS STILL PAYABLE until it
// expires. The in-memory idempotency map does not survive the navigation to the
// provider and back, so "cancel, then click again" minted a fresh key and
// started a SECOND payable session — and a customer who paid the retry and then
// went back and finished the first one was charged twice.
//
// So the open purchase is written down: its intent, its operation key and the
// deposit it created. A retry of the same intent replays that key and returns
// the same session; starting a genuinely different purchase is a deliberate act
// (`forgetPendingPurchase`), not a side effect of clicking the button again.
const PENDING_PURCHASE_PREFIX = "tokamak-billing-pending";

interface PendingPurchase {
  intent: string;
  opKey: string;
  /**
   * True when a tenant switch overtook the POST and this client cannot say
   * which organization the purchase belongs to.
   *
   * A record in this state is NOT replayable. Replaying it would re-open a
   * checkout for an organization nobody can name — or, if the backend scopes
   * idempotency per subject, create a second session. Only support (or the
   * customer explicitly abandoning it) resolves it.
   */
  scopeUnverified?: boolean;
  /**
   * The purchase this attempt created, once it is known.
   *
   * ABSENT MEANS UNCERTAIN, not absent: the POST was issued and its answer was
   * never seen — a timeout, a closed laptop, a reload. The backend may well
   * have created the deposit, so the key is written down BEFORE the request so
   * that a retry after any of those replays it instead of buying again.
   */
  depositId?: string;
  amount: string;
  currency: string;
  startedAt: string;
}

function pendingKey(orgId: number): string {
  return `${PENDING_PURCHASE_PREFIX}:${orgId}`;
}

function readPending(orgId: number | null): PendingPurchase | null {
  if (orgId === null || typeof window === "undefined") return null;
  try {
    const raw = window.localStorage.getItem(pendingKey(orgId));
    if (!raw) return null;
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== "object") return null;
    const p = parsed as Partial<PendingPurchase>;
    if (typeof p.intent !== "string" || typeof p.opKey !== "string") {
      return null;
    }
    return {
      intent: p.intent,
      opKey: p.opKey,
      scopeUnverified: p.scopeUnverified === true,
      depositId: typeof p.depositId === "string" ? p.depositId : undefined,
      amount: typeof p.amount === "string" ? p.amount : "",
      currency: typeof p.currency === "string" ? p.currency : "",
      startedAt: typeof p.startedAt === "string" ? p.startedAt : "",
    };
  } catch {
    return null;
  }
}

/**
 * writePending records the open purchase. It reports whether it SUCCEEDED.
 *
 * Everywhere else in this file a failed write is a shrug — a local record is a
 * convenience. Here it is not: this record is the only thing that stops a
 * reload from turning one uncertain attempt into two payable sessions. When it
 * cannot be written the customer is told, because the protection they would
 * otherwise assume is not there.
 */
function writePending(orgId: number, value: PendingPurchase | null): boolean {
  if (value !== null) memoryTombstones.delete(orgId);
  // THE IN-MEMORY COPY IS KEPT EITHER WAY. Storage can refuse (private mode, a
  // full quota), and a guard that consulted only storage would then not see the
  // open purchase at all — the failure mode being guarded against, restored by
  // the guard's own blind spot. It does not survive a reload; that is what the
  // refusal below is for.
  if (value === null) memoryPending.delete(orgId);
  else memoryPending.set(orgId, value);

  if (typeof window === "undefined") return false;
  try {
    if (value === null) window.localStorage.removeItem(pendingKey(orgId));
    else window.localStorage.setItem(pendingKey(orgId), JSON.stringify(value));
    return true;
  } catch {
    return false;
  }
}

/** clearStoredPending removes ONLY the shared copy, leaving memory alone. */
function clearStoredPending(orgId: number): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.removeItem(pendingKey(orgId));
  } catch {
    // See readRememberedIds.
  }
}

/** The open purchase per organization, for when storage cannot hold it. */
const memoryPending = new Map<number, PendingPurchase>();

// The operation key this session removed, per organization.
//
// IT NAMES WHAT WAS REMOVED, not merely that something was. A bare "this org is
// cleared" flag outranked storage forever — so after this tab abandoned a
// session, a NEWER session persisted by another tab was invisible here and a
// second payable checkout could be created for it.
const memoryTombstones = new Map<number, string>();

/**
 * currentPending is the open purchase from EITHER place it may live.
 *
 * MEMORY WINS. Both are written on every change, so when they disagree memory
 * is the one that saw the newer write — a storage update that FAILED leaves the
 * older, replayable value behind, and preferring it hands back exactly the
 * record the newer write was trying to replace.
 */
function currentPending(orgId: number | null): PendingPurchase | null {
  if (orgId === null) return null;
  const inMemory = memoryPending.get(orgId);
  const stored = readPending(orgId);

  if (stored) {
    // A tombstone is knowledge about ONE record — this session removed exactly
    // that operation. A record another tab wrote since is a different one.
    const removedThis = memoryTombstones.get(orgId) === stored.opKey;
    if (inMemory && inMemory.opKey === stored.opKey) return inMemory;
    if (removedThis) return inMemory ?? null;
    // STORAGE IS THE SHARED TRUTH. Preferring memory blindly let a stale tab
    // ignore a session another tab had opened and overwrite its record.
    return stored;
  }

  if (inMemory && memoryTombstones.get(orgId) !== inMemory.opKey) return inMemory;
  return null;
}

/**
 * pendingConflict reports that memory and storage name DIFFERENT open
 * purchases for this organization.
 *
 * It happens when this tab holds a record its own write could not persist while
 * another tab has since opened one of its own. Neither may be discarded — this
 * one may have created a deposit, that one certainly did — so the transition is
 * refused rather than resolved by guessing.
 */
function pendingConflict(orgId: number | null): PendingPurchase | null {
  if (orgId === null) return null;
  const inMemory = memoryPending.get(orgId);
  const stored = readPending(orgId);
  if (!inMemory || !stored) return null;
  if (inMemory.opKey === stored.opKey) return null;
  return stored;
}

// ── The purchase nobody can attribute ───────────────────────────────────────
//
// BROWSER-GLOBAL, not per organization. A tenant switch that overtook a POST
// means the deposit may belong to EITHER organization — so filing the block
// under the one that happened to be active let the hard reload land in the
// other one and start a second payable session for it. The block is on the
// browser until somebody deals with it.
const UNVERIFIED_PURCHASE_KEY = "tokamak-billing-unverified";

interface UnverifiedBlock {
  depositId: string;
  /**
   * The organization slot the blocked record was written to, and its operation
   * key. Without them, acknowledging from the organization the post-switch
   * reload happened to land in cleared only THAT slot — and returning to the
   * originating one found a `scopeUnverified` record with no control to release
   * it and every purchase refused.
   */
  orgId?: number;
  opKey?: string;
}

let memoryUnverified: UnverifiedBlock | null = null;

function storedUnverified(): UnverifiedBlock | null {
  if (typeof window === "undefined") return null;
  try {
    const raw = window.localStorage.getItem(UNVERIFIED_PURCHASE_KEY);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as Partial<UnverifiedBlock>;
    if (typeof parsed?.depositId !== "string") return null;
    return {
      depositId: parsed.depositId,
      orgId: typeof parsed.orgId === "number" ? parsed.orgId : undefined,
      opKey: typeof parsed.opKey === "string" ? parsed.opKey : undefined,
    };
  } catch {
    return null;
  }
}

/**
 * readUnverified answers with the block this BROWSER is under.
 *
 * STORAGE FIRST. Preferring the tab-local copy permanently meant a tab that had
 * seen `dep_1` kept seeing it after another tab acknowledged that one and
 * recorded `dep_2` — and acknowledging the stale id then deleted the entry
 * protecting the newer one.
 */
function readUnverified(): UnverifiedBlock | null {
  return storedUnverified() ?? memoryUnverified;
}

function writeUnverified(value: UnverifiedBlock | null): boolean {
  memoryUnverified = value;
  if (typeof window === "undefined") return false;
  try {
    if (value === null) window.localStorage.removeItem(UNVERIFIED_PURCHASE_KEY);
    else {
      window.localStorage.setItem(UNVERIFIED_PURCHASE_KEY, JSON.stringify(value));
    }
    return true;
  } catch {
    return false;
  }
}

/**
 * withPurchaseLock serialises the whole read-decide-persist-POST transition
 * ACROSS TABS of this origin.
 *
 * Two tabs could otherwise both read no open purchase, mint different keys and
 * create two payable sessions — each one individually correct. The Web Locks
 * API is the browser's own answer to that. Where it is missing the sequence
 * still runs: refusing to sell in an older browser is the worse trade, and the
 * pre-POST record still covers the reload case, which is the common one.
 */
type LockManagerLike = {
  request: (name: string, fn: () => Promise<unknown>) => Promise<unknown>;
};

async function withPurchaseLock<T>(run: () => Promise<T>): Promise<T> {
  const locks = (globalThis as { navigator?: { locks?: unknown } }).navigator
    ?.locks as LockManagerLike | undefined;
  if (locks && typeof locks.request === "function") {
    return locks.request("tokamak-billing-purchase", run) as Promise<T>;
  }
  return run();
}

/**
 * TERMINAL_STATUSES are the ones after which a purchase can no longer be paid.
 *
 * `pending` and `paid_pending_credit` are deliberately absent: the first is a
 * session still open at the provider, and the second is money that has arrived
 * and is being applied. Neither authorises starting a second purchase.
 */
const TERMINAL_STATUSES = new Set([
  "credited",
  "partially_refunded",
  "refunded",
  "charged_back",
  "partially_charged_back",
  "failed",
  "cancelled",
  "closed",
]);

// The request in flight, WITH the intent it belongs to. A second submission
// joins it only if it is the same intent — otherwise a caller who switched org
// or amount would be handed somebody else's checkout URL.
let inFlight: { intent: string; promise: Promise<BillingDepositCreated> } | null =
  null;

// One read per deposit at a time, keyed by org AND id.
//
// The checkout landing and the history sweep ask for the same deposit at the
// same moment. Two requests in flight can answer out of order, and the later
// answer overwriting the earlier one is not the hazard — the EARLIER answer
// overwriting the later one is: a stale `pending` replacing a fresh
// `charged_back` makes the screen describe a moment that has passed, in the one
// direction that reassures. Single-flighting removes the race rather than
// racing to detect it.
const depositReads = new Map<
  string,
  { seq: number; promise: Promise<BillingDeposit> }
>();

// How long a joined caller waits on somebody else's request before giving up.
//
// A single-flight map with no expiry turns one request that never settles into a
// permanent one: the checkout return and every "Try again" join the same dead
// promise and the screen waits forever. `fetch` has no default timeout, so this
// is the only thing that ends that wait. It does not cancel the request — it
// releases the CALLER, which is what the customer is stuck behind.
const REQUEST_TIMEOUT_MS = 20_000;

class RequestTimeout extends Error {
  constructor() {
    super("The billing service did not respond in time.");
    this.name = "RequestTimeout";
  }
}

/**
 * UnverifiedPurchaseScope: the purchase was created, and this client cannot say
 * for WHICH organization.
 *
 * A tenant switch that began while the POST was in flight can be processed by
 * the gateway first, so the deposit belongs to the organization the server moved
 * to — not the one the customer was looking at. Opening its checkout would take
 * money for a tenant nobody chose, and filing it locally would put it in the
 * wrong record. The id is carried so support can resolve what the client cannot.
 */
/**
 * PurchaseAlreadyOpen: a different purchase is already open in this browser.
 *
 * The open session stays payable until it expires, so starting another one is a
 * decision — "I want two purchases" — and not something a customer should walk
 * into by editing the amount and pressing the same button.
 */
export class PurchaseAlreadyOpen extends Error {
  readonly depositId?: string;

  constructor(depositId?: string) {
    super(
      depositId
        ? `A purchase (${depositId}) is already open in this browser and can ` +
          "still be paid. Resume it, or choose to start a separate purchase " +
          "before buying a different amount."
        : "A purchase attempt from this browser has not been confirmed yet. " +
          "Resume it, or choose to start a separate purchase before buying a " +
          "different amount.",
    );
    this.name = "PurchaseAlreadyOpen";
    this.depositId = depositId;
  }
}

/**
 * PurchaseProtectionUnavailable: this browser cannot remember the attempt.
 *
 * The pre-POST record is the only thing that makes a retry after a reload a
 * REPLAY rather than a second purchase. Private browsing, a full quota or a
 * blocked storage API removes it — so the purchase is refused rather than made
 * without a safeguard the customer has no way to know is missing.
 */
export class PurchaseProtectionUnavailable extends Error {
  constructor() {
    super(
      "This browser cannot save a record of the purchase, so it cannot " +
        "guarantee that retrying would not charge you twice. Nothing has been " +
        "sent. Try a normal (non-private) window, or free up storage.",
    );
    this.name = "PurchaseProtectionUnavailable";
  }
}

export class UnverifiedPurchaseScope extends Error {
  readonly depositId: string;

  constructor(depositId: string) {
    super(
      depositId
        ? "The active organization changed while this purchase was being " +
          "started, so it was not opened. It may exist — quote purchase id " +
          `${depositId} to support rather than starting another one.`
        : // NO ID IS A REAL STATE, not a formatting accident. The answer to the
          // purchase named an organization this app could not reconcile AND was
          // unreadable enough to withhold the id — so there may be a purchase
          // and this browser cannot name it. Saying that plainly, with the time,
          // is the only honest instruction; the alternative was a sentence
          // ending in "quote purchase id  to support".
          "The organization this purchase was being started for could not be " +
          "confirmed, and the billing service's answer did not name the " +
          "purchase. It may exist. Contact support with the time of this " +
          "attempt rather than starting another one.",
    );
    this.name = "UnverifiedPurchaseScope";
    this.depositId = depositId;
  }
}

function withTimeout<T>(work: Promise<T>): Promise<T> {
  let timer: ReturnType<typeof setTimeout>;
  return Promise.race([
    work,
    new Promise<never>((_, reject) => {
      timer = setTimeout(() => reject(new RequestTimeout()), REQUEST_TIMEOUT_MS);
    }),
  ]).finally(() => clearTimeout(timer)) as Promise<T>;
}

// The newest read sequence APPLIED per deposit, and the counter that issues them.
//
// A forced read deliberately starts a second request for a deposit that already
// has one in flight — which reopens the very race single-flighting closed: if
// the older request answers last, a stale `pending` overwrites a fresh
// `charged_back`. Single-flighting alone cannot cover it, because a retry MUST
// be allowed to bypass a hung request. So ordering is enforced where it actually
// matters: at the point a response is written.
let readSequence = 0;
const appliedSequence = new Map<string, number>();

/**
 * claimApply reports whether this response should overwrite what is held.
 *
 * SEQUENCE ORDERS ISSUANCE, NOT OBSERVATION. A forced read issued second can
 * still reach the backend first and come back with the older snapshot, so
 * deciding on sequence alone can discard a `charged_back` in favour of a
 * `pending` that the backend produced earlier. The BACKEND'S OWN `updated_at`
 * is what orders the snapshots; the sequence is the tie-break for rows that
 * carry no usable timestamp.
 */
function claimApply(
  key: string,
  seq: number,
  incoming?: BillingDeposit,
  held?: BillingDeposit,
): boolean {
  const a = timestampOf(incoming);
  const b = timestampOf(held);
  if (a !== null && b !== null) {
    const order = compareTimestamps(a, b);
    if (order !== 0) {
      if (order < 0) return false;
      appliedSequence.set(key, Math.max(appliedSequence.get(key) ?? 0, seq));
      return true;
    }
  }
  if ((appliedSequence.get(key) ?? 0) > seq) return false;
  appliedSequence.set(key, seq);
  return true;
}

/**
 * timestampOf returns a COMPARABLE key for a deposit's `updated_at`.
 *
 * `Date.parse` truncates to whole milliseconds, so two RFC3339 instants inside
 * the same millisecond compare equal and the decision falls back to request
 * order — which is exactly the fallback this function exists to avoid. The
 * fractional digits beyond milliseconds are kept as a second component.
 */
function timestampOf(deposit?: BillingDeposit): [number, string] | null {
  const raw = deposit?.updated_at;
  if (!raw) return null;
  const parsed = Date.parse(raw);
  if (Number.isNaN(parsed)) return null;
  // Everything after the first three fractional digits, padded to a fixed width
  // so a plain string comparison orders it numerically.
  const fraction = /\.(\d+)/.exec(raw)?.[1] ?? "";
  return [parsed, fraction.slice(3).padEnd(9, "0")];
}

/** compareTimestamps orders two keys from `timestampOf`. */
function compareTimestamps(a: [number, string], b: [number, string]): number {
  if (a[0] !== b[0]) return a[0] < b[0] ? -1 : 1;
  if (a[1] === b[1]) return 0;
  return a[1] < b[1] ? -1 : 1;
}

interface DepositRead {
  seq: number;
  promise: Promise<BillingDeposit>;
}

/**
 * readDeposit is the single-flighted read every caller goes through.
 *
 * The key carries the GENERATION as well as the org, so a promise started before
 * an organization switch is never reused after one — the response belongs to the
 * scope the request was issued in, and that scope is gone.
 *
 * `force` starts a NEW request rather than joining: an explicit retry that joins
 * the promise left by a request which hung would do nothing, forever. The caller
 * must gate the write on `claimApply(key, seq)`.
 */
function readDeposit(
  orgId: number,
  generation: number,
  depositId: string,
  force = false,
): DepositRead {
  const key = `${orgId}|${generation}|${depositId}`;
  if (force) depositReads.delete(key);
  const existing = depositReads.get(key);
  if (existing) return { seq: existing.seq, promise: existing.promise };
  const seq = ++readSequence;
  const promise: Promise<BillingDeposit> = withTimeout(
    billingService.getDeposit(orgId, depositId),
  ).finally(() => {
    if (depositReads.get(key)?.promise === promise) depositReads.delete(key);
  });
  const entry = { seq, promise };
  depositReads.set(key, entry);
  return entry;
}

/** depositReadKey mirrors readDeposit's key, for the apply-ordering guard. */
function depositReadKey(orgId: number, generation: number, depositId: string) {
  return `${orgId}|${generation}|${depositId}`;
}

/**
 * actingAs reports whether the gateway would still act as `orgId` right now.
 *
 * THE BILLING STORE'S OWN `orgId` CANNOT ANSWER THIS. `switchOrganization` calls
 * `POST .../set-active` and only then reloads the page, so between the response
 * and the navigation the SERVER is already acting as the new organization while
 * every in-memory store still names the old one. A request issued in that window
 * is scoped to the new org and tagged with the old — which is how one tenant's
 * balance gets written into another's slice, or one tenant's 404 deletes
 * another's local record.
 *
 * `activeOrganizationId` does not change during a switch (the reload is what
 * updates it), so `isSwitching` is the signal that matters.
 */
function actingAs(orgId: number): boolean {
  const org = useOrganizationStore.getState();
  if (org.isSwitching) return false;
  return org.activeOrganizationId === orgId;
}

// The credits read in flight, so a FORCED refresh can chain onto it instead of
// being dropped (which left the checkout return showing a pre-credit balance)
// or racing it (which lets a stale answer land last).
let inFlightCredits: Promise<boolean> | null = null;

// A monotonically increasing token per history sweep.
//
// Identity of the id ARRAY is not enough: a mount/effect replay starts two
// batches over the same array, and the older one then passes an identity check
// and clears "loading" while the newer batch is still outstanding — hiding the
// incomplete-list warning behind a table that looks finished.
let depositBatchToken = 0;

// The same idea for the ACCOUNT'S list, and a SEPARATE counter on purpose.
//
// Sharing `depositBatchToken` was subtly wrong: a list read that fails hands off
// to the per-id sweep, and that sweep takes a token of its own — so a second,
// forced list read already in flight would find the counter moved and discard
// its own successful answer, leaving the screen on the fallback with an error
// banner over a list that had in fact just been read.
//
// An organization switch does not need to touch this one: every list attempt is
// already gated on the slice's GENERATION, which a switch changes.
let depositListToken = 0;

// Ownership of the OUTCOME of a "load more", distinct again from both tokens
// above.
//
// The flag alone cannot carry it: a page-two request for cursor A can still be
// in flight when a forced first-page reload installs cursor B and clears the
// flag, and a page-two for B then sets it again. When A finally settles, "clear
// the flag and go" clears state that now belongs to B — re-enabling the control
// while B is still running, which invites a duplicate request. So every "load
// more" takes a token, a settled first page revokes all of them, and a request
// that finds its token stale walks away WITHOUT touching anything: the state it
// would touch is somebody else's.
let depositPageToken = 0;

// The list read in flight, so an ORDINARY caller joins it instead of racing it.
//
// A token alone is not single-flighting, and the difference is not academic.
// The screen's effect can run twice over the same slice — a StrictMode double
// invoke, a re-render that changes one of its dependencies — and both calls
// would issue, because `depositsListed` is still false while the first is
// outstanding. The token then makes the LATER one win, so a first response that
// succeeded is discarded in favour of a second that may fail, and a transient
// failure moves the screen to the local-record fallback while a perfectly good
// list is sitting in a resolved promise nobody read.
//
// A FORCED read still supersedes: the retry button has to be able to bypass a
// read that hung, which is the same reasoning `loadDeposit` uses for `force`.
let inFlightDepositList: { key: string; promise: Promise<void> } | null = null;

const emptyForOrg = (orgId: number, generation: number) => ({
  orgId,
  generation,
  credits: null,
  creditsLoaded: false,
  creditsFresh: false,
  isLoading: false,
  lastCheckedAt: null,
  lastError: null,
  rememberedDepositIds: readRememberedIds(orgId),
  deposits: {},
  depositOrder: [],
  depositsCursor: null,
  depositsListError: null,
  depositsListed: false,
  depositsPaging: false,
  depositsPagingError: null,
  unreadableDepositIds: [],
  depositsLoading: false,
  depositsLoaded: false,
  isDepositing: false,
  depositError: null,
  pendingPurchase: currentPending(orgId),
  pendingPurchaseUnsaved: false,
  unverifiedPurchase: readUnverified(),
});

export const useBillingStore = create<BillingState>((set, get) => ({
  orgId: null,
  generation: 0,
  credits: null,
  creditsLoaded: false,
  creditsFresh: false,
  isLoading: false,
  lastCheckedAt: null,
  lastError: null,
  rememberedDepositIds: [],
  deposits: {},
  depositOrder: [],
  depositsCursor: null,
  depositsListError: null,
  depositsListed: false,
  depositsPaging: false,
  depositsPagingError: null,
  unreadableDepositIds: [],
  depositsLoading: false,
  depositsLoaded: false,
  isDepositing: false,
  depositError: null,
  pendingPurchase: null,
  pendingPurchaseUnsaved: false,
  unverifiedPurchase: readUnverified(),

  async fetchCredits(orgId, force = false) {
    // NOTHING IS ISSUED FOR AN ORGANIZATION THE GATEWAY IS NO LONGER ACTING AS.
    if (!actingAs(orgId)) return false;
    const state = get();
    if (state.orgId !== orgId) {
      // A DIFFERENT TENANT. Everything held is about somebody else, so it goes
      // — including the error, which would otherwise explain a refusal the new
      // org never received, and the in-flight reads, whose responses belong to
      // a scope that no longer exists.
      depositReads.clear();
      depositBatchToken++;
      set(emptyForOrg(orgId, state.generation + 1));
    } else if (state.isLoading) {
      // A FORCED READ IS NOT A DUPLICATE OF THE ONE ALREADY RUNNING. Dropping it
      // here is how the checkout return showed "Credit added" beside the balance
      // as it was BEFORE the credit: the mount's ordinary read had already
      // started, the forced one was swallowed, and nothing re-read afterwards.
      //
      // It CHAINS onto the current read rather than racing it. Two concurrent
      // reads can answer out of order, and the stale one landing last is the
      // very failure this is meant to prevent.
      if (!force) return false;
      // BOUNDED. A read that never settles would otherwise make every forced
      // refresh behind it wait forever.
      if (inFlightCredits) await withTimeout(inFlightCredits).catch(() => {});
      if (get().orgId !== orgId || !actingAs(orgId)) return false;
      return get().fetchCredits(orgId, true);
    } else if (
      !force &&
      state.lastCheckedAt &&
      Date.now() - state.lastCheckedAt < CACHE_TTL_MS
    ) {
      // Served from the cache. It is fresh by this store's own definition, and
      // only if the last read actually produced a balance.
      return state.credits !== null && state.lastError == null;
    }
    const gen = get().generation;
    set({ isLoading: true, lastError: null });
    const run = (async (): Promise<boolean> => {
      try {
        const credits = await withTimeout(billingService.getCredits(orgId));
        // THE SLICE MAY HAVE MOVED ON WHILE THIS WAS IN FLIGHT. Applying it now
        // would paint one org's balance onto another's screen, or an older read
        // over a newer one after an A → B → A round trip — or, if the tenant
        // switch is mid-flight, one org's balance read under another's scope.
        //
        // THE LOADING FLAG IS STILL CLEARED for an unchanged slice. Leaving it
        // set stranded the screen on a spinner when a switch FAILED: nothing
        // re-triggered the effects and nothing was in flight to finish.
        if (!current(get(), orgId, gen)) return false;
        if (!actingAs(orgId)) {
          set({ isLoading: false });
          return false;
        }
        set({
          credits,
          creditsLoaded: true,
          creditsFresh: true,
          isLoading: false,
          lastCheckedAt: Date.now(),
        });
        return true;
      } catch (err) {
        if (!current(get(), orgId, gen)) return false;
        if (!actingAs(orgId)) {
          set({ isLoading: false });
          return false;
        }
        // THE ERROR IS KEPT WHOLE, not flattened to a message. A billing refusal
        // carries the code and the top-up pointer that make it actionable, and a
        // store that stored only `err.message` would throw both away before the
        // component that needs them ever saw them.
        //
        // The previously-read credits are KEPT too: a failed refresh does not
        // make the last known balance untrue, and blanking the card would
        // replace a slightly stale figure with no figure at all.
        set({
          creditsLoaded: true,
          // The figures held are now OLD. `lastError` is cleared when the next
          // read starts; this is not, so a retry in flight cannot make a stale
          // balance look current again.
          creditsFresh: false,
          isLoading: false,
          lastCheckedAt: Date.now(),
          lastError: err,
        });
        return false;
      }
    })();
    inFlightCredits = run;
    try {
      return await run;
    } finally {
      if (inFlightCredits === run) inFlightCredits = null;
    }
  },

  startDeposit(orgId, amount, currency, options) {
    // A PURCHASE IS THE ONE CALL THAT MUST NEVER LAND IN THE WRONG TENANT'S
    // WALLET. If the gateway is no longer acting as this organization — or is
    // mid-switch, where the server has already moved and every in-memory store
    // still says otherwise — nothing is sent.
    if (!actingAs(orgId)) {
      return Promise.reject(
        new Error(
          "The active organization changed, so this purchase was not started. " +
            "Nothing has been charged.",
        ),
      );
    }
    const key = intentKey(orgId, amount, currency);

    // SINGLE-FLIGHT THE SAME INTENT ONLY. A double click, two mounted forms or
    // a StrictMode double-invoke join one request; a caller who switched org or
    // amount does NOT, because handing them somebody else's checkout URL would
    // send them to another organization's payment page.
    if (inFlight && inFlight.intent === key) return inFlight.promise;
    if (inFlight) {
      return Promise.reject(
        new Error(
          "Another purchase is already being started. Wait for it to finish " +
            "before starting a different one.",
        ),
      );
    }

    // THE FLAG IS SET AND CLEARED UNDER THE SAME CONDITION. Setting it
    // unconditionally while clearing it only for a matching slice left the form
    // spinning forever whenever the two disagreed.
    const owns = () => get().orgId === orgId;
    if (owns()) set({ isDepositing: true, depositError: null });

    // EVERYTHING FROM HERE IS ONE TRANSITION, ACROSS TABS. Two tabs could
    // otherwise both read no open purchase, mint different keys and create two
    // payable sessions — each one individually correct.
    const promise = withPurchaseLock(async () => {
      try {
        return await runPurchase();
      } finally {
        // EVERY EXIT CLEARS THE SLOT, including the refusals raised before the
        // request is issued. Leaving it set made the next attempt fail with
        // "another purchase is already being started" — forever.
        inFlight = null;
        if (owns()) set({ isDepositing: false });
      }
    });
    inFlight = { intent: key, promise };
    return promise;

    async function runPurchase(): Promise<BillingDepositCreated> {
      // RECHECKED INSIDE THE LOCK. The check before acquiring it can be
      // arbitrarily stale — another tab may have held the lock while the
      // organization switched underneath — and the POST would then fund the
      // organization the server had moved to.
      if (!actingAs(orgId)) {
        throw new Error(
          "The active organization changed, so this purchase was not started. " +
            "Nothing has been charged.",
        );
      }

      // A PURCHASE NOBODY CAN ATTRIBUTE BLOCKS THE WHOLE BROWSER. The tenant
      // switch that caused it means the deposit may belong to either
      // organization, so a block filed under one of them let the reload land in
      // the other and buy again.
      const unverified = readUnverified();
      if (unverified) throw new UnverifiedPurchaseScope(unverified.depositId);

      // ONE KEY PER INTENT, REUSED ACROSS RETRIES, and the intent is the
      // CANONICAL amount — `25` and `25.00` are the same purchase, and treating
      // them as different is how a retry through the preset button becomes a
      // second charge.
      //
      // THE OPEN SESSION OUTRANKS THE IN-MEMORY MAP, because it survives the
      // navigation to the payment provider and back. A customer who cancelled
      // and clicked again used to mint a fresh key here — a second payable
      // session for the same intent, and a double charge if they later went
      // back and finished the first one.
      // TWO DIFFERENT OPEN PURCHASES, one in memory and one in storage. This
      // tab's write failed to persist while another tab opened its own; neither
      // may be discarded, so nothing new starts until somebody resolves it.
      const conflict = pendingConflict(orgId);
      if (conflict) throw new PurchaseAlreadyOpen(conflict.depositId);

      const open = currentPending(orgId);

      // A DIFFERENT INTENT WHILE ONE IS OPEN IS REFUSED. Replaying only on an
      // exact intent match meant editing the amount and pressing the same
      // button opened a SECOND payable session — walking straight past the
      // "start a separate purchase" decision the customer was supposed to make.
      // INDEPENDENTLY OF THE GLOBAL MARKER. If that marker was lost — a storage
      // failure, another tab's cleanup — the record itself still says this
      // purchase cannot be attributed, and replaying it would open a checkout
      // for an organization nobody can name.
      if (open?.scopeUnverified) {
        throw new UnverifiedPurchaseScope(open.depositId ?? "");
      }

      if (open && open.intent !== key) throw new PurchaseAlreadyOpen(open.depositId);

      const wireAmount = canonicalAmount(amount);
      let opKey = open ? open.opKey : outstandingKeys.get(key);
      let persisted = Boolean(open);
      if (!opKey) {
        opKey = newClientOperationKey();
        outstandingKeys.set(key, opKey);
        // WRITTEN DOWN BEFORE THE REQUEST, without a deposit id: from here on
        // the attempt is UNCERTAIN, and a timeout, a closed laptop or a reload
        // must not lose the key. Recovering it is what turns the next attempt
        // into a replay instead of a second purchase.
        persisted = writePending(orgId, {
          intent: key,
          opKey,
          amount: wireAmount,
          currency,
          startedAt: new Date().toISOString(),
        });
        // WITHOUT THAT RECORD THERE IS NO PROTECTION ACROSS A RELOAD, and the
        // customer would find out only by being charged twice. Nothing is sent:
        // refusing to sell in a browser that cannot remember the attempt is a
        // worse experience and a much better outcome.
        if (!persisted) {
          outstandingKeys.delete(key);
          memoryPending.delete(orgId);
          if (owns()) set({ pendingPurchase: null, pendingPurchaseUnsaved: true });
          throw new PurchaseProtectionUnavailable();
        }
      }

      // The key is re-bound as a const because the block below reads it from a
      // closure, and TypeScript's narrowing of a captured `let` does not follow
      // it in there — the value is settled by this point either way.
      const operationKey = opKey;

      // BLOCKED FOR THE WHOLE BROWSER, with the id. The deposit may belong to
      // either organization, so a block filed under one of them let the reload
      // land in the other and buy again.
      //
      // Factored out because there are now TWO ways to arrive here: the switch
      // this client noticed itself, and the gateway telling us outright that it
      // scoped the purchase to somebody else.
      const blockUnattributable = (depositId: string): never => {
        const blocked = writeUnverified({
          depositId,
          orgId,
          opKey: operationKey,
        });
        outstandingKeys.delete(key);
        if (blocked) {
          writePending(orgId, {
            intent: key,
            opKey: operationKey,
            depositId,
            amount: wireAmount,
            currency,
            startedAt: open?.startedAt || new Date().toISOString(),
            scopeUnverified: true,
          });
        } else {
          // The block could not be written down. A REPLAYABLE record left in
          // storage would then survive the reload while the block did not —
          // the worst combination — so the record is removed instead. The
          // purchase is not lost: its id is on the error the caller renders.
          writePending(orgId, null);
          memoryTombstones.set(orgId, operationKey);
        }
        if (owns()) {
          set({
            pendingPurchase: currentPending(orgId),
            pendingPurchaseUnsaved: !blocked,
            unverifiedPurchase: readUnverified(),
          });
        }
        throw new UnverifiedPurchaseScope(depositId);
      };

      try {
        // BOUNDED, like every other call. A POST that never settles left
        // `inFlight` and `isDepositing` set forever: the same intent retried
        // joined a dead promise and every other purchase was refused. The
        // operation key survives the timeout, so the retry replays.
        //
        // `attributed` is the gateway's own answer to "whose purchase is this",
        // read off the response rather than inferred from state this client does
        // not own. It stays FALSE when the header is absent, which is what an
        // older gateway sends — so nothing below changes behaviour for those
        // deployments.
        let attributed = false;
        let created: BillingDepositCreated;
        try {
          created = await withTimeout(
            billingService.createDeposit(
              orgId,
              {
                client_operation_key: opKey,
                amount: wireAmount,
                currency,
                // The card-entry half rides along WITHOUT touching the key: the
                // intent is the money, not the card. `undefined` fields are
                // dropped by JSON.stringify, so a checkout-mode request is
                // byte-for-byte what it was before D2.
                mode: options?.mode,
                payment_method_id: options?.paymentMethodId,
                save_payment_method: options?.savePaymentMethod,
                reviewed_quote_id: options?.reviewedQuoteId,
              },
              (scope) => {
                attributed = scope.attributed;
              },
            ),
          );
        } catch (err) {
          // THIS CLIENT CANNOT SAY WHOSE PURCHASE THAT WAS — either because the
          // gateway named another tenant, or because it named one in a form this
          // app could not read. Both are `BillingScopeError`, and both mean the
          // same thing here: a POST went out and nothing on the way back
          // established that its effect belongs to `orgId`.
          //
          // WHETHER A PURCHASE EXISTS IS A SEPARATE QUESTION, and it is decided
          // by the STATUS, never by the presence of an id. The scope check runs
          // on every response, refusals included, so the error alone proves
          // nothing — and the tempting shortcut, "block only when the body named
          // a deposit", is wrong in the most expensive direction: a 2xx whose
          // body was truncated or unparseable created a purchase for a tenant
          // nobody here can name AND withheld its id, which is precisely the
          // case that must not pass silently.
          if (err instanceof BillingScopeError) {
            // THE STATUS DECIDES, NEVER THE PRESENCE OF AN ID. A definitive
            // refusal (400/401/403/404/422) declined the request outright under
            // whichever tenant processed it, so no purchase exists anywhere —
            // including when the refusal body happens to name a deposit id,
            // which on a refusal is a reference, not a creation. Blocking on the
            // id's presence would wedge the whole browser over a purchase that
            // provably was not made.
            //
            // Everything else — a 2xx, a 5xx, an unreadable body — leaves the
            // question open, and an open question about a purchase in another
            // tenant is exactly what the browser-wide block is for. It is filed
            // with the id when the body carried one and WITHOUT one when it did
            // not: a block naming no purchase is poor to read, and a purchase
            // nobody knows to chase is worse.
            if (!definitivelyNotCreated(err)) {
              blockUnattributable(depositIdOf(err.body));
            }
            // A definitive refusal falls through to the ordinary catch below,
            // which clears the operation key — rightly: nothing was created
            // anywhere, and holding the key would only block correcting the
            // amount. Everything else was blocked above, and the block is what
            // stops a second purchase.
          }
          throw err;
        }

        // WHICH ORGANIZATION WAS THIS CREATED FOR? If a tenant switch started
        // while the POST was in flight, the gateway may have processed
        // `set-active` first — so the purchase belongs to an organization this
        // client cannot name. It is not filed anywhere and not opened; the
        // caller is told, with the id, so support can resolve it.
        //
        // UNLESS THE ANSWER NAMED THE TENANT ITSELF. `attributed` means the
        // gateway asserted, on this very response, that it scoped the purchase
        // to `orgId` — which is a fact about the deposit, where `actingAs` is
        // only this client's belief about a server-side value that may have
        // moved since. When the response settles the question there is nothing
        // left to be unsure about, so no block is filed: that machinery exists
        // precisely because nothing could confirm a purchase's tenant after the
        // fact, and now something can.
        if (!attributed && !actingAs(orgId)) {
          blockUnattributable(created.deposit_id);
        }

        // The purchase exists. The intent is no longer UNCERTAIN — but it is
        // not finished either: the session is payable until the provider says
        // otherwise, so it is written down rather than forgotten.
        outstandingKeys.delete(key);
        const pending: PendingPurchase = {
          intent: key,
          opKey,
          depositId: created.deposit_id,
          amount: wireAmount,
          currency,
          startedAt: open?.startedAt || new Date().toISOString(),
        };
        persisted = writePending(orgId, pending) || persisted;
        // REMEMBERED UNDER ITS OWN ORG, active or not. A user who switched
        // tabs mid-checkout must not lose the record of a purchase they made.
        const ids = rememberInStorage(orgId, created.deposit_id);
        if (owns()) {
          set({
            rememberedDepositIds: ids,
            pendingPurchase: pending,
            pendingPurchaseUnsaved: !persisted,
          });
        }
        // The deposit itself is NOT stored here. What `createDeposit` answers is
        // the checkout session, and the purchase has not happened yet — storing
        // it as a deposit row would show the customer a purchase before they
        // have paid for one.
        return created;
      } catch (err) {
        // A DEFINITIVE REFUSAL PROVES NOTHING WAS CREATED, so holding the key
        // is wrong twice over: it tells the customer their purchase "may
        // exist", and it blocks them from correcting the amount and trying
        // again. Only an AMBIGUOUS failure — a timeout, a dropped connection,
        // a 5xx — leaves the question open, and that is what the retained key
        // is for.
        if (
          definitivelyNotCreated(err) &&
          !(err instanceof UnverifiedPurchaseScope)
        ) {
          outstandingKeys.delete(key);
          writePending(orgId, null);
        }
        if (owns()) {
          set({
            depositError: err,
            pendingPurchase: currentPending(orgId),
            pendingPurchaseUnsaved: !persisted,
          });
        }
        throw err;
      }
    }
  },

  async loadDeposit(orgId, depositId, force = false) {
    if (!actingAs(orgId)) return;
    const gen = get().generation;
    // ONE READ PER DEPOSIT AT A TIME. The checkout landing and the history
    // sweep both ask for the same id, and two answers can arrive out of order —
    // the stale `pending` overwriting the fresh `charged_back` is the direction
    // that reassures wrongly.
    const readKey = depositReadKey(orgId, gen, depositId);
    const { seq, promise } = readDeposit(orgId, gen, depositId, force);
    try {
      const deposit = await promise;
      if (!current(get(), orgId, gen) || !actingAs(orgId)) return;
      // A FORCED RETRY RUNS ALONGSIDE THE READ IT BYPASSED, so the two can
      // answer out of order. Only the newest answer is written — otherwise a
      // stale `pending` replaces a fresh `charged_back`.
      if (!claimApply(readKey, seq, deposit, get().deposits[deposit.deposit_id])) {
        return;
      }
      set((state) => ({
        ...state,
        deposits: { ...state.deposits, [deposit.deposit_id]: deposit },
        unreadableDepositIds: state.unreadableDepositIds.filter((id) => id !== depositId),
      }));
      // The session record is closed OUTSIDE the reducer, under the purchase
      // lock: read-then-clear as two separate steps let another tab replace the
      // record in between.
      await settleTerminal(orgId, deposit, set, () => get().orgId === orgId);
    } catch (err) {
      if (!current(get(), orgId, gen) || !actingAs(orgId)) return;
      if (!claimApply(readKey, seq)) return;
      const status = (err as { status?: number } | null)?.status;
      if (status === 404) {
        // A deposit this browser remembers but the backend does not have is a
        // stale local entry — the ONLY failure that authorises forgetting it.
        // It leaves the account's own list too: a row the service listed and
        // then answered 404 for is one it no longer has, and keeping a
        // placeholder in the order would render an empty line forever.
        const ids = get().rememberedDepositIds.filter((id) => id !== depositId);
        writeRememberedIds(orgId, ids);
        set((state) => ({
          ...state,
          rememberedDepositIds: ids,
          depositOrder: state.depositOrder.filter((id) => id !== depositId),
          unreadableDepositIds: state.unreadableDepositIds.filter(
            (id) => id !== depositId,
          ),
        }));
        return;
      }
      // A 403 or a 503 says nothing about whether the purchase exists. It is
      // KEPT and RECORDED as unreadable, so the history can say it is
      // incomplete instead of quietly presenting itself as the whole truth.
      set((state) => ({
        ...state,
        unreadableDepositIds: state.unreadableDepositIds.includes(depositId)
          ? state.unreadableDepositIds
          : [...state.unreadableDepositIds, depositId],
      }));
    }
  },

  async adoptDeposit(orgId, depositId) {
    if (!actingAs(orgId)) return null;
    const gen = get().generation;
    const readKey = depositReadKey(orgId, gen, depositId);
    const { seq, promise } = readDeposit(orgId, gen, depositId);
    let deposit: BillingDeposit;
    try {
      deposit = await promise;
    } catch {
      // NOTHING IS WRITTEN. An id off the address bar that this organization
      // cannot read is not this organization's purchase — or not readable right
      // now — and either way filing it here would put another tenant's purchase
      // into this one's local record, permanently.
      return null;
    }
    if (!current(get(), orgId, gen) || !actingAs(orgId)) return null;
    // WHEN A NEWER SNAPSHOT IS ALREADY HELD, THAT is what the caller gets. The
    // landing banner must render the accepted answer, not the one this call
    // happened to receive — returning the rejected older row would put the
    // superseded outcome on screen beside the newer one in the list.
    const held = get().deposits[deposit.deposit_id];
    if (!claimApply(readKey, seq, deposit, held)) return held ?? deposit;
    const ids = rememberInStorage(orgId, deposit.deposit_id);
    set((state) => ({
      ...state,
      rememberedDepositIds: ids,
      deposits: { ...state.deposits, [deposit.deposit_id]: deposit },
      unreadableDepositIds: state.unreadableDepositIds.filter(
        (id) => id !== deposit.deposit_id,
      ),
    }));
    await settleTerminal(orgId, deposit, set, () => get().orgId === orgId);
    return deposit;
  },

  loadDeposits(orgId, options) {
    if (!actingAs(orgId)) {
      // Not this organization's moment — but the flag is still cleared, so a
      // switch that FAILS leaves a screen that can retry rather than a spinner
      // nothing will ever finish.
      if (get().orgId === orgId) set({ depositsLoading: false });
      return Promise.resolve();
    }
    const gen = get().generation;
    if (!current(get(), orgId, gen)) return Promise.resolve();
    // ONE LIST READ PER SLICE unless asked again. The screen's effect re-runs on
    // several dependencies; re-listing on each would put a request on the
    // gateway for every render that touched the organization id.
    //
    // A slice whose last list read FAILED is not "already loaded": the retry
    // button has to be able to try again without `force`.
    const held = get();
    if (!options?.force && held.depositsListed && held.depositsListError == null) {
      return Promise.resolve();
    }

    // AN ORDINARY CALLER JOINS THE READ IN FLIGHT rather than starting a second.
    // `depositsListed` is still false while the first is outstanding, so the
    // check above does not catch a duplicate — and two reads that both issue let
    // the token discard whichever answered first, which is how a successful list
    // gets replaced by a transient failure and the screen drops to its fallback.
    const flightKey = `${orgId}|${gen}`;
    if (!options?.force && inFlightDepositList?.key === flightKey) {
      return inFlightDepositList.promise;
    }

    const run = runList();
    const entry = { key: flightKey, promise: run };
    inFlightDepositList = entry;
    return run.finally(() => {
      if (inFlightDepositList === entry) inFlightDepositList = null;
    });

    async function runList(): Promise<void> {
    const token = ++depositListToken;
    // The sequence is taken at ISSUE time and applied to every row on the page,
    // so a page that overtakes a single-deposit read is ordered against it by
    // the same rule everything else here uses — the backend's own `updated_at`
    // first, issue order only as the tie-break.
    const seq = ++readSequence;
    set({ depositsLoading: true });
    try {
      const page = await withTimeout(
        billingService.listDeposits(orgId, { limit: DEPOSIT_PAGE_SIZE }),
      );
      if (!current(get(), orgId, gen) || token !== depositListToken) return;
      if (!actingAs(orgId)) {
        set({ depositsLoading: false });
        return;
      }
      // A SETTLED FIRST PAGE REVOKES EVERY OUTSTANDING "LOAD MORE". Whatever
      // page-two request is still in flight is answering a list this replaces,
      // and it must neither splice its rows in nor touch the flags a future
      // page request will own.
      depositPageToken++;
      applyDepositPage(orgId, gen, seq, page, false, set, get);
      // A terminal purchase in the account's own list closes the open session
      // record, exactly as a single read does. Without it a customer who paid on
      // another device came back to a browser still guarding a session the
      // provider had already settled.
      await settleListedTerminals(orgId, page, set, get);
      return;
    } catch (err) {
      if (!current(get(), orgId, gen) || token !== depositListToken) return;
      if (!actingAs(orgId)) {
        set({ depositsLoading: false });
        return;
      }
      // A LIST THAT COULD NOT BE READ IS NOT AN EMPTY HISTORY, and the error is
      // kept WHOLE so the screen can render the refusal's own code rather than
      // "no purchases". This is the single most important distinction on this
      // screen: the endpoint exists so a customer can rule out "you never took
      // my money", and answering that question with silence would be worse than
      // not having it.
      //
      // The revocation happens on THIS path too: the cursor is being nulled, so
      // an in-flight "load more" is answering a list that no longer exists, and
      // its flag is cleared here rather than left for it to settle.
      depositPageToken++;
      set({
        depositsListError: err,
        depositsListed: true,
        depositsCursor: null,
        // A fresh attempt at the whole list supersedes whatever the last "load
        // more" did or did not manage.
        depositsPagingError: null,
        depositsPaging: false,
        depositsLoading: false,
      });
    }
    // THE LOCAL RECORD IS THE FALLBACK, NOT A SUPPLEMENT. It runs only on the
    // failure path, and the screen labels what it produces as this browser's own
    // note rather than the account's history — see the doctrine at the top of
    // this file.
    await get().loadRememberedDeposits(orgId, options);
    }
  },

  async loadMoreDeposits(orgId) {
    if (!actingAs(orgId)) return;
    const gen = get().generation;
    const state = get();
    if (!current(state, orgId, gen)) return;
    const cursor = state.depositsCursor;
    // NO CURSOR MEANS THE END, not "try and see". The service publishes `next`
    // only for a page that came back full, so its absence is an answer.
    if (!cursor || state.depositsPaging || state.depositsLoading) return;

    const seq = ++readSequence;
    // OWNERSHIP IS TAKEN UP FRONT, and every settle path below checks it first.
    // "Is my cursor still the one held" is not enough: a request that finds its
    // cursor stale still used to clear the paging flag on the way out, and that
    // flag may by then belong to a NEWER page request started after a reload —
    // clearing it re-enables the control mid-request and invites a duplicate.
    // A stale token walks away touching NOTHING.
    const pageToken = ++depositPageToken;
    set({ depositsPaging: true, depositsPagingError: null });
    try {
      const page = await withTimeout(
        billingService.listDeposits(orgId, {
          limit: DEPOSIT_PAGE_SIZE,
          before: cursor.before,
          beforeId: cursor.before_id,
        }),
      );
      // A settled first page revokes every outstanding page token, so a page
      // answering a replaced list — the "page 2 of the old list under page 1 of
      // the new one" splice — is stale here whether it succeeded or not.
      if (pageToken !== depositPageToken) return;
      if (!current(get(), orgId, gen)) return;
      if (!actingAs(orgId)) {
        set({ depositsPaging: false });
        return;
      }
      applyDepositPage(orgId, gen, seq, page, true, set, get);
      await settleListedTerminals(orgId, page, set, get);
    } catch (err) {
      // The failure of a superseded request is about a page nobody asked for:
      // writing it would put "earlier purchases could not be loaded" over a
      // history that has since been reloaded successfully, and touching the
      // flag would release a control a newer request is holding.
      if (pageToken !== depositPageToken) return;
      if (!current(get(), orgId, gen)) return;
      // THE PAGES ALREADY LOADED STAY, AND SO DOES THE FACT THAT THEY CAME FROM
      // THE ACCOUNT. They were read successfully and are still true; only the
      // attempt to reach further back failed. Recording this as a LIST failure
      // would send the screen to its local-record fallback and replace the
      // account's history with whatever this browser remembered — losing the
      // pages the customer was already looking at. The cursor is KEPT so the
      // control can be pressed again.
      set({ depositsPaging: false, depositsPagingError: err });
    }
  },

  async loadRememberedDeposits(orgId, options) {
    if (!actingAs(orgId)) {
      // Not this organization's moment — but the flag is still cleared, so a
      // switch that FAILS leaves a screen that can retry rather than a spinner
      // nothing will ever finish.
      if (get().orgId === orgId) set({ depositsLoading: false });
      return;
    }
    const gen = get().generation;
    if (!current(get(), orgId, gen)) return;
    // A MONOTONIC TOKEN, not the identity of the id array. Two batches started
    // over the SAME array both pass an identity check, and the older one then
    // clears "loading" while the newer is still outstanding.
    const token = ++depositBatchToken;
    const ids = get().rememberedDepositIds;
    if (ids.length === 0) {
      set({ depositsLoading: false, depositsLoaded: true, unreadableDepositIds: [] });
      return;
    }

    // THE STALE MARKS SURVIVE THE RETRY, and each one is cleared only by its
    // own successful read. Wiping them all at the start turned every
    // known-unreadable row green again for the duration of the request — the
    // reassuring answer, shown precisely while nobody could confirm it.
    set((state) => ({
      ...state,
      depositsLoading: true,
      unreadableDepositIds: state.unreadableDepositIds.filter((id) =>
        ids.includes(id),
      ),
    }));
    // Sequential rather than parallel: this is a support-grade list bounded at
    // MAX_REMEMBERED_DEPOSITS, and firing twenty-five requests at the gateway
    // to render a table nobody is waiting on is not a trade worth making.
    for (const id of ids) {
      if (!current(get(), orgId, gen) || token !== depositBatchToken) return;
      if (!actingAs(orgId)) {
        set({ depositsLoading: false });
        return;
      }
      // AN EXPLICIT RETRY STARTS A NEW REQUEST. Joining the entry left by a
      // read that hung is how a "Try again" button does nothing forever.
      await get().loadDeposit(orgId, id, options?.force);
    }
    // ONLY THE NEWEST BATCH MAY SETTLE THE FLAGS.
    if (!current(get(), orgId, gen) || token !== depositBatchToken) return;
    set({ depositsLoading: false, depositsLoaded: true });
  },

  rememberDeposit(orgId, depositId) {
    const ids = rememberInStorage(orgId, depositId);
    if (get().orgId === orgId) set({ rememberedDepositIds: ids });
  },

  async forgetPendingPurchase(orgId, opKey) {
    // UNDER THE SAME LOCK as a purchase. Abandoning outside it let this tab
    // decide "nothing is open" while another tab was midway through writing a
    // session that very much was.
    await withPurchaseLock(async () => {
      // THE RECORD THE CUSTOMER WAS SHOWN, named by the caller. Re-deriving it
      // here read whatever was current when the lock was finally acquired,
      // which can be a session another tab opened in between — so the click
      // discarded a purchase nobody had looked at and left the displayed one
      // untouched.
      const stored = readPending(orgId);
      const mem = memoryPending.get(orgId);
      const target =
        stored?.opKey === opKey ? stored : mem?.opKey === opKey ? mem : null;
      if (!target) return;

      // The intent's key goes too — otherwise "start a separate purchase" would
      // replay the very session it was meant to leave behind.
      outstandingKeys.delete(target.intent);
      // The tombstone NAMES the record it removed, so a session another tab
      // writes afterwards is still seen.
      memoryTombstones.set(orgId, opKey);

      if (stored?.opKey === opKey) clearStoredPending(orgId);
      if (mem?.opKey === opKey) memoryPending.delete(orgId);

      if (get().orgId === orgId) {
        // Whatever remains — an uncertain attempt this tab still holds — keeps
        // guarding. It was never the record being abandoned.
        set({
          pendingPurchase: currentPending(orgId),
          pendingPurchaseUnsaved: false,
        });
      }
    });
  },

  async acknowledgeUnverifiedPurchase(depositId) {
    // A DEDICATED ACKNOWLEDGEMENT, tied to the id the customer was shown.
    // Folding it into "start a separate purchase" meant abandoning an ordinary
    // session in one organization silently released a block about a purchase in
    // a possibly different one — which the customer never saw.
    await withPurchaseLock(async () => {
      // RE-READ UNDER THE LOCK. Another tab may have acknowledged the id this
      // one was showing and recorded a NEWER block since; removing the entry on
      // the strength of the stale id would delete the protection for the newer
      // one.
      const stored = storedUnverified();
      const blocked = stored ?? memoryUnverified;
      if (!blocked || blocked.depositId !== depositId) {
        // The id shown here is no longer the browser's block. Only this tab's
        // stale copy is dropped.
        if (!stored && memoryUnverified?.depositId === depositId) {
          memoryUnverified = null;
        }
        return;
      }
      // THE RECORD FIRST, THEN THE BLOCK. Releasing the block and then failing
      // to remove its record left an operation key whose organization was never
      // established sitting in storage, replayable — the flag that would have
      // stopped it is exactly the write that may have failed, so it cannot be
      // the thing the removal is conditioned on.
      const sourceOrg = blocked.orgId ?? get().orgId;
      let recordCleared = true;
      if (sourceOrg !== null && sourceOrg !== undefined && blocked.opKey) {
        const stored = readPending(sourceOrg);
        const mem = memoryPending.get(sourceOrg);
        const target =
          stored?.opKey === blocked.opKey
            ? stored
            : mem?.opKey === blocked.opKey
              ? mem
              : null;
        if (target) {
          outstandingKeys.delete(target.intent);
          memoryTombstones.set(sourceOrg, blocked.opKey);
          if (stored?.opKey === blocked.opKey) clearStoredPending(sourceOrg);
          if (mem?.opKey === blocked.opKey) memoryPending.delete(sourceOrg);
          recordCleared = readPending(sourceOrg)?.opKey !== blocked.opKey;
        }
        if (get().orgId === sourceOrg) {
          set({
            pendingPurchase: currentPending(sourceOrg),
            pendingPurchaseUnsaved: false,
          });
        }
      }

      // THE BLOCK STAYS unless its record is genuinely gone. Releasing it over
      // a record still sitting in storage would hand back a replayable key for
      // a purchase nobody can attribute.
      if (!recordCleared) return;
      writeUnverified(null);
      set({ unverifiedPurchase: null });
    });
  },

  reset() {
    outstandingKeys.clear();
    memoryPending.clear();
    memoryTombstones.clear();
    memoryUnverified = null;
    inFlight = null;
    inFlightCredits = null;
    depositReads.clear();
    depositBatchToken++;
    depositListToken++;
    depositPageToken++;
    inFlightDepositList = null;
    set((state) => ({
      orgId: null,
      generation: state.generation + 1,
      credits: null,
      creditsLoaded: false,
      creditsFresh: false,
      isLoading: false,
      lastCheckedAt: null,
      lastError: null,
      rememberedDepositIds: [],
      deposits: {},
      depositOrder: [],
      depositsCursor: null,
      depositsListError: null,
      depositsListed: false,
      depositsPaging: false,
      depositsPagingError: null,
      unreadableDepositIds: [],
      depositsLoading: false,
      depositsLoaded: false,
      isDepositing: false,
      depositError: null,
      pendingPurchase: null,
      pendingPurchaseUnsaved: false,
      // THE BROWSER-WIDE BLOCK SURVIVES A RESET, because it survives a reload:
      // it lives in storage, and nulling it here would model the one situation
      // it exists to prevent — a fresh page that has forgotten it.
      unverifiedPurchase: readUnverified(),
    }));
  },
}));

type BillingSet = (
  patch: Partial<BillingState> | ((state: BillingState) => Partial<BillingState>),
) => void;
type BillingGet = () => BillingState;

/**
 * applyDepositPage writes one page of the ACCOUNT'S history into the slice.
 *
 * TWO THINGS IT DOES NOT DO, both deliberate:
 *
 * It does not blindly overwrite a held row. A page read is one more snapshot
 * among several — the checkout landing reads the same deposit by id at the same
 * moment — and a page issued first can answer last with the older state. Every
 * row goes through `claimApply`, so ordering is the backend's `updated_at` and
 * only then issue order, which is the same rule the single reads follow. Without
 * it a fresh `charged_back` from the landing could be replaced by a `pending`
 * the list had produced earlier: the direction that reassures wrongly.
 *
 * It does not merge the local record in. `depositOrder` is exactly what the
 * service listed, in the service's order — see the doctrine at the top of this
 * file.
 */
function applyDepositPage(
  orgId: number,
  generation: number,
  seq: number,
  page: BillingDepositPage,
  append: boolean,
  apply: BillingSet,
  read: BillingGet,
): void {
  const rows = Array.isArray(page?.deposits) ? page.deposits : [];
  const deposits = { ...read().deposits };
  const listed: string[] = [];
  for (const row of rows) {
    const id = row?.deposit_id;
    if (typeof id !== "string" || id === "") continue;
    listed.push(id);
    if (claimApply(depositReadKey(orgId, generation, id), seq, row, deposits[id])) {
      deposits[id] = row;
    }
  }
  const seen = new Set(listed);
  const previous = append ? read().depositOrder : [];
  const held = new Set(previous);
  const order = append
    ? [...previous, ...listed.filter((id) => !held.has(id))]
    : listed;

  apply((state) => ({
    ...state,
    deposits,
    depositOrder: order,
    // The cursor is the SERVICE'S, and its absence is the end of the history
    // rather than an unknown — it publishes one only for a page that came back
    // full.
    depositsCursor: page?.next ?? null,
    depositsListError: null,
    depositsPagingError: null,
    depositsListed: true,
    depositsLoaded: true,
    depositsLoading: false,
    depositsPaging: false,
    // An id the account's own list just answered for is READABLE, whatever an
    // earlier per-id sweep concluded. Marks for ids this page did not contain
    // survive: the checkout landing needs its own, and clearing them wholesale
    // would turn a row nobody could re-read green again.
    unreadableDepositIds: state.unreadableDepositIds.filter((id) => !seen.has(id)),
  }));
}

/**
 * settleListedTerminals closes the open-session record when the account's list
 * shows that purchase is finished.
 *
 * The list is a legitimate way to learn a purchase is terminal — a customer who
 * paid on their phone comes back to a browser still guarding a session the
 * provider settled hours ago, and nothing else here would ever re-read it. Only
 * the row that IS the open session is considered; the rest of the page says
 * nothing about it.
 */
async function settleListedTerminals(
  orgId: number,
  page: BillingDepositPage,
  apply: BillingSet,
  read: BillingGet,
): Promise<void> {
  const pending = currentPending(orgId);
  if (!pending?.depositId) return;
  const row = (page?.deposits ?? []).find(
    (d) => d?.deposit_id === pending.depositId,
  );
  if (!row) return;
  await settleTerminal(orgId, row, apply, () => read().orgId === orgId);
}

/**
 * settleTerminal closes the open-session record once its purchase is TERMINAL.
 *
 * UNDER THE LOCK, AND KEYED. Reading the shared record and clearing it as two
 * separate steps let another tab replace it in between — so a stale tab
 * settling `dep_1` erased the guard for an open `dep_2` and the next submission
 * was a third payable session. Only the backend's own status may close a
 * session, and only the record that is still THAT session is removed.
 */
async function settleTerminal(
  orgId: number,
  deposit: BillingDeposit,
  apply: (patch: Partial<BillingState>) => void,
  owns: () => boolean,
): Promise<void> {
  if (!TERMINAL_STATUSES.has(deposit.status)) return;
  await withPurchaseLock(async () => {
    const pending = currentPending(orgId);
    if (!pending || pending.depositId !== deposit.deposit_id) return;

    const stored = readPending(orgId);
    if (stored && stored.opKey === pending.opKey) clearStoredPending(orgId);
    if (memoryPending.get(orgId)?.opKey === pending.opKey) {
      memoryPending.delete(orgId);
    }
    outstandingKeys.delete(pending.intent);
    memoryTombstones.set(orgId, pending.opKey);
    if (owns()) apply({ pendingPurchase: currentPending(orgId) });
  });
}

/**
 * definitivelyNotCreated reports whether a failure PROVES no purchase exists.
 *
 * A 400/401/403/404/422 is the backend refusing the request outright. A
 * timeout, a dropped connection, a 5xx or a 429 is not an answer at all — the
 * deposit may well have been created and the response lost, which is exactly
 * what the retained operation key is for. A 409 is deliberately absent: an
 * idempotency conflict means something with that key already exists.
 */
function definitivelyNotCreated(err: unknown): boolean {
  const status = (err as { status?: number } | null)?.status;
  return (
    status === 400 ||
    status === 401 ||
    status === 403 ||
    status === 404 ||
    status === 422
  );
}

/**
 * depositIdOf digs a deposit id out of a response body of unknown shape.
 *
 * It is used on the ONE path where the body arrived with an error attached — a
 * purchase the gateway says it scoped to another tenant — so nothing about its
 * shape can be assumed. An id that is not there is not invented: the caller
 * reports the mismatch on its own rather than filing a block naming nothing.
 */
function depositIdOf(body: unknown): string {
  if (!body || typeof body !== "object") return "";
  const id = (body as { deposit_id?: unknown }).deposit_id;
  return typeof id === "string" ? id : "";
}

/** current reports whether a response still belongs to the live slice. */
function current(
  state: BillingState,
  orgId: number,
  generation: number,
): boolean {
  return state.orgId === orgId && state.generation === generation;
}
