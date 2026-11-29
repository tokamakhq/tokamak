-- Billing baseline (squashed from the former 23-file chain for the open-source
-- release). Produces the schema the full chain produced: wallets, credit
-- grants and allocations, the append-only ledger and its guards, deposits,
-- disputes, freeze holds, refund orders, payment methods, auto top-up,
-- provider customers and the delegation revocation list, plus the launch fee
-- schedule. Generated from pg_dump of a fully migrated schema; the runner
-- creates the schema and schema_migrations before this file runs and wraps
-- it in one transaction.

-- Functions are created before the tables they name (pg_dump order), so body
-- validation is off for this transaction only.
SET LOCAL check_function_bodies = false;

CREATE FUNCTION {{SCHEMA}}.billing_alias_append_only() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.alias_kind IS DISTINCT FROM OLD.alias_kind
     OR NEW.alias_value IS DISTINCT FROM OLD.alias_value
     OR NEW.version IS DISTINCT FROM OLD.version
     OR NEW.billing_subject_id IS DISTINCT FROM OLD.billing_subject_id
     OR NEW.retired IS DISTINCT FROM OLD.retired
     OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
    RAISE EXCEPTION 'billing: alias rows are append-only; only superseded_at/superseded_by may be stamped (BS-14)';
  END IF;
  IF OLD.superseded_at IS NOT NULL THEN
    RAISE EXCEPTION 'billing: alias row % is already superseded; history is immutable (BS-14)', OLD.id;
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_authorization_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF OLD.state IN ('CAPTURED','RELEASED','CANCELLED') AND NEW.state <> OLD.state THEN
    RAISE EXCEPTION 'billing: authorization % is terminal in % and cannot become % (AZ-I9)',
      OLD.charge_event_id, OLD.state, NEW.state;
  END IF;
  IF NEW.highest_fence_seen < OLD.highest_fence_seen THEN
    RAISE EXCEPTION 'billing: highest_fence_seen must never decrease (% -> %) on % (AZ-22b)',
      OLD.highest_fence_seen, NEW.highest_fence_seen, OLD.charge_event_id;
  END IF;
  IF NEW.max_amount IS DISTINCT FROM OLD.max_amount
     OR NEW.currency IS DISTINCT FROM OLD.currency
     OR NEW.pricing_version IS DISTINCT FROM OLD.pricing_version
     OR NEW.operation_epoch IS DISTINCT FROM OLD.operation_epoch
     OR NEW.wallet_id IS DISTINCT FROM OLD.wallet_id
     OR NEW.is_tombstone IS DISTINCT FROM OLD.is_tombstone THEN
    RAISE EXCEPTION 'billing: the authorization terms of % are immutable (AT-12)', OLD.charge_event_id;
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_deposit_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
  old_rank SMALLINT := {{SCHEMA}}.billing_payment_status_rank(OLD.payment_status);
  new_rank SMALLINT := {{SCHEMA}}.billing_payment_status_rank(NEW.payment_status);
  stamp TIMESTAMPTZ := clock_timestamp();
BEGIN
  IF NEW.fee_schedule_id  IS DISTINCT FROM OLD.fee_schedule_id
     OR NEW.quote_currency  IS DISTINCT FROM OLD.quote_currency
     OR NEW.principal_minor IS DISTINCT FROM OLD.principal_minor
     OR NEW.fee_minor       IS DISTINCT FROM OLD.fee_minor
     OR NEW.tax_minor       IS DISTINCT FROM OLD.tax_minor
     OR NEW.gross_minor     IS DISTINCT FROM OLD.gross_minor
     OR NEW.principal_amount IS DISTINCT FROM OLD.principal_amount
     OR NEW.quoted_at       IS DISTINCT FROM OLD.quoted_at
     OR NEW.livemode        IS DISTINCT FROM OLD.livemode
     OR NEW.credit_expires_at IS DISTINCT FROM OLD.credit_expires_at
     OR NEW.credit_refundable_until IS DISTINCT FROM OLD.credit_refundable_until THEN
    RAISE EXCEPTION 'billing: deposit % carries an immutable fee quote and immutable credit terms (LG-27)',
      OLD.deposit_id;
  END IF;

  -- MP-4: the provider is decided at claim time and every later step reads it
  -- from the row. Re-pointing a deposit at another provider is how one
  -- provider gets asked about the other's object.
  IF NEW.provider IS DISTINCT FROM OLD.provider THEN
    RAISE EXCEPTION 'billing: deposit % belongs to provider %; the provider is immutable',
      OLD.deposit_id, OLD.provider;
  END IF;

  -- P2: the kind is decided at CREATED and decides everything a re-drive does.
  IF NEW.deposit_kind IS DISTINCT FROM OLD.deposit_kind THEN
    RAISE EXCEPTION 'billing: deposit % is a % deposit; its kind is immutable',
      OLD.deposit_id, OLD.deposit_kind;
  END IF;

  IF OLD.credited_principal <> 0 AND NEW.credited_principal IS DISTINCT FROM OLD.credited_principal THEN
    RAISE EXCEPTION 'billing: deposit % is already credited %; a credited principal is never revised (LG-9)',
      OLD.deposit_id, OLD.credited_principal;
  END IF;
  IF OLD.credited_principal <> 0 AND NEW.debt_repaid_amount IS DISTINCT FROM OLD.debt_repaid_amount THEN
    RAISE EXCEPTION 'billing: deposit % has a debt_repaid_amount snapshot; it is never recomputed (LG-23)',
      OLD.deposit_id;
  END IF;
  IF NEW.refunded_total < OLD.refunded_total THEN
    RAISE EXCEPTION 'billing: deposit % refunded_total would decrease from % to %',
      OLD.deposit_id, OLD.refunded_total, NEW.refunded_total;
  END IF;
  IF NEW.reversed_total < OLD.reversed_total THEN
    RAISE EXCEPTION 'billing: deposit % reversed_total would decrease from % to %',
      OLD.deposit_id, OLD.reversed_total, NEW.reversed_total;
  END IF;
  IF NEW.reversal_compensated_total < OLD.reversal_compensated_total THEN
    RAISE EXCEPTION 'billing: deposit % reversal_compensated_total would decrease from % to %',
      OLD.deposit_id, OLD.reversal_compensated_total, NEW.reversal_compensated_total;
  END IF;

  IF OLD.stripe_checkout_session_id IS NOT NULL
     AND NEW.stripe_checkout_session_id IS DISTINCT FROM OLD.stripe_checkout_session_id THEN
    RAISE EXCEPTION 'billing: deposit % is already bound to checkout session %',
      OLD.deposit_id, OLD.stripe_checkout_session_id;
  END IF;
  IF OLD.stripe_payment_intent_id IS NOT NULL
     AND NEW.stripe_payment_intent_id IS DISTINCT FROM OLD.stripe_payment_intent_id THEN
    RAISE EXCEPTION 'billing: deposit % is already bound to payment intent %',
      OLD.deposit_id, OLD.stripe_payment_intent_id;
  END IF;
  IF OLD.stripe_charge_id IS NOT NULL
     AND NEW.stripe_charge_id IS DISTINCT FROM OLD.stripe_charge_id THEN
    RAISE EXCEPTION 'billing: deposit % is already bound to charge %',
      OLD.deposit_id, OLD.stripe_charge_id;
  END IF;
  IF OLD.stripe_balance_transaction_id IS NOT NULL
     AND NEW.stripe_balance_transaction_id IS DISTINCT FROM OLD.stripe_balance_transaction_id THEN
    RAISE EXCEPTION 'billing: deposit % is already bound to balance transaction %',
      OLD.deposit_id, OLD.stripe_balance_transaction_id;
  END IF;
  IF OLD.stripe_customer_id IS NOT NULL
     AND NEW.stripe_customer_id IS DISTINCT FROM OLD.stripe_customer_id THEN
    RAISE EXCEPTION 'billing: deposit % is already bound to Stripe customer %',
      OLD.deposit_id, OLD.stripe_customer_id;
  END IF;

  -- P2: the receipt facts are provenance of the settled charge, write-once like
  -- the ids they come from.
  IF OLD.stripe_receipt_url IS NOT NULL
     AND NEW.stripe_receipt_url IS DISTINCT FROM OLD.stripe_receipt_url THEN
    RAISE EXCEPTION 'billing: deposit % already carries a receipt URL; it is never re-pointed',
      OLD.deposit_id;
  END IF;
  IF OLD.card_brand IS NOT NULL AND NEW.card_brand IS DISTINCT FROM OLD.card_brand THEN
    RAISE EXCEPTION 'billing: deposit % already records the card brand it was paid with', OLD.deposit_id;
  END IF;
  IF OLD.card_last4 IS NOT NULL AND NEW.card_last4 IS DISTINCT FROM OLD.card_last4 THEN
    RAISE EXCEPTION 'billing: deposit % already records the card it was paid with', OLD.deposit_id;
  END IF;

  IF NEW.payment_status <> OLD.payment_status
     AND new_rank <= old_rank
     AND NOT (new_rank = 2 AND old_rank = 2) THEN
    RAISE EXCEPTION 'billing: deposit % payment status % -> % is not a monotone transition',
      OLD.deposit_id, OLD.payment_status, NEW.payment_status;
  END IF;

  IF NEW.payment_status <> OLD.payment_status THEN
    NEW.payment_status_at := greatest(OLD.payment_status_at, stamp);
  ELSE
    NEW.payment_status_at := OLD.payment_status_at;
  END IF;
  NEW.updated_at := greatest(OLD.updated_at, stamp);
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_dispute_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
  old_rank SMALLINT := {{SCHEMA}}.billing_dispute_state_rank(OLD.state);
  new_rank SMALLINT := {{SCHEMA}}.billing_dispute_state_rank(NEW.state);
  -- clock_timestamp() is the STATEMENT's clock; now() is the TRANSACTION's
  -- start. A writer that waited on this row's lock holds a now() from before the
  -- writer it waited for, so stamping with now() lets `state_at` move backwards
  -- under contention — and `state_at` is what the dispute-age alert reads.
  stamp TIMESTAMPTZ := clock_timestamp();
BEGIN
  -- Identity and attribution are immutable. Re-pointing a dispute at another
  -- deposit or another charge is how one chargeback's debit lands on somebody
  -- else's wallet.
  IF NEW.dispute_id       IS DISTINCT FROM OLD.dispute_id
     OR NEW.deposit_id    IS DISTINCT FROM OLD.deposit_id
     OR NEW.wallet_id     IS DISTINCT FROM OLD.wallet_id
     OR NEW.stripe_charge_id IS DISTINCT FROM OLD.stripe_charge_id
     -- MP-4: a dispute is re-read at the provider that raised it, and no other.
     OR NEW.provider      IS DISTINCT FROM OLD.provider
     OR NEW.livemode      IS DISTINCT FROM OLD.livemode
     OR NEW.currency      IS DISTINCT FROM OLD.currency
     OR NEW.opened_at     IS DISTINCT FROM OLD.opened_at
     OR NEW.created_at    IS DISTINCT FROM OLD.created_at THEN
    RAISE EXCEPTION 'billing: dispute % carries immutable identity and attribution', OLD.dispute_id;
  END IF;

  -- The disputed AMOUNT may still move while nothing has been debited — Stripe
  -- can revise a dispute before it withdraws — but once a reversal has been
  -- applied against it, the figure the reversal was computed from is history.
  -- A provider that changes it afterwards is an unmodelable state and the
  -- refusal is the point: it pages instead of silently re-basing a debit.
  IF OLD.debit_settled_at IS NOT NULL
     AND (NEW.amount_minor IS DISTINCT FROM OLD.amount_minor
          OR NEW.amount IS DISTINCT FROM OLD.amount) THEN
    RAISE EXCEPTION 'billing: dispute % was debited against amount %; the provider now asserts %',
      OLD.dispute_id, OLD.amount, NEW.amount;
  END IF;

  -- The money stamps are write-once. A revised debit is a second withdrawal
  -- wearing the first one's id.
  IF OLD.debit_settled_at IS NOT NULL
     AND (NEW.debit_settled_at IS DISTINCT FROM OLD.debit_settled_at
          OR NEW.debited_amount IS DISTINCT FROM OLD.debited_amount
          OR NEW.platform_loss_amount IS DISTINCT FROM OLD.platform_loss_amount
          OR NEW.debit_wallet_version IS DISTINCT FROM OLD.debit_wallet_version) THEN
    RAISE EXCEPTION 'billing: dispute % already settled its debit (% debited, % platform loss)',
      OLD.dispute_id, OLD.debited_amount, OLD.platform_loss_amount;
  END IF;
  IF OLD.compensated_at IS NOT NULL
     AND (NEW.compensated_at IS DISTINCT FROM OLD.compensated_at
          OR NEW.compensated_amount IS DISTINCT FROM OLD.compensated_amount) THEN
    RAISE EXCEPTION 'billing: dispute % already compensated %', OLD.dispute_id, OLD.compensated_amount;
  END IF;

  -- The monotone rule, in the same three shapes the deposit guard permits:
  -- a no-op (every idempotent redelivery), a strict rank increase, or a swap
  -- inside the NEEDS_RESPONSE / UNDER_REVIEW pair.
  IF NEW.state <> OLD.state
     AND new_rank <= old_rank
     AND NOT (new_rank = 2 AND old_rank = 2) THEN
    RAISE EXCEPTION 'billing: dispute % state % -> % is not a monotone transition',
      OLD.dispute_id, OLD.state, NEW.state;
  END IF;

  IF NEW.state <> OLD.state THEN
    NEW.state_at := greatest(OLD.state_at, stamp);
  ELSE
    NEW.state_at := OLD.state_at;
  END IF;
  NEW.updated_at := greatest(OLD.updated_at, stamp);
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_dispute_state_rank(state text) RETURNS smallint
    LANGUAGE sql IMMUTABLE
    AS $$
  SELECT CASE state
    WHEN 'WARNING'         THEN 0
    WHEN 'WARNING_CLOSED'  THEN 1
    WHEN 'NEEDS_RESPONSE'  THEN 2
    WHEN 'UNDER_REVIEW'    THEN 2
    WHEN 'WON'             THEN 3
    WHEN 'LOST'            THEN 3
    WHEN 'PREVENTED'       THEN 3
  END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_fee_schedule_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.fee_schedule_id     IS DISTINCT FROM OLD.fee_schedule_id
     OR NEW.version          IS DISTINCT FROM OLD.version
     OR NEW.currency         IS DISTINCT FROM OLD.currency
     OR NEW.applies_to       IS DISTINCT FROM OLD.applies_to
     OR NEW.effective_from   IS DISTINCT FROM OLD.effective_from
     OR NEW.percentage_rate  IS DISTINCT FROM OLD.percentage_rate
     OR NEW.min_fee_minor    IS DISTINCT FROM OLD.min_fee_minor
     OR NEW.min_principal_minor IS DISTINCT FROM OLD.min_principal_minor
     OR NEW.max_principal_minor IS DISTINCT FROM OLD.max_principal_minor
     OR NEW.minor_unit_scale IS DISTINCT FROM OLD.minor_unit_scale
     OR NEW.rounding_mode    IS DISTINCT FROM OLD.rounding_mode
     OR NEW.collects_tax     IS DISTINCT FROM OLD.collects_tax THEN
    RAISE EXCEPTION 'billing: fee schedule % is immutable; retire it with effective_to and insert a successor (LG-27)',
      OLD.fee_schedule_id;
  END IF;
  IF OLD.effective_to IS NOT NULL AND NEW.effective_to IS DISTINCT FROM OLD.effective_to THEN
    RAISE EXCEPTION 'billing: fee schedule % was retired at %; a retirement is final (LG-27)',
      OLD.fee_schedule_id, OLD.effective_to;
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_freeze_hold_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.hold_id     IS DISTINCT FROM OLD.hold_id
     OR NEW.wallet_id  IS DISTINCT FROM OLD.wallet_id
     OR NEW.hold_kind  IS DISTINCT FROM OLD.hold_kind
     OR NEW.hold_key   IS DISTINCT FROM OLD.hold_key
     OR NEW.reason     IS DISTINCT FROM OLD.reason
     OR NEW.actor      IS DISTINCT FROM OLD.actor
     OR NEW.placed_at  IS DISTINCT FROM OLD.placed_at THEN
    RAISE EXCEPTION 'billing: freeze hold % is append-only; only its release may be stamped', OLD.hold_id;
  END IF;
  IF OLD.released_at IS NOT NULL THEN
    RAISE EXCEPTION 'billing: freeze hold % was already released at %', OLD.hold_id, OLD.released_at;
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_hold_release_is_one_way() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF OLD.released_at IS NOT NULL AND NEW.released_at IS DISTINCT FROM OLD.released_at THEN
    RAISE EXCEPTION 'billing: a released hold on % cannot be re-released or resurrected (LG-3)',
      OLD.charge_event_id;
  END IF;
  IF NEW.amount IS DISTINCT FROM OLD.amount
     OR NEW.grant_id IS DISTINCT FROM OLD.grant_id
     OR NEW.wallet_id IS DISTINCT FROM OLD.wallet_id
     OR NEW.ordinal IS DISTINCT FROM OLD.ordinal THEN
    RAISE EXCEPTION 'billing: the hold plan for % is immutable (AZ-3)', OLD.charge_event_id;
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_payment_event_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.provider_event_id IS DISTINCT FROM OLD.provider_event_id
     OR NEW.provider       IS DISTINCT FROM OLD.provider
     OR NEW.event_type     IS DISTINCT FROM OLD.event_type
     OR NEW.livemode       IS DISTINCT FROM OLD.livemode
     OR NEW.payload        IS DISTINCT FROM OLD.payload
     OR NEW.received_at    IS DISTINCT FROM OLD.received_at THEN
    RAISE EXCEPTION 'billing: payment event % records what the provider sent; it is immutable',
      OLD.provider_event_id;
  END IF;
  -- `processed` is terminal. A replay of a processed event must go through the
  -- ops replay path, which is an explicit, audited re-open — not an UPDATE that
  -- happens to move the state backwards.
  IF OLD.state = 'processed' AND NEW.state <> 'processed' THEN
    RAISE EXCEPTION 'billing: payment event % is already processed', OLD.provider_event_id;
  END IF;
  NEW.updated_at := now();
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_payment_method_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.payment_method_id IS DISTINCT FROM OLD.payment_method_id
     OR NEW.wallet_id IS DISTINCT FROM OLD.wallet_id
     OR NEW.stripe_payment_method_id IS DISTINCT FROM OLD.stripe_payment_method_id
     -- MP-4: a card belongs to one provider's customer for its whole life.
     OR NEW.provider IS DISTINCT FROM OLD.provider
     OR NEW.attached_at IS DISTINCT FROM OLD.attached_at
     OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
    RAISE EXCEPTION 'billing: payment method % has immutable identity columns', OLD.payment_method_id;
  END IF;
  IF OLD.detached_at IS NOT NULL AND NEW.detached_at IS DISTINCT FROM OLD.detached_at THEN
    RAISE EXCEPTION 'billing: payment method % was detached at %; a detachment is final',
      OLD.payment_method_id, OLD.detached_at;
  END IF;
  NEW.updated_at := greatest(OLD.updated_at, clock_timestamp());
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_payment_status_rank(status text) RETURNS smallint
    LANGUAGE sql IMMUTABLE
    AS $$
  SELECT CASE status
    WHEN 'CREATED'          THEN 0
    WHEN 'CHECKOUT_CREATED' THEN 1
    -- PROCESSING and REQUIRES_ACTION are ALTERNATIVES at one rank, not a
    -- sequence. Stripe moves a payment between "waiting on the customer" and
    -- "waiting on the bank" in both directions, so ranking them against each
    -- other would refuse a legitimate transition roughly half the time.
    WHEN 'PROCESSING'       THEN 2
    WHEN 'REQUIRES_ACTION'  THEN 2
    -- Terminal-negative. Mutually exclusive with each other.
    WHEN 'FAILED'           THEN 3
    WHEN 'CANCELLED'        THEN 3
    -- Terminal-positive and ABSORBING. Ranked above the negatives on purpose:
    -- a deposit that Stripe reports as expired, and which then turns out to
    -- have settled through an async payment method, must be able to reach
    -- SUCCEEDED. The money is real whatever the row said a minute ago. The
    -- reverse — SUCCEEDED regressing to FAILED — is what the rank refuses.
    WHEN 'SUCCEEDED'        THEN 4
  END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_purchase_operation_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.purchase_operation_id IS DISTINCT FROM OLD.purchase_operation_id
     OR NEW.client_op_key        IS DISTINCT FROM OLD.client_op_key
     OR NEW.request_hash         IS DISTINCT FROM OLD.request_hash
     OR NEW.deposit_id           IS DISTINCT FROM OLD.deposit_id
     OR NEW.wallet_id            IS DISTINCT FROM OLD.wallet_id
     OR NEW.stripe_idempotency_key IS DISTINCT FROM OLD.stripe_idempotency_key
     -- The persisted request is as immutable as the key it is presented with.
     -- Letting it be rewritten would recreate the defect it exists to fix: the
     -- re-drive would send a body the provider never saw under that key.
     OR NEW.provider_request     IS DISTINCT FROM OLD.provider_request
     -- MP-4: the provider the operation was claimed on is immutable.
     OR NEW.provider             IS DISTINCT FROM OLD.provider
     OR NEW.created_at           IS DISTINCT FROM OLD.created_at THEN
    RAISE EXCEPTION 'billing: purchase operation % is append-only; only `response`, the confirm request and the sent keys may be stamped',
      OLD.purchase_operation_id;
  END IF;
  -- MP-15 / MP-10: the confirm request and the keys as the adapter sent them are
  -- WRITE-ONCE, for the reason the create request is immutable — a re-drive
  -- presents the provider the bytes the first attempt used, or it does not
  -- happen at all.
  IF OLD.provider_confirm_request IS NOT NULL
     AND NEW.provider_confirm_request IS DISTINCT FROM OLD.provider_confirm_request THEN
    RAISE EXCEPTION 'billing: purchase operation % already persisted its confirm request',
      OLD.purchase_operation_id;
  END IF;
  IF OLD.provider_idempotency_key_sent IS NOT NULL
     AND NEW.provider_idempotency_key_sent IS DISTINCT FROM OLD.provider_idempotency_key_sent THEN
    RAISE EXCEPTION 'billing: purchase operation % already recorded the idempotency key it sent',
      OLD.purchase_operation_id;
  END IF;
  IF OLD.provider_confirm_idempotency_key_sent IS NOT NULL
     AND NEW.provider_confirm_idempotency_key_sent IS DISTINCT FROM OLD.provider_confirm_idempotency_key_sent THEN
    RAISE EXCEPTION 'billing: purchase operation % already recorded the confirm key it sent',
      OLD.purchase_operation_id;
  END IF;
  IF OLD.response IS NOT NULL AND NEW.response IS DISTINCT FROM OLD.response THEN
    RAISE EXCEPTION 'billing: purchase operation % already stored its response', OLD.purchase_operation_id;
  END IF;
  NEW.updated_at := greatest(OLD.updated_at, clock_timestamp());
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_refund_order_derive_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.provider IS DISTINCT FROM 'stripe' THEN
    RETURN NEW;
  END IF;
  IF TG_OP = 'INSERT' THEN
    IF NEW.refund_state IS NULL THEN
      NEW.refund_state := {{SCHEMA}}.billing_stripe_refund_state(NEW.provider_refund_status);
    END IF;
    RETURN NEW;
  END IF;
  IF NEW.refund_state IS NOT DISTINCT FROM OLD.refund_state
     AND NEW.provider_refund_status IS DISTINCT FROM OLD.provider_refund_status THEN
    NEW.refund_state := {{SCHEMA}}.billing_stripe_refund_state(NEW.provider_refund_status);
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_refund_order_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
  -- clock_timestamp() is the STATEMENT's clock; now() is the TRANSACTION's start.
  -- A writer that waited on this row's lock holds a now() from before the writer
  -- it waited for, so stamping with now() lets `state_at` move backwards under
  -- contention — and `state_at` is what the age gauge reads.
  stamp TIMESTAMPTZ := clock_timestamp();
BEGIN
  -- Identity, attribution and the money are immutable. Re-pointing an order at
  -- another deposit or another lot is how one refund's effect lands on somebody
  -- else's credit; revising the amount after the provider was asked is a second
  -- refund wearing the first one's key.
  IF NEW.refund_order_id IS DISTINCT FROM OLD.refund_order_id
     OR NEW.deposit_id   IS DISTINCT FROM OLD.deposit_id
     OR NEW.wallet_id    IS DISTINCT FROM OLD.wallet_id
     OR NEW.grant_id     IS DISTINCT FROM OLD.grant_id
     OR NEW.amount       IS DISTINCT FROM OLD.amount
     OR NEW.amount_minor IS DISTINCT FROM OLD.amount_minor
     OR NEW.currency     IS DISTINCT FROM OLD.currency
     -- MP-4: the order asks the provider its deposit's charge lives at.
     OR NEW.provider     IS DISTINCT FROM OLD.provider
     OR NEW.actor        IS DISTINCT FROM OLD.actor
     OR NEW.reason       IS DISTINCT FROM OLD.reason
     OR NEW.created_at   IS DISTINCT FROM OLD.created_at THEN
    RAISE EXCEPTION 'billing: refund order % carries immutable identity, attribution and amount',
      OLD.refund_order_id;
  END IF;

  -- The persisted request and its key are as immutable as each other. Letting
  -- either be rewritten recreates the defect they exist to prevent: a re-drive
  -- presenting a key the provider remembers with a body it never saw.
  IF NEW.provider_idempotency_key IS DISTINCT FROM OLD.provider_idempotency_key
     OR NEW.provider_request      IS DISTINCT FROM OLD.provider_request THEN
    RAISE EXCEPTION 'billing: refund order % has already fixed the request it presents to the provider',
      OLD.refund_order_id;
  END IF;
  -- MP-10: the key as the adapter sent it is write-once, like the key it was
  -- derived from.
  IF OLD.provider_idempotency_key_sent IS NOT NULL
     AND NEW.provider_idempotency_key_sent IS DISTINCT FROM OLD.provider_idempotency_key_sent THEN
    RAISE EXCEPTION 'billing: refund order % already recorded the idempotency key it sent',
      OLD.refund_order_id;
  END IF;

  -- WRITE-ONCE. A second refund object under one order is two movements of money
  -- under one idempotency key, and the first one would stop being reconcilable
  -- the moment the column moved.
  IF OLD.provider_refund_id IS NOT NULL
     AND NEW.provider_refund_id IS DISTINCT FROM OLD.provider_refund_id THEN
    RAISE EXCEPTION 'billing: refund order % is already bound to provider refund %',
      OLD.refund_order_id, OLD.provider_refund_id;
  END IF;

  -- The terminal stamps are write-once too, for the reason the dispute guard
  -- gives: a revised settlement is a second movement of money wearing the first
  -- one's timestamps.
  IF OLD.settled_at IS NOT NULL
     AND (NEW.settled_at IS DISTINCT FROM OLD.settled_at
          OR NEW.effect_id IS DISTINCT FROM OLD.effect_id) THEN
    RAISE EXCEPTION 'billing: refund order % already settled at % as effect %',
      OLD.refund_order_id, OLD.settled_at, OLD.effect_id;
  END IF;
  IF OLD.failed_at IS NOT NULL
     AND (NEW.failed_at IS DISTINCT FROM OLD.failed_at
          OR NEW.failure_reason IS DISTINCT FROM OLD.failure_reason) THEN
    RAISE EXCEPTION 'billing: refund order % already failed at %: %',
      OLD.refund_order_id, OLD.failed_at, OLD.failure_reason;
  END IF;

  -- ENUMERATED, not ranked. See the header for the edge a rank comparison let
  -- through: PENDING → SUCCEEDED is a rank increase and a claim that a refund
  -- the provider was never asked for has settled.
  IF NEW.state <> OLD.state
     AND NOT {{SCHEMA}}.billing_refund_order_transition_legal(OLD.state, NEW.state) THEN
    RAISE EXCEPTION 'billing: refund order % state % -> % is not a legal transition',
      OLD.refund_order_id, OLD.state, NEW.state;
  END IF;

  IF NEW.state <> OLD.state THEN
    NEW.state_at := greatest(OLD.state_at, stamp);
  ELSE
    NEW.state_at := OLD.state_at;
  END IF;
  NEW.updated_at := greatest(OLD.updated_at, stamp);
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_refund_order_transition_legal(from_state text, to_state text) RETURNS boolean
    LANGUAGE sql IMMUTABLE
    AS $$
  SELECT (from_state, to_state) IN (
    ('PENDING',            'PROVIDER_REQUESTED'),
    ('PENDING',            'FAILED'),
    ('PROVIDER_REQUESTED', 'SUCCEEDED'),
    ('PROVIDER_REQUESTED', 'FAILED'));
$$;

CREATE FUNCTION {{SCHEMA}}.billing_reject_customer_rebind() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF OLD.stripe_customer_id IS NOT NULL
     AND NEW.stripe_customer_id IS DISTINCT FROM OLD.stripe_customer_id THEN
    RAISE EXCEPTION 'billing: wallet % is already bound to Stripe customer %; rebinding would misroute money',
      OLD.wallet_id, OLD.stripe_customer_id;
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_reject_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  RAISE EXCEPTION 'billing: % on %.% is forbidden; financial history is append-only (LG-I5)',
    TG_OP, TG_TABLE_SCHEMA, TG_TABLE_NAME;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.org_public_id IS DISTINCT FROM OLD.org_public_id THEN
    RAISE EXCEPTION 'billing: %.% .org_public_id is immutable (BS-13): % -> %',
      TG_TABLE_SCHEMA, TG_TABLE_NAME, OLD.org_public_id, NEW.org_public_id;
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_setup_intent_operation_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.client_op_key IS DISTINCT FROM OLD.client_op_key
     OR NEW.wallet_id IS DISTINCT FROM OLD.wallet_id
     OR NEW.stripe_idempotency_key IS DISTINCT FROM OLD.stripe_idempotency_key
     -- MP-4: the provider the setup was claimed on is immutable.
     OR NEW.provider IS DISTINCT FROM OLD.provider
     OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
    RAISE EXCEPTION 'billing: setup intent operation % is append-only; only the intent id, the request, the sent key and the attempt count may be stamped',
      OLD.client_op_key;
  END IF;
  -- MP-10 / §5.5: the persisted request and the key as sent are write-once, and
  -- the attempt count only grows — a recovery that could reset it would retry
  -- past the bound that turns a claim into a closed one.
  IF OLD.provider_request IS NOT NULL
     AND NEW.provider_request IS DISTINCT FROM OLD.provider_request THEN
    RAISE EXCEPTION 'billing: setup intent operation % already persisted its provider request',
      OLD.client_op_key;
  END IF;
  IF OLD.provider_idempotency_key_sent IS NOT NULL
     AND NEW.provider_idempotency_key_sent IS DISTINCT FROM OLD.provider_idempotency_key_sent THEN
    RAISE EXCEPTION 'billing: setup intent operation % already recorded the idempotency key it sent',
      OLD.client_op_key;
  END IF;
  IF NEW.attempts < OLD.attempts THEN
    RAISE EXCEPTION 'billing: setup intent operation % attempt count would decrease from % to %',
      OLD.client_op_key, OLD.attempts, NEW.attempts;
  END IF;
  IF OLD.stripe_setup_intent_id IS NOT NULL
     AND NEW.stripe_setup_intent_id IS DISTINCT FROM OLD.stripe_setup_intent_id THEN
    RAISE EXCEPTION 'billing: setup intent operation % already recorded intent %',
      OLD.client_op_key, OLD.stripe_setup_intent_id;
  END IF;
  NEW.updated_at := greatest(OLD.updated_at, clock_timestamp());
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_stripe_refund_state(raw text) RETURNS text
    LANGUAGE sql IMMUTABLE
    AS $$
  SELECT CASE lower(btrim(coalesce(raw,'')))
           WHEN 'pending'          THEN 'pending'
           WHEN 'requires_action'  THEN 'pending'
           WHEN 'succeeded' THEN 'succeeded'
           WHEN 'failed'    THEN 'failed'
           WHEN 'canceled'  THEN 'canceled'
           WHEN 'cancelled' THEN 'canceled'
           ELSE NULL
         END
$$;

CREATE FUNCTION {{SCHEMA}}.billing_wallet_customer_sync() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
  existing {{SCHEMA}}.wallet_provider_customers%ROWTYPE;
BEGIN
  SELECT * INTO existing
  FROM {{SCHEMA}}.wallet_provider_customers
  WHERE wallet_id = NEW.wallet_id AND provider = 'stripe'
  FOR UPDATE;
  IF NOT FOUND THEN
    INSERT INTO {{SCHEMA}}.wallet_provider_customers
      (wallet_id, provider, provider_customer_id, state, attempts, created_at, bound_at, updated_at)
    VALUES (NEW.wallet_id, 'stripe', NEW.stripe_customer_id, 'bound', 0,
            clock_timestamp(), clock_timestamp(), clock_timestamp());
    RETURN NEW;
  END IF;
  IF existing.provider_customer_id IS NULL THEN
    UPDATE {{SCHEMA}}.wallet_provider_customers
    SET provider_customer_id = NEW.stripe_customer_id, state = 'bound', bound_at = clock_timestamp(),
        park_reason = NULL
    WHERE wallet_id = NEW.wallet_id AND provider = 'stripe';
    RETURN NEW;
  END IF;
  IF existing.provider_customer_id = NEW.stripe_customer_id THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'billing: wallet % is bound to stripe customer % in wallet_provider_customers; refusing to mirror %',
    NEW.wallet_id, existing.provider_customer_id, NEW.stripe_customer_id;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.billing_wallet_provider_customer_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.wallet_id IS DISTINCT FROM OLD.wallet_id
     OR NEW.provider IS DISTINCT FROM OLD.provider
     OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
    RAISE EXCEPTION 'billing: wallet % customer binding at % has immutable identity',
      OLD.wallet_id, OLD.provider;
  END IF;
  IF OLD.provider_customer_id IS NOT NULL
     AND NEW.provider_customer_id IS DISTINCT FROM OLD.provider_customer_id THEN
    RAISE EXCEPTION 'billing: wallet % is already bound to % customer %; refusing to rebind',
      OLD.wallet_id, OLD.provider, OLD.provider_customer_id;
  END IF;
  IF OLD.state = 'bound' AND NEW.state IS DISTINCT FROM 'bound' THEN
    RAISE EXCEPTION 'billing: wallet % customer binding at % is bound and stays bound',
      OLD.wallet_id, OLD.provider;
  END IF;
  -- The legal transitions, ENUMERATED (plan §5.5, MP-10): creating → bound |
  -- parked, parked → bound. A parked row never goes back to creating — that is
  -- exactly the re-drive parking forbids — and its attempt count is frozen, so
  -- no stale recovery path can present another create through it.
  IF OLD.state = 'parked' AND NEW.state NOT IN ('parked', 'bound') THEN
    RAISE EXCEPTION 'billing: wallet % customer binding at % is parked and leaves that state only by an operator bind',
      OLD.wallet_id, OLD.provider;
  END IF;
  IF OLD.state = 'parked' AND NEW.attempts IS DISTINCT FROM OLD.attempts THEN
    RAISE EXCEPTION 'billing: wallet % customer binding at % is parked; its attempts are frozen',
      OLD.wallet_id, OLD.provider;
  END IF;
  IF NEW.state = 'creating' AND OLD.state = 'creating' AND NEW.attempts < OLD.attempts THEN
    RAISE EXCEPTION 'billing: wallet % customer binding at % cannot forget an attempt',
      OLD.wallet_id, OLD.provider;
  END IF;
  IF OLD.provider_request IS NOT NULL
     AND NEW.provider_request IS DISTINCT FROM OLD.provider_request THEN
    RAISE EXCEPTION 'billing: wallet % customer binding at % already persisted its provider request',
      OLD.wallet_id, OLD.provider;
  END IF;
  IF OLD.provider_idempotency_key IS NOT NULL
     AND NEW.provider_idempotency_key IS DISTINCT FROM OLD.provider_idempotency_key THEN
    RAISE EXCEPTION 'billing: wallet % customer binding at % already fixed its idempotency key',
      OLD.wallet_id, OLD.provider;
  END IF;
  IF OLD.provider_idempotency_key_sent IS NOT NULL
     AND NEW.provider_idempotency_key_sent IS DISTINCT FROM OLD.provider_idempotency_key_sent THEN
    RAISE EXCEPTION 'billing: wallet % customer binding at % already recorded the key it sent',
      OLD.wallet_id, OLD.provider;
  END IF;
  IF OLD.bound_at IS NOT NULL AND NEW.bound_at IS DISTINCT FROM OLD.bound_at THEN
    RAISE EXCEPTION 'billing: wallet % customer binding at % was bound at %; the stamp is write-once',
      OLD.wallet_id, OLD.provider, OLD.bound_at;
  END IF;
  IF NEW.attempts < OLD.attempts THEN
    RAISE EXCEPTION 'billing: wallet % customer binding at % attempt count would decrease from % to %',
      OLD.wallet_id, OLD.provider, OLD.attempts, NEW.attempts;
  END IF;
  NEW.updated_at := greatest(OLD.updated_at, clock_timestamp());
  RETURN NEW;
END;
$$;

CREATE TABLE {{SCHEMA}}.authorization_allocations (
    charge_event_id text NOT NULL,
    grant_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    ordinal integer NOT NULL,
    amount numeric(24,12) NOT NULL,
    released_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT authorization_allocations_amount_check CHECK ((amount > (0)::numeric)),
    CONSTRAINT authorization_allocations_ordinal_check CHECK ((ordinal >= 0))
);

CREATE TABLE {{SCHEMA}}.billing_ops_audit (
    id bigint NOT NULL,
    action text NOT NULL,
    target_id text NOT NULL,
    actor text NOT NULL,
    reason text NOT NULL,
    detail jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    on_behalf_of text,
    CONSTRAINT billing_ops_audit_action_check CHECK ((action = ANY (ARRAY['inbox_replay'::text, 'deposit_manual_close'::text, 'deposit_reconcile'::text, 'dispute_manual_close'::text, 'wallet_freeze_override'::text, 'dispute_sweep_settled'::text, 'deposit_refund'::text, 'refund_sweep_settled'::text, 'refund_sweep_failed'::text, 'wallet_activation'::text, 'provider_customer_bind'::text]))),
    CONSTRAINT billing_ops_audit_actor_check CHECK ((length(actor) > 0)),
    CONSTRAINT billing_ops_audit_on_behalf_of_check CHECK (((on_behalf_of IS NULL) OR ((length(on_behalf_of) >= 1) AND (length(on_behalf_of) <= 255)))),
    CONSTRAINT billing_ops_audit_reason_check CHECK ((length(reason) > 0)),
    CONSTRAINT billing_ops_audit_target_id_check CHECK ((length(target_id) > 0))
);

COMMENT ON COLUMN {{SCHEMA}}.billing_ops_audit.on_behalf_of IS 'The human the operator acted for, as the request body named them. Descriptive only; the audited principal is actor.';

CREATE SEQUENCE {{SCHEMA}}.billing_ops_audit_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.billing_ops_audit_id_seq OWNED BY {{SCHEMA}}.billing_ops_audit.id;

CREATE TABLE {{SCHEMA}}.billing_subject_aliases (
    id bigint NOT NULL,
    alias_kind text NOT NULL,
    alias_value text NOT NULL,
    version integer NOT NULL,
    billing_subject_id text NOT NULL,
    retired boolean DEFAULT false NOT NULL,
    superseded_at timestamp with time zone,
    superseded_by bigint,
    actor text,
    reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT billing_subject_aliases_alias_kind_check CHECK ((alias_kind = ANY (ARRAY['core_org_numeric_id'::text, 'auth_org_numeric_id'::text, 'legacy_org_public_id'::text, 'merged_from_subject'::text, 'external_customer_ref'::text, 'stripe_customer_id'::text]))),
    CONSTRAINT billing_subject_aliases_alias_value_check CHECK (((length(alias_value) >= 1) AND (length(alias_value) <= 255))),
    CONSTRAINT billing_subject_aliases_attributed CHECK (((version = 1) OR ((actor IS NOT NULL) AND (reason IS NOT NULL)))),
    CONSTRAINT billing_subject_aliases_supersede_pair CHECK (((superseded_at IS NULL) = (superseded_by IS NULL))),
    CONSTRAINT billing_subject_aliases_version_check CHECK ((version >= 1))
);

CREATE SEQUENCE {{SCHEMA}}.billing_subject_aliases_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.billing_subject_aliases_id_seq OWNED BY {{SCHEMA}}.billing_subject_aliases.id;

CREATE TABLE {{SCHEMA}}.billing_subject_events (
    id bigint NOT NULL,
    event_kind text NOT NULL,
    billing_subject_id text NOT NULL,
    event_id text NOT NULL,
    subject_version bigint NOT NULL,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    outcome text NOT NULL,
    refusal_reason text,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT billing_subject_events_outcome_check CHECK ((outcome = ANY (ARRAY['applied'::text, 'duplicate'::text, 'stale'::text, 'refused'::text]))),
    CONSTRAINT billing_subject_events_refusal_reason CHECK (((outcome = 'refused'::text) = (refusal_reason IS NOT NULL)))
);

CREATE SEQUENCE {{SCHEMA}}.billing_subject_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.billing_subject_events_id_seq OWNED BY {{SCHEMA}}.billing_subject_events.id;

CREATE TABLE {{SCHEMA}}.billing_subjects (
    billing_subject_id text NOT NULL,
    state text NOT NULL,
    subject_version bigint DEFAULT 0 NOT NULL,
    is_personal boolean DEFAULT false NOT NULL,
    display_name text,
    display_slug text,
    merged_into_subject_id text,
    tombstoned_at timestamp with time zone,
    tombstone_reason text,
    tombstone_actor text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT billing_subjects_billing_subject_id_check CHECK ((billing_subject_id ~ '^org_[0-9a-f]{16}$'::text)),
    CONSTRAINT billing_subjects_merge_target CHECK (((state = 'MERGED_AWAY'::text) = (merged_into_subject_id IS NOT NULL))),
    CONSTRAINT billing_subjects_no_self_merge CHECK (((merged_into_subject_id IS NULL) OR (merged_into_subject_id <> billing_subject_id))),
    CONSTRAINT billing_subjects_state_check CHECK ((state = ANY (ARRAY['ACTIVE'::text, 'ARCHIVED'::text, 'PENDING_DELETE'::text, 'DELETED'::text, 'MERGED_AWAY'::text]))),
    CONSTRAINT billing_subjects_subject_version_check CHECK ((subject_version >= 0)),
    CONSTRAINT billing_subjects_terminal_tombstoned CHECK (((state = ANY (ARRAY['DELETED'::text, 'MERGED_AWAY'::text])) = (tombstoned_at IS NOT NULL)))
);

CREATE TABLE {{SCHEMA}}.charge_correction_states (
    charge_event_id text NOT NULL,
    execution_id text NOT NULL,
    version bigint DEFAULT 0 NOT NULL,
    settled_rated numeric(24,12) NOT NULL,
    settled_charge numeric(24,12) NOT NULL,
    authorized_amount numeric(24,12) NOT NULL,
    booked_loss numeric(24,12) DEFAULT 0 NOT NULL,
    issued_credit numeric(24,12) DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT charge_correction_states_authorized_amount_check CHECK ((authorized_amount > (0)::numeric)),
    CONSTRAINT charge_correction_states_baseline_capped CHECK ((settled_charge = LEAST(settled_rated, authorized_amount))),
    CONSTRAINT charge_correction_states_booked_loss_check CHECK ((booked_loss >= (0)::numeric)),
    CONSTRAINT charge_correction_states_credit_within_charge CHECK ((issued_credit <= settled_charge)),
    CONSTRAINT charge_correction_states_execution_id_check CHECK ((execution_id <> ''::text)),
    CONSTRAINT charge_correction_states_issued_credit_check CHECK ((issued_credit >= (0)::numeric)),
    CONSTRAINT charge_correction_states_settled_charge_check CHECK ((settled_charge >= (0)::numeric)),
    CONSTRAINT charge_correction_states_settled_rated_check CHECK ((settled_rated >= (0)::numeric)),
    CONSTRAINT charge_correction_states_version_check CHECK ((version >= 0))
);

CREATE TABLE {{SCHEMA}}.charge_corrections (
    charge_event_id text NOT NULL,
    evidence_id text NOT NULL,
    execution_id text NOT NULL,
    revised_rated numeric(24,12) NOT NULL,
    state_version bigint NOT NULL,
    cumulative_credit numeric(24,12) NOT NULL,
    effective_net_payment numeric(24,12) NOT NULL,
    cumulative_loss numeric(24,12) NOT NULL,
    obligation_record_realized_loss numeric(24,12) DEFAULT 0 NOT NULL,
    obligation_reduce_booked_loss numeric(24,12) DEFAULT 0 NOT NULL,
    obligation_issue_customer_credit numeric(24,12) DEFAULT 0 NOT NULL,
    obligation_trip_breaker boolean DEFAULT false NOT NULL,
    obligation_alert_platform_loss boolean DEFAULT false NOT NULL,
    applied_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT charge_corrections_cumulative_credit_check CHECK ((cumulative_credit >= (0)::numeric)),
    CONSTRAINT charge_corrections_cumulative_loss_check CHECK ((cumulative_loss >= (0)::numeric)),
    CONSTRAINT charge_corrections_evidence_id_check CHECK ((evidence_id <> ''::text)),
    CONSTRAINT charge_corrections_execution_id_check CHECK ((execution_id <> ''::text)),
    CONSTRAINT charge_corrections_net_nonnegative CHECK ((effective_net_payment >= (0)::numeric)),
    CONSTRAINT charge_corrections_obligation_issue_customer_credit_check CHECK ((obligation_issue_customer_credit >= (0)::numeric)),
    CONSTRAINT charge_corrections_obligation_record_realized_loss_check CHECK ((obligation_record_realized_loss >= (0)::numeric)),
    CONSTRAINT charge_corrections_obligation_reduce_booked_loss_check CHECK ((obligation_reduce_booked_loss >= (0)::numeric)),
    CONSTRAINT charge_corrections_one_loss_direction CHECK (((obligation_record_realized_loss = (0)::numeric) OR (obligation_reduce_booked_loss = (0)::numeric))),
    CONSTRAINT charge_corrections_revised_rated_check CHECK ((revised_rated >= (0)::numeric)),
    CONSTRAINT charge_corrections_state_version_check CHECK ((state_version >= 0))
);

CREATE TABLE {{SCHEMA}}.credit_authorizations (
    charge_event_id text NOT NULL,
    wallet_id uuid,
    org_public_id text,
    state text NOT NULL,
    is_tombstone boolean DEFAULT false NOT NULL,
    max_amount numeric(24,12),
    currency text,
    pricing_version text,
    operation_epoch timestamp with time zone NOT NULL,
    create_op_id text,
    highest_fence_seen bigint DEFAULT 0 NOT NULL,
    deadline_at timestamp with time zone,
    resolution text,
    resolved_at timestamp with time zone,
    resolution_fence_token bigint,
    execution_id text,
    client_request_id text,
    rated_actual_known boolean,
    rated_actual numeric(24,12),
    customer_charge numeric(24,12),
    authorized_amount_asserted numeric(24,12),
    loss_kind text,
    loss_amount numeric(24,12),
    loss_estimate numeric(24,12),
    exposure_bound numeric(24,12),
    release_reason text,
    evidence_kind text,
    settlement_policy_version text,
    resolution_operation_epoch timestamp with time zone,
    resolution_occurred_at timestamp with time zone,
    obligation_trip_breaker boolean DEFAULT false NOT NULL,
    obligation_alert_loss boolean DEFAULT false NOT NULL,
    obligation_realized_loss numeric(24,12) DEFAULT 0 NOT NULL,
    strand_reason text,
    stranded_at timestamp with time zone,
    cancel_reason text,
    non_contact_proof text,
    cancelled_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT credit_authorizations_cancel_reason CHECK (((state <> 'CANCELLED'::text) OR ((cancelled_at IS NOT NULL) AND (cancel_reason IS NOT NULL)))),
    CONSTRAINT credit_authorizations_capture_shape CHECK (((resolution IS DISTINCT FROM 'CAPTURE'::text) OR ((COALESCE(release_reason, ''::text) = ''::text) AND (COALESCE(evidence_kind, ''::text) = ''::text)))),
    CONSTRAINT credit_authorizations_capture_within_ceiling CHECK (((state <> 'CAPTURED'::text) OR ((resolution IS NOT NULL) AND (resolution = 'CAPTURE'::text) AND (customer_charge IS NOT NULL) AND (customer_charge >= (0)::numeric) AND (max_amount IS NOT NULL) AND (customer_charge <= max_amount) AND (rated_actual_known IS NOT NULL) AND (rated_actual IS NOT NULL) AND (authorized_amount_asserted IS NOT NULL) AND (authorized_amount_asserted = max_amount) AND (loss_kind IS NOT NULL)))),
    CONSTRAINT credit_authorizations_charge_event_id_check CHECK (((length(charge_event_id) >= 1) AND (length(charge_event_id) <= 128))),
    CONSTRAINT credit_authorizations_evidence_kind_check CHECK ((evidence_kind = ANY (ARRAY[''::text, 'absent'::text, 'partial'::text, 'authoritative'::text]))),
    CONSTRAINT credit_authorizations_exposure_equals_ceiling CHECK (((loss_kind IS DISTINCT FROM 'EXPOSURE_ONLY'::text) OR ((exposure_bound IS NOT NULL) AND (max_amount IS NOT NULL) AND (max_amount > (0)::numeric) AND (exposure_bound = max_amount)))),
    CONSTRAINT credit_authorizations_exposure_not_captured CHECK (((loss_kind <> 'EXPOSURE_ONLY'::text) OR (resolution = 'RELEASE'::text))),
    CONSTRAINT credit_authorizations_highest_fence_seen_check CHECK ((highest_fence_seen >= 0)),
    CONSTRAINT credit_authorizations_live_shape CHECK ((is_tombstone OR ((wallet_id IS NOT NULL) AND (org_public_id IS NOT NULL) AND (max_amount IS NOT NULL) AND (max_amount > (0)::numeric) AND (currency IS NOT NULL) AND (pricing_version IS NOT NULL)))),
    CONSTRAINT credit_authorizations_loss_discriminated CHECK (((loss_kind IS NULL) OR ((loss_kind = 'NONE'::text) AND (loss_amount IS NULL) AND (loss_estimate IS NULL) AND (exposure_bound IS NULL)) OR ((loss_kind = 'REALIZED'::text) AND (loss_amount IS NOT NULL) AND (loss_amount > (0)::numeric) AND (loss_estimate IS NULL) AND (exposure_bound IS NULL)) OR ((loss_kind = 'ESTIMATED'::text) AND (loss_estimate IS NOT NULL) AND (loss_estimate > (0)::numeric) AND (loss_amount IS NULL) AND (exposure_bound IS NULL)) OR ((loss_kind = 'EXPOSURE_ONLY'::text) AND (exposure_bound IS NOT NULL) AND (exposure_bound > (0)::numeric) AND (loss_amount IS NULL) AND (loss_estimate IS NULL)))),
    CONSTRAINT credit_authorizations_loss_kind_check CHECK ((loss_kind = ANY (ARRAY['NONE'::text, 'REALIZED'::text, 'ESTIMATED'::text, 'EXPOSURE_ONLY'::text]))),
    CONSTRAINT credit_authorizations_obligation_realized_loss_check CHECK ((obligation_realized_loss >= (0)::numeric)),
    CONSTRAINT credit_authorizations_rated_known_coherent CHECK (((rated_actual_known IS NULL) OR rated_actual_known OR (COALESCE(rated_actual, (0)::numeric) = (0)::numeric))),
    CONSTRAINT credit_authorizations_release_shape CHECK (((state <> 'RELEASED'::text) OR ((resolution IS NOT NULL) AND (resolution = 'RELEASE'::text) AND (customer_charge IS NOT NULL) AND (customer_charge = (0)::numeric) AND (release_reason IS NOT NULL) AND (release_reason <> ''::text) AND (evidence_kind IS NOT NULL) AND (evidence_kind <> ''::text) AND (rated_actual_known IS NOT NULL) AND (authorized_amount_asserted IS NOT NULL) AND (authorized_amount_asserted = max_amount) AND (loss_kind IS NOT NULL)))),
    CONSTRAINT credit_authorizations_resolution_check CHECK ((resolution = ANY (ARRAY['CAPTURE'::text, 'RELEASE'::text]))),
    CONSTRAINT credit_authorizations_resolution_execution CHECK (((resolution IS NULL) OR ((execution_id IS NOT NULL) AND (execution_id <> ''::text)))),
    CONSTRAINT credit_authorizations_resolution_fenced CHECK (((resolution IS NULL) OR ((resolution_fence_token IS NOT NULL) AND (resolution_fence_token > 0)))),
    CONSTRAINT credit_authorizations_state_check CHECK ((state = ANY (ARRAY['ACTIVE'::text, 'STRANDED'::text, 'CAPTURED'::text, 'RELEASED'::text, 'CANCELLED'::text]))),
    CONSTRAINT credit_authorizations_strand_reason CHECK (((stranded_at IS NULL) = (strand_reason IS NULL))),
    CONSTRAINT credit_authorizations_terminal_resolution CHECK (((state = ANY (ARRAY['CAPTURED'::text, 'RELEASED'::text])) = (resolution IS NOT NULL))),
    CONSTRAINT credit_authorizations_tombstone_shape CHECK (((NOT is_tombstone) OR ((state = 'CANCELLED'::text) AND (wallet_id IS NULL) AND (org_public_id IS NULL) AND (max_amount IS NULL))))
);

CREATE TABLE {{SCHEMA}}.credit_grants (
    grant_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    org_public_id text NOT NULL,
    kind text NOT NULL,
    source_key text NOT NULL,
    original numeric(24,12) NOT NULL,
    spend_allocations numeric(24,12) DEFAULT 0 NOT NULL,
    refunds numeric(24,12) DEFAULT 0 NOT NULL,
    expiries numeric(24,12) DEFAULT 0 NOT NULL,
    revocation_allocations numeric(24,12) DEFAULT 0 NOT NULL,
    merge_transfers_out numeric(24,12) DEFAULT 0 NOT NULL,
    restorations numeric(24,12) DEFAULT 0 NOT NULL,
    remaining numeric(24,12) NOT NULL,
    spend_priority integer NOT NULL,
    expires_at timestamp with time zone,
    refundable_until timestamp with time zone,
    refund_reservation_state text DEFAULT 'NONE'::text NOT NULL,
    provenance jsonb DEFAULT '{}'::jsonb NOT NULL,
    original_lot_id uuid,
    expiry_extended boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    counts_as_purchased_principal boolean DEFAULT false NOT NULL,
    CONSTRAINT credit_grants_expiries_check CHECK ((expiries >= (0)::numeric)),
    CONSTRAINT credit_grants_extended_has_expiry CHECK (((NOT expiry_extended) OR (expires_at IS NOT NULL))),
    CONSTRAINT credit_grants_kind_check CHECK ((kind = ANY (ARRAY['purchased'::text, 'promotional'::text, 'manual_credit'::text, 'correction_credit'::text, 'debt_repayment_restoration'::text, 'merge_transfer'::text]))),
    CONSTRAINT credit_grants_merge_transfers_out_check CHECK ((merge_transfers_out >= (0)::numeric)),
    CONSTRAINT credit_grants_nonrefundable_kinds CHECK (((kind = ANY (ARRAY['purchased'::text, 'promotional'::text])) OR (refundable_until IS NULL))),
    CONSTRAINT credit_grants_original_check CHECK ((original > (0)::numeric)),
    CONSTRAINT credit_grants_provenance_required CHECK (((kind = ANY (ARRAY['purchased'::text, 'promotional'::text])) OR (provenance <> '{}'::jsonb))),
    CONSTRAINT credit_grants_refund_reservation_state_check CHECK ((refund_reservation_state = ANY (ARRAY['NONE'::text, 'REFUND_PENDING'::text, 'REFUNDED'::text]))),
    CONSTRAINT credit_grants_refunds_check CHECK ((refunds >= (0)::numeric)),
    CONSTRAINT credit_grants_remaining_equation CHECK ((remaining = ((((((original - spend_allocations) - refunds) - expiries) - revocation_allocations) - merge_transfers_out) + restorations))),
    CONSTRAINT credit_grants_remaining_nonneg CHECK ((remaining >= (0)::numeric)),
    CONSTRAINT credit_grants_replacement_links_original CHECK (((kind <> 'correction_credit'::text) OR (original_lot_id IS NOT NULL))),
    CONSTRAINT credit_grants_restorations_check CHECK ((restorations >= (0)::numeric)),
    CONSTRAINT credit_grants_revocation_allocations_check CHECK ((revocation_allocations >= (0)::numeric)),
    CONSTRAINT credit_grants_spend_allocations_check CHECK ((spend_allocations >= (0)::numeric))
);

CREATE TABLE {{SCHEMA}}.debt_movements (
    movement_id bigint NOT NULL,
    wallet_id uuid NOT NULL,
    org_public_id text NOT NULL,
    debt_source_id text NOT NULL,
    kind text NOT NULL,
    amount numeric(24,12) NOT NULL,
    source_id text NOT NULL,
    deposit_id text,
    deposit_terms_expires_at timestamp with time zone,
    deposit_terms_never_expires boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT debt_movements_amount_check CHECK ((amount > (0)::numeric)),
    CONSTRAINT debt_movements_deposit_id_check CHECK (((deposit_id IS NULL) OR (length(deposit_id) > 0))),
    CONSTRAINT debt_movements_kind_check CHECK ((kind = ANY (ARRAY['increase'::text, 'repayment'::text, 'compensation'::text, 'merge_out'::text, 'merge_in'::text]))),
    CONSTRAINT debt_movements_repayment_deposit CHECK (((kind = 'repayment'::text) = (deposit_id IS NOT NULL))),
    CONSTRAINT debt_movements_repayment_source CHECK (((kind <> 'repayment'::text) OR (deposit_id = source_id))),
    CONSTRAINT debt_movements_source_id_check CHECK ((length(source_id) > 0)),
    CONSTRAINT debt_movements_terms_exclusive CHECK ((NOT (deposit_terms_never_expires AND (deposit_terms_expires_at IS NOT NULL)))),
    CONSTRAINT debt_movements_terms_only_on_repayment CHECK (((kind = 'repayment'::text) OR ((deposit_terms_expires_at IS NULL) AND (NOT deposit_terms_never_expires)))),
    CONSTRAINT debt_movements_terms_present CHECK (((kind <> 'repayment'::text) OR deposit_terms_never_expires OR (deposit_terms_expires_at IS NOT NULL)))
);

CREATE SEQUENCE {{SCHEMA}}.debt_movements_movement_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.debt_movements_movement_id_seq OWNED BY {{SCHEMA}}.debt_movements.movement_id;

CREATE TABLE {{SCHEMA}}.debt_sources (
    debt_source_id text NOT NULL,
    wallet_id uuid NOT NULL,
    org_public_id text NOT NULL,
    origin_kind text NOT NULL,
    outstanding numeric(24,12) NOT NULL,
    incurred_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT debt_sources_debt_source_id_check CHECK ((length(debt_source_id) > 0)),
    CONSTRAINT debt_sources_origin_kind_check CHECK ((origin_kind = ANY (ARRAY['reversal'::text, 'manual_adjustment'::text, 'merge_in'::text]))),
    CONSTRAINT debt_sources_outstanding_check CHECK ((outstanding >= (0)::numeric))
);

CREATE TABLE {{SCHEMA}}.delegation_revocations (
    jti text NOT NULL,
    revoked_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    reason text
);

COMMENT ON TABLE {{SCHEMA}}.delegation_revocations IS 'Revoked delegation JWT jtis. Read by serviceauth.SnapshotRevocation on a timer; rows self-expire at expires_at (<= now() + 300s).';

CREATE TABLE {{SCHEMA}}.deposit_disputes (
    dispute_id text NOT NULL,
    deposit_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    org_public_id text NOT NULL,
    stripe_charge_id text NOT NULL,
    stripe_payment_intent_id text,
    livemode boolean NOT NULL,
    provider_status text NOT NULL,
    reason text,
    amount_minor bigint NOT NULL,
    currency text NOT NULL,
    amount numeric(24,12) NOT NULL,
    opened_at timestamp with time zone NOT NULL,
    evidence_due_at timestamp with time zone,
    state text NOT NULL,
    state_at timestamp with time zone DEFAULT now() NOT NULL,
    closed_at timestamp with time zone,
    debit_settled_at timestamp with time zone,
    debited_amount numeric(24,12) DEFAULT 0 NOT NULL,
    platform_loss_amount numeric(24,12) DEFAULT 0 NOT NULL,
    compensated_at timestamp with time zone,
    compensated_amount numeric(24,12) DEFAULT 0 NOT NULL,
    debit_wallet_version bigint,
    last_reread_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    provider text DEFAULT 'stripe'::text NOT NULL,
    CONSTRAINT ck_deposit_disputes_provider CHECK ((provider = ANY (ARRAY['stripe'::text, 'airwallex'::text]))),
    CONSTRAINT deposit_disputes_amount_check CHECK ((amount >= (0)::numeric)),
    CONSTRAINT deposit_disputes_amount_minor_check CHECK ((amount_minor >= 0)),
    CONSTRAINT deposit_disputes_closed_iff_terminal CHECK (((closed_at IS NOT NULL) = (state = ANY (ARRAY['WON'::text, 'LOST'::text, 'PREVENTED'::text])))),
    CONSTRAINT deposit_disputes_compensated_amount_check CHECK ((compensated_amount >= (0)::numeric)),
    CONSTRAINT deposit_disputes_compensation_pair CHECK (((compensated_at IS NULL) = (compensated_amount = (0)::numeric))),
    CONSTRAINT deposit_disputes_compensation_within_debit CHECK ((compensated_amount <= debited_amount)),
    CONSTRAINT deposit_disputes_currency_check CHECK (((currency = upper(currency)) AND (length(currency) = 3))),
    CONSTRAINT deposit_disputes_debit_accounts_for_amount CHECK (((debit_settled_at IS NULL) OR ((debited_amount + platform_loss_amount) = amount))),
    CONSTRAINT deposit_disputes_debit_decided CHECK (((debit_settled_at IS NOT NULL) OR ((debited_amount = (0)::numeric) AND (platform_loss_amount = (0)::numeric)))),
    CONSTRAINT deposit_disputes_debited_amount_check CHECK ((debited_amount >= (0)::numeric)),
    CONSTRAINT deposit_disputes_dispute_id_check CHECK (((length(dispute_id) >= 1) AND (length(dispute_id) <= 255))),
    CONSTRAINT deposit_disputes_platform_loss_amount_check CHECK ((platform_loss_amount >= (0)::numeric)),
    CONSTRAINT deposit_disputes_provider_status_check CHECK ((length(provider_status) > 0)),
    CONSTRAINT deposit_disputes_state_check CHECK ((state = ANY (ARRAY['WARNING'::text, 'WARNING_CLOSED'::text, 'NEEDS_RESPONSE'::text, 'UNDER_REVIEW'::text, 'WON'::text, 'LOST'::text, 'PREVENTED'::text]))),
    CONSTRAINT deposit_disputes_stripe_charge_id_check CHECK ((length(stripe_charge_id) > 0))
);

CREATE TABLE {{SCHEMA}}.deposits (
    deposit_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    org_public_id text NOT NULL,
    payment_status text DEFAULT 'CREATED'::text NOT NULL,
    payment_status_at timestamp with time zone DEFAULT now() NOT NULL,
    payment_failure_code text,
    payment_failure_message text,
    credited_principal numeric(24,12) DEFAULT 0 NOT NULL,
    credited_at timestamp with time zone,
    debt_repaid_amount numeric(24,12) DEFAULT 0 NOT NULL,
    grant_id uuid,
    refunded_total numeric(24,12) DEFAULT 0 NOT NULL,
    fee_schedule_id text NOT NULL,
    quote_currency text NOT NULL,
    principal_minor bigint NOT NULL,
    fee_minor bigint NOT NULL,
    tax_minor bigint DEFAULT 0 NOT NULL,
    gross_minor bigint NOT NULL,
    principal_amount numeric(24,12) NOT NULL,
    quoted_at timestamp with time zone DEFAULT now() NOT NULL,
    credit_expires_at timestamp with time zone,
    credit_refundable_until timestamp with time zone,
    livemode boolean NOT NULL,
    stripe_customer_id text,
    stripe_checkout_session_id text,
    stripe_payment_intent_id text,
    stripe_charge_id text,
    stripe_balance_transaction_id text,
    callback_token_hash text,
    callback_token_expires_at timestamp with time zone,
    reconcile_attempts integer DEFAULT 0 NOT NULL,
    next_reconcile_at timestamp with time zone DEFAULT now() NOT NULL,
    last_reconciled_at timestamp with time zone,
    last_error text,
    manually_closed_at timestamp with time zone,
    manual_close_reason text,
    manual_close_actor text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    parked_at timestamp with time zone,
    park_reason text,
    reversed_total numeric(24,12) DEFAULT 0 NOT NULL,
    reversal_compensated_total numeric(24,12) DEFAULT 0 NOT NULL,
    reversible_exposure numeric(24,12) GENERATED ALWAYS AS ((((credited_principal - refunded_total) - reversed_total) + reversal_compensated_total)) STORED NOT NULL,
    deposit_kind text DEFAULT 'checkout'::text NOT NULL,
    stripe_receipt_url text,
    card_brand text,
    card_last4 text,
    provider text DEFAULT 'stripe'::text NOT NULL,
    CONSTRAINT ck_deposits_provider CHECK ((provider = ANY (ARRAY['stripe'::text, 'airwallex'::text]))),
    CONSTRAINT deposits_callback_token_hash_check CHECK (((callback_token_hash IS NULL) OR (length(callback_token_hash) = 64))),
    CONSTRAINT deposits_callback_token_pair CHECK (((callback_token_hash IS NULL) = (callback_token_expires_at IS NULL))),
    CONSTRAINT deposits_card_last4_check CHECK (((card_last4 IS NULL) OR ((length(card_last4) >= 1) AND (length(card_last4) <= 4)))),
    CONSTRAINT deposits_compensated_within_reversed CHECK ((reversal_compensated_total <= reversed_total)),
    CONSTRAINT deposits_credited_all_or_nothing CHECK (((credited_principal = (0)::numeric) OR (credited_principal = principal_amount))),
    CONSTRAINT deposits_credited_at_present CHECK (((credited_principal = (0)::numeric) = (credited_at IS NULL))),
    CONSTRAINT deposits_credited_implies_succeeded CHECK (((credited_principal = (0)::numeric) OR (payment_status = 'SUCCEEDED'::text))),
    CONSTRAINT deposits_credited_principal_check CHECK ((credited_principal >= (0)::numeric)),
    CONSTRAINT deposits_debt_repaid_amount_check CHECK ((debt_repaid_amount >= (0)::numeric)),
    CONSTRAINT deposits_debt_within_principal CHECK ((debt_repaid_amount <= credited_principal)),
    CONSTRAINT deposits_deposit_kind_check CHECK ((deposit_kind = ANY (ARRAY['checkout'::text, 'elements'::text, 'auto_topup'::text]))),
    CONSTRAINT deposits_exposure_nonneg CHECK (((((credited_principal - refunded_total) - reversed_total) + reversal_compensated_total) >= (0)::numeric)),
    CONSTRAINT deposits_failure_reason CHECK (((payment_status = ANY (ARRAY['FAILED'::text, 'CANCELLED'::text])) OR ((payment_failure_code IS NULL) AND (payment_failure_message IS NULL)))),
    CONSTRAINT deposits_fee_minor_check CHECK ((fee_minor >= 0)),
    CONSTRAINT deposits_grant_iff_spendable CHECK (((grant_id IS NOT NULL) = (credited_principal > debt_repaid_amount))),
    CONSTRAINT deposits_gross_is_sum CHECK ((gross_minor = ((principal_minor + fee_minor) + tax_minor))),
    CONSTRAINT deposits_gross_minor_check CHECK ((gross_minor > 0)),
    CONSTRAINT deposits_manual_close_reason CHECK (((manually_closed_at IS NULL) = (manual_close_reason IS NULL))),
    CONSTRAINT deposits_park_not_credited CHECK (((parked_at IS NULL) OR (credited_principal = (0)::numeric))),
    CONSTRAINT deposits_park_reason CHECK (((parked_at IS NULL) = (park_reason IS NULL))),
    CONSTRAINT deposits_payment_status_check CHECK ((payment_status = ANY (ARRAY['CREATED'::text, 'CHECKOUT_CREATED'::text, 'PROCESSING'::text, 'REQUIRES_ACTION'::text, 'SUCCEEDED'::text, 'FAILED'::text, 'CANCELLED'::text]))),
    CONSTRAINT deposits_principal_amount_check CHECK ((principal_amount > (0)::numeric)),
    CONSTRAINT deposits_principal_minor_check CHECK ((principal_minor > 0)),
    CONSTRAINT deposits_quote_currency_check CHECK (((quote_currency = upper(quote_currency)) AND (length(quote_currency) = 3))),
    CONSTRAINT deposits_reconcile_attempts_check CHECK ((reconcile_attempts >= 0)),
    CONSTRAINT deposits_refund_within_credited CHECK ((refunded_total <= credited_principal)),
    CONSTRAINT deposits_refunded_total_check CHECK ((refunded_total >= (0)::numeric)),
    CONSTRAINT deposits_reversal_compensated_total_check CHECK ((reversal_compensated_total >= (0)::numeric)),
    CONSTRAINT deposits_reversed_total_check CHECK ((reversed_total >= (0)::numeric)),
    CONSTRAINT deposits_succeeded_iff_credited CHECK (((payment_status = 'SUCCEEDED'::text) = (credited_principal > (0)::numeric))),
    CONSTRAINT deposits_tax_minor_check CHECK ((tax_minor >= 0))
);

CREATE TABLE {{SCHEMA}}.dispute_discovery_watermarks (
    provider text NOT NULL,
    updated_at timestamp with time zone NOT NULL,
    window_seconds integer NOT NULL,
    advanced_at timestamp with time zone,
    CONSTRAINT dispute_discovery_watermarks_provider_check CHECK ((provider = ANY (ARRAY['stripe'::text, 'airwallex'::text]))),
    CONSTRAINT dispute_discovery_watermarks_window_seconds_check CHECK ((window_seconds > 0))
);

CREATE TABLE {{SCHEMA}}.external_refund_settlements (
    provider_refund_id text NOT NULL,
    deposit_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    org_public_id text NOT NULL,
    refund_amount numeric(24,12) NOT NULL,
    reversal_amount numeric(24,12) NOT NULL,
    platform_loss numeric(24,12) NOT NULL,
    reconstructed boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone NOT NULL,
    provider text DEFAULT 'stripe'::text NOT NULL,
    CONSTRAINT ck_external_refund_settlements_provider CHECK ((provider = ANY (ARRAY['stripe'::text, 'airwallex'::text]))),
    CONSTRAINT ck_external_refund_split CHECK (((reversal_amount + platform_loss) = refund_amount)),
    CONSTRAINT external_refund_settlements_platform_loss_check CHECK ((platform_loss >= (0)::numeric)),
    CONSTRAINT external_refund_settlements_refund_amount_check CHECK ((refund_amount > (0)::numeric)),
    CONSTRAINT external_refund_settlements_reversal_amount_check CHECK ((reversal_amount >= (0)::numeric))
);

CREATE TABLE {{SCHEMA}}.fee_schedules (
    fee_schedule_id text NOT NULL,
    version integer NOT NULL,
    currency text NOT NULL,
    effective_from timestamp with time zone NOT NULL,
    effective_to timestamp with time zone,
    percentage_rate numeric(9,6) NOT NULL,
    min_fee_minor bigint NOT NULL,
    min_principal_minor bigint NOT NULL,
    max_principal_minor bigint NOT NULL,
    minor_unit_scale smallint DEFAULT 2 NOT NULL,
    rounding_mode text NOT NULL,
    collects_tax boolean DEFAULT false NOT NULL,
    notes text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    applies_to text DEFAULT 'any'::text NOT NULL,
    CONSTRAINT fee_schedules_applies_to_check CHECK ((applies_to = ANY (ARRAY['any'::text, 'personal'::text, 'organization'::text]))),
    CONSTRAINT fee_schedules_bounds_ordered CHECK ((max_principal_minor >= min_principal_minor)),
    CONSTRAINT fee_schedules_currency_check CHECK (((currency = upper(currency)) AND (length(currency) = 3))),
    CONSTRAINT fee_schedules_fee_schedule_id_check CHECK (((length(fee_schedule_id) >= 1) AND (length(fee_schedule_id) <= 64))),
    CONSTRAINT fee_schedules_max_principal_minor_check CHECK ((max_principal_minor > 0)),
    CONSTRAINT fee_schedules_min_fee_minor_check CHECK ((min_fee_minor >= 0)),
    CONSTRAINT fee_schedules_min_principal_minor_check CHECK ((min_principal_minor > 0)),
    CONSTRAINT fee_schedules_minor_unit_scale_check CHECK (((minor_unit_scale >= 0) AND (minor_unit_scale <= 6))),
    CONSTRAINT fee_schedules_percentage_rate_check CHECK (((percentage_rate >= (0)::numeric) AND (percentage_rate < (1)::numeric))),
    CONSTRAINT fee_schedules_rounding_mode_check CHECK ((rounding_mode = ANY (ARRAY['half_up'::text, 'ceil'::text, 'floor'::text]))),
    CONSTRAINT fee_schedules_version_check CHECK ((version >= 1)),
    CONSTRAINT fee_schedules_window_ordered CHECK (((effective_to IS NULL) OR (effective_to > effective_from)))
);

CREATE TABLE {{SCHEMA}}.grant_allocations (
    allocation_id bigint NOT NULL,
    grant_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    kind text NOT NULL,
    source_id text NOT NULL,
    ordinal integer DEFAULT 0 NOT NULL,
    amount numeric(24,12) NOT NULL,
    corrected_amount numeric(24,12) DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT grant_allocations_amount_check CHECK ((amount > (0)::numeric)),
    CONSTRAINT grant_allocations_corrected_amount_check CHECK ((corrected_amount >= (0)::numeric)),
    CONSTRAINT grant_allocations_corrected_capped CHECK ((corrected_amount <= amount)),
    CONSTRAINT grant_allocations_corrected_only_spend CHECK (((corrected_amount = (0)::numeric) OR (kind = 'spend'::text))),
    CONSTRAINT grant_allocations_kind_check CHECK ((kind = ANY (ARRAY['spend'::text, 'refund'::text, 'expiry'::text, 'revocation'::text, 'restoration'::text, 'merge_transfer_out'::text]))),
    CONSTRAINT grant_allocations_ordinal_check CHECK ((ordinal >= 0)),
    CONSTRAINT grant_allocations_source_id_check CHECK ((length(source_id) > 0))
);

CREATE SEQUENCE {{SCHEMA}}.grant_allocations_allocation_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.grant_allocations_allocation_id_seq OWNED BY {{SCHEMA}}.grant_allocations.allocation_id;

CREATE TABLE {{SCHEMA}}.ledger_effects (
    effect_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    org_public_id text NOT NULL,
    effect_type text NOT NULL,
    source_id text NOT NULL,
    amount numeric(24,12) NOT NULL,
    currency text DEFAULT 'USD'::text NOT NULL,
    linked_charge_event_id text,
    linked_effect_id uuid,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ledger_effects_amount_check CHECK ((amount <> (0)::numeric)),
    CONSTRAINT ledger_effects_charge_link CHECK (((effect_type <> ALL (ARRAY['spend_capture'::text, 'charge_correction_credit'::text])) OR (linked_charge_event_id IS NOT NULL))),
    CONSTRAINT ledger_effects_currency_check CHECK ((currency = upper(currency))),
    CONSTRAINT ledger_effects_effect_type_check CHECK ((effect_type = ANY (ARRAY['deposit_credit'::text, 'debt_repayment'::text, 'spend_capture'::text, 'charge_correction_credit'::text, 'refund_debit'::text, 'expiry_debit'::text, 'reversal'::text, 'reversal_compensation'::text, 'manual_adjustment'::text, 'merge_value_out'::text, 'merge_value_in'::text, 'merge_debt_out'::text, 'merge_debt_in'::text]))),
    CONSTRAINT ledger_effects_sign_matches_type CHECK (
CASE effect_type
    WHEN 'deposit_credit'::text THEN (amount > (0)::numeric)
    WHEN 'debt_repayment'::text THEN (amount > (0)::numeric)
    WHEN 'spend_capture'::text THEN (amount < (0)::numeric)
    WHEN 'charge_correction_credit'::text THEN (amount > (0)::numeric)
    WHEN 'refund_debit'::text THEN (amount < (0)::numeric)
    WHEN 'expiry_debit'::text THEN (amount < (0)::numeric)
    WHEN 'reversal'::text THEN (amount < (0)::numeric)
    WHEN 'reversal_compensation'::text THEN (amount > (0)::numeric)
    WHEN 'manual_adjustment'::text THEN (amount <> (0)::numeric)
    WHEN 'merge_value_out'::text THEN (amount < (0)::numeric)
    WHEN 'merge_value_in'::text THEN (amount > (0)::numeric)
    WHEN 'merge_debt_out'::text THEN (amount > (0)::numeric)
    WHEN 'merge_debt_in'::text THEN (amount < (0)::numeric)
    ELSE false
END),
    CONSTRAINT ledger_effects_source_id_check CHECK ((length(source_id) > 0))
);

CREATE TABLE {{SCHEMA}}.payment_events (
    provider_event_id text NOT NULL,
    provider text DEFAULT 'stripe'::text NOT NULL,
    event_type text NOT NULL,
    livemode boolean NOT NULL,
    api_version text,
    payload jsonb NOT NULL,
    state text DEFAULT 'received'::text NOT NULL,
    settlement_command text,
    deposit_id uuid,
    claimed_by text,
    claimed_at timestamp with time zone,
    claim_expires_at timestamp with time zone,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    processed_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    claim_generation bigint DEFAULT 0 NOT NULL,
    replayed_at timestamp with time zone,
    replayed_by text,
    outcome text,
    outcome_detail text,
    dispute_id text,
    blocked_on_deposit_id uuid,
    CONSTRAINT payment_events_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT payment_events_claim_shape CHECK (((state <> 'processing'::text) OR ((claimed_by IS NOT NULL) AND (claim_expires_at IS NOT NULL)))),
    CONSTRAINT payment_events_dispute_id_check CHECK (((dispute_id IS NULL) OR ((length(dispute_id) >= 1) AND (length(dispute_id) <= 255)))),
    CONSTRAINT payment_events_event_type_check CHECK ((length(event_type) > 0)),
    CONSTRAINT payment_events_failed_has_error CHECK (((state <> 'failed'::text) OR (last_error IS NOT NULL))),
    CONSTRAINT payment_events_outcome_check CHECK (((outcome IS NULL) OR (length(outcome) > 0))),
    CONSTRAINT payment_events_processed_at CHECK (((state = 'processed'::text) = (processed_at IS NOT NULL))),
    CONSTRAINT payment_events_provider_check CHECK ((length(provider) > 0)),
    CONSTRAINT payment_events_provider_event_id_check CHECK (((length(provider_event_id) >= 1) AND (length(provider_event_id) <= 255))),
    CONSTRAINT payment_events_replay_pair CHECK (((replayed_at IS NULL) = (replayed_by IS NULL))),
    CONSTRAINT payment_events_state_check CHECK ((state = ANY (ARRAY['received'::text, 'processing'::text, 'processed'::text, 'failed'::text])))
);

CREATE TABLE {{SCHEMA}}.payment_methods (
    payment_method_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    org_public_id text NOT NULL,
    stripe_payment_method_id text NOT NULL,
    brand text DEFAULT ''::text NOT NULL,
    last4 text DEFAULT ''::text NOT NULL,
    exp_month integer DEFAULT 0 NOT NULL,
    exp_year integer DEFAULT 0 NOT NULL,
    is_default boolean DEFAULT false NOT NULL,
    attached_at timestamp with time zone NOT NULL,
    detached_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    provider text DEFAULT 'stripe'::text NOT NULL,
    CONSTRAINT ck_payment_methods_provider CHECK ((provider = ANY (ARRAY['stripe'::text, 'airwallex'::text]))),
    CONSTRAINT payment_methods_default_attached CHECK (((NOT is_default) OR (detached_at IS NULL))),
    CONSTRAINT payment_methods_exp_month_check CHECK (((exp_month >= 0) AND (exp_month <= 12))),
    CONSTRAINT payment_methods_exp_year_check CHECK ((exp_year >= 0)),
    CONSTRAINT payment_methods_last4_check CHECK ((length(last4) <= 4)),
    CONSTRAINT payment_methods_stripe_payment_method_id_check CHECK (((length(stripe_payment_method_id) >= 1) AND (length(stripe_payment_method_id) <= 255)))
);

CREATE TABLE {{SCHEMA}}.purchase_operations (
    purchase_operation_id uuid NOT NULL,
    org_public_id text NOT NULL,
    wallet_id uuid NOT NULL,
    client_op_key text NOT NULL,
    request_hash text NOT NULL,
    deposit_id uuid NOT NULL,
    stripe_idempotency_key text NOT NULL,
    response jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    provider_request jsonb,
    provider text DEFAULT 'stripe'::text NOT NULL,
    provider_idempotency_key_sent text,
    provider_confirm_request jsonb,
    provider_confirm_idempotency_key_sent text,
    CONSTRAINT ck_purchase_operations_provider CHECK ((provider = ANY (ARRAY['stripe'::text, 'airwallex'::text]))),
    CONSTRAINT purchase_operations_client_op_key_check CHECK (((length(client_op_key) >= 1) AND (length(client_op_key) <= 255))),
    CONSTRAINT purchase_operations_request_hash_check CHECK ((length(request_hash) = 64)),
    CONSTRAINT purchase_operations_stripe_idempotency_key_check CHECK (((length(stripe_idempotency_key) >= 1) AND (length(stripe_idempotency_key) <= 255)))
);

CREATE TABLE {{SCHEMA}}.refund_orders (
    refund_order_id uuid NOT NULL,
    deposit_id uuid NOT NULL,
    wallet_id uuid NOT NULL,
    org_public_id text NOT NULL,
    grant_id uuid NOT NULL,
    state text NOT NULL,
    state_at timestamp with time zone DEFAULT now() NOT NULL,
    amount numeric(24,12) NOT NULL,
    amount_minor bigint NOT NULL,
    currency text NOT NULL,
    provider_idempotency_key text NOT NULL,
    provider_request jsonb NOT NULL,
    provider_refund_id text,
    provider_refund_status text,
    requested_at timestamp with time zone,
    last_attempt_at timestamp with time zone,
    attempts integer DEFAULT 0 NOT NULL,
    settled_at timestamp with time zone,
    effect_id uuid,
    failed_at timestamp with time zone,
    failure_reason text,
    actor text NOT NULL,
    reason text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    on_behalf_of text,
    provider text DEFAULT 'stripe'::text NOT NULL,
    refund_state text,
    provider_idempotency_key_sent text,
    CONSTRAINT ck_refund_orders_provider CHECK ((provider = ANY (ARRAY['stripe'::text, 'airwallex'::text]))),
    CONSTRAINT ck_refund_orders_refund_state CHECK (((refund_state IS NULL) OR (refund_state = ANY (ARRAY['pending'::text, 'succeeded'::text, 'failed'::text, 'canceled'::text])))),
    CONSTRAINT refund_orders_actor_check CHECK ((length(actor) > 0)),
    CONSTRAINT refund_orders_amount_check CHECK ((amount > (0)::numeric)),
    CONSTRAINT refund_orders_amount_minor_check CHECK ((amount_minor > 0)),
    CONSTRAINT refund_orders_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT refund_orders_currency_check CHECK (((currency = upper(currency)) AND (length(currency) = 3))),
    CONSTRAINT refund_orders_failed_stamp CHECK (((state = 'FAILED'::text) = (failed_at IS NOT NULL))),
    CONSTRAINT refund_orders_failure_reason CHECK (((failed_at IS NULL) = (failure_reason IS NULL))),
    CONSTRAINT refund_orders_on_behalf_of_check CHECK (((on_behalf_of IS NULL) OR ((length(on_behalf_of) >= 1) AND (length(on_behalf_of) <= 255)))),
    CONSTRAINT refund_orders_provider_idempotency_key_check CHECK ((length(provider_idempotency_key) > 0)),
    CONSTRAINT refund_orders_provider_refund_id_check CHECK (((provider_refund_id IS NULL) OR ((length(provider_refund_id) >= 1) AND (length(provider_refund_id) <= 255)))),
    CONSTRAINT refund_orders_reason_check CHECK ((length(reason) > 0)),
    CONSTRAINT refund_orders_refund_id_requires_request CHECK (((provider_refund_id IS NULL) OR (state <> 'PENDING'::text))),
    CONSTRAINT refund_orders_requested_stamp CHECK (
CASE state
    WHEN 'PENDING'::text THEN (requested_at IS NULL)
    WHEN 'PROVIDER_REQUESTED'::text THEN (requested_at IS NOT NULL)
    WHEN 'SUCCEEDED'::text THEN (requested_at IS NOT NULL)
    WHEN 'FAILED'::text THEN true
    ELSE false
END),
    CONSTRAINT refund_orders_settled_stamp CHECK (((state = 'SUCCEEDED'::text) = (settled_at IS NOT NULL))),
    CONSTRAINT refund_orders_state_check CHECK ((state = ANY (ARRAY['PENDING'::text, 'PROVIDER_REQUESTED'::text, 'SUCCEEDED'::text, 'FAILED'::text]))),
    CONSTRAINT refund_orders_succeeded_iff_effect CHECK (((state = 'SUCCEEDED'::text) = (effect_id IS NOT NULL))),
    CONSTRAINT refund_orders_succeeded_names_refund CHECK (((state <> 'SUCCEEDED'::text) OR (provider_refund_id IS NOT NULL))),
    CONSTRAINT refund_orders_succeeded_status CHECK (((state <> 'SUCCEEDED'::text) OR (COALESCE(refund_state, ''::text) = 'succeeded'::text)))
);

COMMENT ON COLUMN {{SCHEMA}}.refund_orders.on_behalf_of IS 'The human the operator acted for, as the request body named them. Descriptive only; the audited principal is actor.';

CREATE TABLE {{SCHEMA}}.setup_intent_operations (
    org_public_id text NOT NULL,
    wallet_id uuid NOT NULL,
    client_op_key text NOT NULL,
    stripe_idempotency_key text NOT NULL,
    stripe_setup_intent_id text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    provider text DEFAULT 'stripe'::text NOT NULL,
    provider_request jsonb,
    provider_idempotency_key_sent text,
    attempts integer DEFAULT 0 NOT NULL,
    CONSTRAINT ck_setup_intent_operations_provider CHECK ((provider = ANY (ARRAY['stripe'::text, 'airwallex'::text]))),
    CONSTRAINT setup_intent_operations_client_op_key_check CHECK (((length(client_op_key) >= 1) AND (length(client_op_key) <= 255))),
    CONSTRAINT setup_intent_operations_stripe_idempotency_key_check CHECK (((length(stripe_idempotency_key) >= 1) AND (length(stripe_idempotency_key) <= 255)))
);

CREATE TABLE {{SCHEMA}}.shedlock (
    name text NOT NULL,
    lock_until timestamp with time zone NOT NULL,
    locked_at timestamp with time zone DEFAULT now() NOT NULL,
    locked_by text NOT NULL
);

CREATE TABLE {{SCHEMA}}.wallet_freeze_holds (
    hold_id bigint NOT NULL,
    wallet_id uuid NOT NULL,
    org_public_id text NOT NULL,
    hold_kind text NOT NULL,
    hold_key text NOT NULL,
    reason text NOT NULL,
    actor text,
    placed_at timestamp with time zone DEFAULT now() NOT NULL,
    released_at timestamp with time zone,
    release_reason text,
    release_actor text,
    force_released boolean DEFAULT false NOT NULL,
    release_wallet_version bigint,
    CONSTRAINT wallet_freeze_holds_force_implies_release CHECK (((force_released IS FALSE) OR (released_at IS NOT NULL))),
    CONSTRAINT wallet_freeze_holds_hold_key_check CHECK (((length(hold_key) >= 1) AND (length(hold_key) <= 255))),
    CONSTRAINT wallet_freeze_holds_hold_kind_check CHECK ((hold_kind = ANY (ARRAY['dispute'::text, 'lifecycle'::text, 'manual'::text, 'legacy'::text]))),
    CONSTRAINT wallet_freeze_holds_reason_check CHECK ((length(reason) > 0)),
    CONSTRAINT wallet_freeze_holds_release_after_place CHECK (((released_at IS NULL) OR (released_at >= placed_at))),
    CONSTRAINT wallet_freeze_holds_release_pair CHECK (((released_at IS NULL) = (release_reason IS NULL)))
);

CREATE SEQUENCE {{SCHEMA}}.wallet_freeze_holds_hold_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.wallet_freeze_holds_hold_id_seq OWNED BY {{SCHEMA}}.wallet_freeze_holds.hold_id;

CREATE TABLE {{SCHEMA}}.wallet_provider_customers (
    wallet_id uuid NOT NULL,
    provider text NOT NULL,
    provider_customer_id text,
    state text NOT NULL,
    provider_request jsonb,
    provider_idempotency_key text,
    provider_idempotency_key_sent text,
    attempts integer DEFAULT 0 NOT NULL,
    park_reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    bound_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_wallet_provider_customers_bound_at CHECK (((state = 'bound'::text) = (bound_at IS NOT NULL))),
    CONSTRAINT ck_wallet_provider_customers_bound_has_id CHECK (((state = 'bound'::text) = (provider_customer_id IS NOT NULL))),
    CONSTRAINT wallet_provider_customers_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT wallet_provider_customers_provider_check CHECK ((provider = ANY (ARRAY['stripe'::text, 'airwallex'::text]))),
    CONSTRAINT wallet_provider_customers_provider_customer_id_check CHECK (((provider_customer_id IS NULL) OR ((length(provider_customer_id) >= 1) AND (length(provider_customer_id) <= 255)))),
    CONSTRAINT wallet_provider_customers_provider_idempotency_key_check CHECK (((provider_idempotency_key IS NULL) OR ((length(provider_idempotency_key) >= 1) AND (length(provider_idempotency_key) <= 255)))),
    CONSTRAINT wallet_provider_customers_state_check CHECK ((state = ANY (ARRAY['creating'::text, 'bound'::text, 'parked'::text])))
);

CREATE TABLE {{SCHEMA}}.wallets (
    wallet_id uuid NOT NULL,
    org_public_id text NOT NULL,
    stripe_customer_id text,
    activation_state text DEFAULT 'DISABLED'::text NOT NULL,
    activation_epoch bigint DEFAULT 0 NOT NULL,
    activation_effective_at timestamp with time zone,
    frozen_at timestamp with time zone,
    frozen_reason text,
    freeze_epoch bigint DEFAULT 0 NOT NULL,
    version bigint DEFAULT 0 NOT NULL,
    ledger_balance numeric(24,12) DEFAULT 0 NOT NULL,
    grant_remaining_total numeric(24,12) DEFAULT 0 NOT NULL,
    outstanding_debt numeric(24,12) DEFAULT 0 NOT NULL,
    reserved_authorizations numeric(24,12) DEFAULT 0 NOT NULL,
    reserved_refunds numeric(24,12) DEFAULT 0 NOT NULL,
    purchased_principal numeric(24,12) DEFAULT 0 NOT NULL,
    lifetime_settled_spend numeric(24,12) DEFAULT 0 NOT NULL,
    tombstoned_at timestamp with time zone,
    tombstone_reason text,
    tombstone_actor text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    auto_topup_enabled boolean DEFAULT false NOT NULL,
    auto_topup_threshold numeric(24,12),
    auto_topup_amount numeric(24,12),
    auto_topup_failures integer DEFAULT 0 NOT NULL,
    auto_topup_disabled_reason text,
    auto_topup_last_at timestamp with time zone,
    auto_topup_last_deposit_id uuid,
    CONSTRAINT wallets_activation_epoch_check CHECK ((activation_epoch >= 0)),
    CONSTRAINT wallets_activation_state_check CHECK ((activation_state = ANY (ARRAY['DISABLED'::text, 'SHADOW'::text, 'ENFORCING'::text, 'ENFORCED'::text, 'PAUSED_CLOSED'::text]))),
    CONSTRAINT wallets_auto_topup_disabled_reason CHECK (((NOT auto_topup_enabled) OR (auto_topup_disabled_reason IS NULL))),
    CONSTRAINT wallets_auto_topup_failures_check CHECK ((auto_topup_failures >= 0)),
    CONSTRAINT wallets_auto_topup_terms CHECK (((NOT auto_topup_enabled) OR ((auto_topup_threshold IS NOT NULL) AND (auto_topup_threshold >= (0)::numeric) AND (auto_topup_amount IS NOT NULL) AND (auto_topup_amount > (0)::numeric)))),
    CONSTRAINT wallets_freeze_epoch_check CHECK ((freeze_epoch >= 0)),
    CONSTRAINT wallets_freeze_reason CHECK (((frozen_at IS NULL) = (frozen_reason IS NULL))),
    CONSTRAINT wallets_grant_remaining_total_check CHECK ((grant_remaining_total >= (0)::numeric)),
    CONSTRAINT wallets_ledger_identity CHECK ((ledger_balance = (grant_remaining_total - outstanding_debt))),
    CONSTRAINT wallets_lifetime_settled_spend_check CHECK ((lifetime_settled_spend >= (0)::numeric)),
    CONSTRAINT wallets_org_public_id_check CHECK ((org_public_id ~ '^org_[0-9a-f]{16}$'::text)),
    CONSTRAINT wallets_outstanding_debt_check CHECK ((outstanding_debt >= (0)::numeric)),
    CONSTRAINT wallets_purchased_principal_check CHECK ((purchased_principal >= (0)::numeric)),
    CONSTRAINT wallets_reserved_authorizations_check CHECK ((reserved_authorizations >= (0)::numeric)),
    CONSTRAINT wallets_reserved_refunds_check CHECK ((reserved_refunds >= (0)::numeric)),
    CONSTRAINT wallets_reserved_within_grants CHECK (((reserved_authorizations + reserved_refunds) <= grant_remaining_total)),
    CONSTRAINT wallets_tombstone_reason CHECK (((tombstoned_at IS NULL) = (tombstone_reason IS NULL))),
    CONSTRAINT wallets_version_check CHECK ((version >= 0))
);

ALTER TABLE ONLY {{SCHEMA}}.billing_ops_audit ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.billing_ops_audit_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.billing_subject_aliases ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.billing_subject_aliases_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.billing_subject_events ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.billing_subject_events_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.debt_movements ALTER COLUMN movement_id SET DEFAULT nextval('{{SCHEMA}}.debt_movements_movement_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.grant_allocations ALTER COLUMN allocation_id SET DEFAULT nextval('{{SCHEMA}}.grant_allocations_allocation_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.wallet_freeze_holds ALTER COLUMN hold_id SET DEFAULT nextval('{{SCHEMA}}.wallet_freeze_holds_hold_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.authorization_allocations
    ADD CONSTRAINT authorization_allocations_pkey PRIMARY KEY (charge_event_id, grant_id);

ALTER TABLE ONLY {{SCHEMA}}.billing_ops_audit
    ADD CONSTRAINT billing_ops_audit_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.billing_subject_aliases
    ADD CONSTRAINT billing_subject_aliases_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.billing_subject_events
    ADD CONSTRAINT billing_subject_events_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.billing_subjects
    ADD CONSTRAINT billing_subjects_pkey PRIMARY KEY (billing_subject_id);

ALTER TABLE ONLY {{SCHEMA}}.charge_correction_states
    ADD CONSTRAINT charge_correction_states_pkey PRIMARY KEY (charge_event_id);

ALTER TABLE ONLY {{SCHEMA}}.charge_corrections
    ADD CONSTRAINT charge_corrections_pkey PRIMARY KEY (charge_event_id, evidence_id);

ALTER TABLE ONLY {{SCHEMA}}.credit_authorizations
    ADD CONSTRAINT credit_authorizations_pkey PRIMARY KEY (charge_event_id);

ALTER TABLE ONLY {{SCHEMA}}.credit_grants
    ADD CONSTRAINT credit_grants_pkey PRIMARY KEY (grant_id);

ALTER TABLE ONLY {{SCHEMA}}.credit_grants
    ADD CONSTRAINT credit_grants_source_key_key UNIQUE (source_key);

ALTER TABLE ONLY {{SCHEMA}}.debt_movements
    ADD CONSTRAINT debt_movements_pkey PRIMARY KEY (movement_id);

ALTER TABLE ONLY {{SCHEMA}}.debt_sources
    ADD CONSTRAINT debt_sources_pkey PRIMARY KEY (debt_source_id);

ALTER TABLE ONLY {{SCHEMA}}.delegation_revocations
    ADD CONSTRAINT delegation_revocations_pkey PRIMARY KEY (jti);

ALTER TABLE ONLY {{SCHEMA}}.deposit_disputes
    ADD CONSTRAINT deposit_disputes_pkey PRIMARY KEY (dispute_id);

ALTER TABLE ONLY {{SCHEMA}}.deposits
    ADD CONSTRAINT deposits_pkey PRIMARY KEY (deposit_id);

ALTER TABLE ONLY {{SCHEMA}}.deposits
    ADD CONSTRAINT deposits_stripe_balance_transaction_id_key UNIQUE (stripe_balance_transaction_id);

ALTER TABLE ONLY {{SCHEMA}}.deposits
    ADD CONSTRAINT deposits_stripe_charge_id_key UNIQUE (stripe_charge_id);

ALTER TABLE ONLY {{SCHEMA}}.deposits
    ADD CONSTRAINT deposits_stripe_checkout_session_id_key UNIQUE (stripe_checkout_session_id);

ALTER TABLE ONLY {{SCHEMA}}.deposits
    ADD CONSTRAINT deposits_stripe_payment_intent_id_key UNIQUE (stripe_payment_intent_id);

ALTER TABLE ONLY {{SCHEMA}}.dispute_discovery_watermarks
    ADD CONSTRAINT dispute_discovery_watermarks_pkey PRIMARY KEY (provider);

ALTER TABLE ONLY {{SCHEMA}}.external_refund_settlements
    ADD CONSTRAINT external_refund_settlements_pkey PRIMARY KEY (provider_refund_id);

ALTER TABLE ONLY {{SCHEMA}}.fee_schedules
    ADD CONSTRAINT fee_schedules_pkey PRIMARY KEY (fee_schedule_id);

ALTER TABLE ONLY {{SCHEMA}}.grant_allocations
    ADD CONSTRAINT grant_allocations_pkey PRIMARY KEY (allocation_id);

ALTER TABLE ONLY {{SCHEMA}}.ledger_effects
    ADD CONSTRAINT ledger_effects_pkey PRIMARY KEY (effect_id);

ALTER TABLE ONLY {{SCHEMA}}.payment_events
    ADD CONSTRAINT payment_events_pkey PRIMARY KEY (provider_event_id);

ALTER TABLE ONLY {{SCHEMA}}.payment_methods
    ADD CONSTRAINT payment_methods_pkey PRIMARY KEY (payment_method_id);

ALTER TABLE ONLY {{SCHEMA}}.payment_methods
    ADD CONSTRAINT payment_methods_stripe_payment_method_id_key UNIQUE (stripe_payment_method_id);

ALTER TABLE ONLY {{SCHEMA}}.purchase_operations
    ADD CONSTRAINT purchase_operations_deposit_id_key UNIQUE (deposit_id);

ALTER TABLE ONLY {{SCHEMA}}.purchase_operations
    ADD CONSTRAINT purchase_operations_pkey PRIMARY KEY (purchase_operation_id);

ALTER TABLE ONLY {{SCHEMA}}.refund_orders
    ADD CONSTRAINT refund_orders_pkey PRIMARY KEY (refund_order_id);

ALTER TABLE ONLY {{SCHEMA}}.refund_orders
    ADD CONSTRAINT refund_orders_provider_idempotency_key_key UNIQUE (provider_idempotency_key);

ALTER TABLE ONLY {{SCHEMA}}.setup_intent_operations
    ADD CONSTRAINT setup_intent_operations_pkey PRIMARY KEY (org_public_id, client_op_key);

ALTER TABLE ONLY {{SCHEMA}}.shedlock
    ADD CONSTRAINT shedlock_pkey PRIMARY KEY (name);

ALTER TABLE ONLY {{SCHEMA}}.authorization_allocations
    ADD CONSTRAINT uq_authorization_allocations_ordinal UNIQUE (charge_event_id, ordinal);

ALTER TABLE ONLY {{SCHEMA}}.billing_subject_events
    ADD CONSTRAINT uq_billing_subject_events UNIQUE (event_kind, billing_subject_id, event_id);

ALTER TABLE ONLY {{SCHEMA}}.charge_correction_states
    ADD CONSTRAINT uq_charge_correction_states_execution UNIQUE (charge_event_id, execution_id);

ALTER TABLE ONLY {{SCHEMA}}.credit_authorizations
    ADD CONSTRAINT uq_credit_authorizations_id_wallet UNIQUE (charge_event_id, wallet_id);

ALTER TABLE ONLY {{SCHEMA}}.credit_grants
    ADD CONSTRAINT uq_credit_grants_id_wallet UNIQUE (grant_id, wallet_id);

ALTER TABLE ONLY {{SCHEMA}}.debt_movements
    ADD CONSTRAINT uq_debt_movements UNIQUE (kind, source_id, debt_source_id);

ALTER TABLE ONLY {{SCHEMA}}.debt_sources
    ADD CONSTRAINT uq_debt_sources_id_wallet UNIQUE (debt_source_id, wallet_id);

ALTER TABLE ONLY {{SCHEMA}}.deposits
    ADD CONSTRAINT uq_deposits_id_wallet_subject UNIQUE (deposit_id, wallet_id, org_public_id);

ALTER TABLE ONLY {{SCHEMA}}.fee_schedules
    ADD CONSTRAINT uq_fee_schedules_version UNIQUE (currency, applies_to, version);

ALTER TABLE ONLY {{SCHEMA}}.grant_allocations
    ADD CONSTRAINT uq_grant_allocations UNIQUE (kind, source_id, grant_id);

ALTER TABLE ONLY {{SCHEMA}}.grant_allocations
    ADD CONSTRAINT uq_grant_allocations_ordinal UNIQUE (kind, source_id, ordinal);

ALTER TABLE ONLY {{SCHEMA}}.ledger_effects
    ADD CONSTRAINT uq_ledger_effects_source UNIQUE (effect_type, source_id);

ALTER TABLE ONLY {{SCHEMA}}.purchase_operations
    ADD CONSTRAINT uq_purchase_operations_client_key UNIQUE (org_public_id, client_op_key);

ALTER TABLE ONLY {{SCHEMA}}.wallets
    ADD CONSTRAINT uq_wallets_id_subject UNIQUE (wallet_id, org_public_id);

ALTER TABLE ONLY {{SCHEMA}}.wallet_freeze_holds
    ADD CONSTRAINT wallet_freeze_holds_pkey PRIMARY KEY (hold_id);

ALTER TABLE ONLY {{SCHEMA}}.wallet_provider_customers
    ADD CONSTRAINT wallet_provider_customers_pkey PRIMARY KEY (wallet_id, provider);

ALTER TABLE ONLY {{SCHEMA}}.wallets
    ADD CONSTRAINT wallets_org_public_id_key UNIQUE (org_public_id);

ALTER TABLE ONLY {{SCHEMA}}.wallets
    ADD CONSTRAINT wallets_pkey PRIMARY KEY (wallet_id);

ALTER TABLE ONLY {{SCHEMA}}.wallets
    ADD CONSTRAINT wallets_stripe_customer_id_key UNIQUE (stripe_customer_id);

CREATE INDEX idx_authorization_allocations_active ON {{SCHEMA}}.authorization_allocations USING btree (grant_id) WHERE (released_at IS NULL);

CREATE INDEX idx_authorization_allocations_wallet_active ON {{SCHEMA}}.authorization_allocations USING btree (wallet_id, grant_id) WHERE (released_at IS NULL);

CREATE INDEX idx_billing_ops_audit_target ON {{SCHEMA}}.billing_ops_audit USING btree (target_id, created_at DESC);

CREATE INDEX idx_billing_shedlock_lock_until ON {{SCHEMA}}.shedlock USING btree (lock_until);

CREATE INDEX idx_billing_subject_aliases_subject ON {{SCHEMA}}.billing_subject_aliases USING btree (billing_subject_id);

CREATE INDEX idx_charge_corrections_execution ON {{SCHEMA}}.charge_corrections USING btree (execution_id);

CREATE INDEX idx_credit_authorizations_stranded_age ON {{SCHEMA}}.credit_authorizations USING btree (stranded_at) WHERE (state = 'STRANDED'::text);

CREATE INDEX idx_credit_authorizations_tombstones ON {{SCHEMA}}.credit_authorizations USING btree (operation_epoch) WHERE is_tombstone;

CREATE INDEX idx_credit_authorizations_wallet_state ON {{SCHEMA}}.credit_authorizations USING btree (wallet_id, state) WHERE (state = ANY (ARRAY['ACTIVE'::text, 'STRANDED'::text]));

CREATE INDEX idx_credit_grants_allocation_order ON {{SCHEMA}}.credit_grants USING btree (wallet_id, spend_priority, expires_at, created_at, grant_id) WHERE (remaining > (0)::numeric);

CREATE INDEX idx_credit_grants_expiry ON {{SCHEMA}}.credit_grants USING btree (expires_at) WHERE ((remaining > (0)::numeric) AND (expires_at IS NOT NULL));

CREATE INDEX idx_credit_grants_wallet ON {{SCHEMA}}.credit_grants USING btree (wallet_id);

CREATE INDEX idx_debt_movements_source ON {{SCHEMA}}.debt_movements USING btree (debt_source_id);

CREATE INDEX idx_debt_movements_wallet ON {{SCHEMA}}.debt_movements USING btree (wallet_id, created_at);

CREATE INDEX idx_debt_sources_repayment_order ON {{SCHEMA}}.debt_sources USING btree (wallet_id, incurred_at, debt_source_id) WHERE (outstanding > (0)::numeric);

CREATE INDEX idx_delegation_revocations_expires_at ON {{SCHEMA}}.delegation_revocations USING btree (expires_at);

CREATE INDEX idx_deposit_disputes_charge ON {{SCHEMA}}.deposit_disputes USING btree (stripe_charge_id);

CREATE INDEX idx_deposit_disputes_deposit ON {{SCHEMA}}.deposit_disputes USING btree (deposit_id, opened_at DESC);

CREATE INDEX idx_deposit_disputes_open ON {{SCHEMA}}.deposit_disputes USING btree (opened_at) WHERE (state = ANY (ARRAY['WARNING'::text, 'NEEDS_RESPONSE'::text, 'UNDER_REVIEW'::text]));

CREATE INDEX idx_deposit_disputes_reread ON {{SCHEMA}}.deposit_disputes USING btree (last_reread_at NULLS FIRST, opened_at) WHERE (state = ANY (ARRAY['WARNING'::text, 'WARNING_CLOSED'::text, 'NEEDS_RESPONSE'::text, 'UNDER_REVIEW'::text]));

CREATE INDEX idx_deposit_disputes_undecided_debit ON {{SCHEMA}}.deposit_disputes USING btree (last_reread_at NULLS FIRST, opened_at) WHERE ((debit_settled_at IS NULL) AND (state = ANY (ARRAY['NEEDS_RESPONSE'::text, 'UNDER_REVIEW'::text, 'WON'::text, 'LOST'::text])));

CREATE INDEX idx_deposit_disputes_wallet ON {{SCHEMA}}.deposit_disputes USING btree (wallet_id, opened_at DESC);

CREATE INDEX idx_deposits_credited_at ON {{SCHEMA}}.deposits USING btree (credited_at) WHERE (credited_at IS NOT NULL);

CREATE INDEX idx_deposits_kind_nonterminal ON {{SCHEMA}}.deposits USING btree (wallet_id, deposit_kind) WHERE ((payment_status <> ALL (ARRAY['SUCCEEDED'::text, 'FAILED'::text, 'CANCELLED'::text])) AND (manually_closed_at IS NULL));

CREATE INDEX idx_deposits_negative_terminal ON {{SCHEMA}}.deposits USING btree (payment_status_at) WHERE ((payment_status = ANY (ARRAY['FAILED'::text, 'CANCELLED'::text])) AND (credited_principal = (0)::numeric) AND (manually_closed_at IS NULL) AND (parked_at IS NULL));

CREATE INDEX idx_deposits_nonterminal ON {{SCHEMA}}.deposits USING btree (next_reconcile_at, created_at) WHERE ((payment_status <> ALL (ARRAY['SUCCEEDED'::text, 'FAILED'::text, 'CANCELLED'::text])) AND (manually_closed_at IS NULL) AND (parked_at IS NULL));

CREATE INDEX idx_deposits_org ON {{SCHEMA}}.deposits USING btree (org_public_id, created_at DESC);

CREATE INDEX idx_deposits_wallet ON {{SCHEMA}}.deposits USING btree (wallet_id, created_at DESC);

CREATE INDEX idx_external_refund_settlements_deposit ON {{SCHEMA}}.external_refund_settlements USING btree (deposit_id);

CREATE INDEX idx_fee_schedules_effective ON {{SCHEMA}}.fee_schedules USING btree (currency, effective_from DESC);

CREATE INDEX idx_grant_allocations_grant ON {{SCHEMA}}.grant_allocations USING btree (grant_id, kind);

CREATE INDEX idx_grant_allocations_spend_source ON {{SCHEMA}}.grant_allocations USING btree (source_id, ordinal) WHERE (kind = 'spend'::text);

CREATE INDEX idx_ledger_effects_charge ON {{SCHEMA}}.ledger_effects USING btree (linked_charge_event_id) WHERE (linked_charge_event_id IS NOT NULL);

CREATE INDEX idx_ledger_effects_wallet ON {{SCHEMA}}.ledger_effects USING btree (wallet_id, created_at);

CREATE INDEX idx_payment_events_blocked ON {{SCHEMA}}.payment_events USING btree (blocked_on_deposit_id) WHERE ((blocked_on_deposit_id IS NOT NULL) AND (state = 'failed'::text));

CREATE INDEX idx_payment_events_deposit ON {{SCHEMA}}.payment_events USING btree (deposit_id) WHERE (deposit_id IS NOT NULL);

CREATE INDEX idx_payment_events_dispute ON {{SCHEMA}}.payment_events USING btree (dispute_id) WHERE (dispute_id IS NOT NULL);

CREATE INDEX idx_payment_events_pending ON {{SCHEMA}}.payment_events USING btree (next_attempt_at, received_at) WHERE (state <> 'processed'::text);

CREATE INDEX idx_payment_events_stuck ON {{SCHEMA}}.payment_events USING btree (received_at) WHERE (state <> 'processed'::text);

CREATE INDEX idx_payment_methods_subject ON {{SCHEMA}}.payment_methods USING btree (org_public_id, detached_at);

CREATE INDEX idx_payment_methods_wallet ON {{SCHEMA}}.payment_methods USING btree (wallet_id, attached_at);

CREATE INDEX idx_purchase_operations_org ON {{SCHEMA}}.purchase_operations USING btree (org_public_id, created_at DESC);

CREATE INDEX idx_refund_orders_deposit ON {{SCHEMA}}.refund_orders USING btree (deposit_id, created_at DESC);

CREATE INDEX idx_refund_orders_resume ON {{SCHEMA}}.refund_orders USING btree (last_attempt_at NULLS FIRST, created_at) WHERE (state = ANY (ARRAY['PENDING'::text, 'PROVIDER_REQUESTED'::text]));

CREATE INDEX idx_refund_orders_wallet ON {{SCHEMA}}.refund_orders USING btree (wallet_id, created_at DESC);

CREATE INDEX idx_wallet_freeze_holds_active ON {{SCHEMA}}.wallet_freeze_holds USING btree (wallet_id, placed_at) WHERE (released_at IS NULL);

CREATE INDEX idx_wallets_auto_topup ON {{SCHEMA}}.wallets USING btree (wallet_id) WHERE auto_topup_enabled;

CREATE INDEX idx_wallets_live_updated ON {{SCHEMA}}.wallets USING btree (updated_at DESC) WHERE (tombstoned_at IS NULL);

CREATE UNIQUE INDEX uq_billing_subject_aliases_active ON {{SCHEMA}}.billing_subject_aliases USING btree (alias_kind, alias_value) WHERE (superseded_at IS NULL);

CREATE UNIQUE INDEX uq_billing_subject_aliases_version ON {{SCHEMA}}.billing_subject_aliases USING btree (alias_kind, alias_value, version);

CREATE UNIQUE INDEX uq_credit_authorizations_execution ON {{SCHEMA}}.credit_authorizations USING btree (execution_id) WHERE (execution_id IS NOT NULL);

CREATE UNIQUE INDEX uq_deposits_provider_charge ON {{SCHEMA}}.deposits USING btree (provider, stripe_charge_id) WHERE (stripe_charge_id IS NOT NULL);

CREATE UNIQUE INDEX uq_deposits_provider_payment ON {{SCHEMA}}.deposits USING btree (provider, stripe_payment_intent_id) WHERE (stripe_payment_intent_id IS NOT NULL);

CREATE UNIQUE INDEX uq_deposits_provider_session ON {{SCHEMA}}.deposits USING btree (provider, stripe_checkout_session_id) WHERE (stripe_checkout_session_id IS NOT NULL);

CREATE UNIQUE INDEX uq_deposits_provider_settlement ON {{SCHEMA}}.deposits USING btree (provider, stripe_balance_transaction_id) WHERE (stripe_balance_transaction_id IS NOT NULL);

CREATE UNIQUE INDEX uq_fee_schedules_open ON {{SCHEMA}}.fee_schedules USING btree (currency, applies_to) WHERE (effective_to IS NULL);

CREATE UNIQUE INDEX uq_ledger_effects_primary_charge ON {{SCHEMA}}.ledger_effects USING btree (linked_charge_event_id) WHERE (effect_type = 'spend_capture'::text);

CREATE UNIQUE INDEX uq_payment_methods_default ON {{SCHEMA}}.payment_methods USING btree (wallet_id) WHERE (is_default AND (detached_at IS NULL));

CREATE UNIQUE INDEX uq_payment_methods_provider_method ON {{SCHEMA}}.payment_methods USING btree (provider, stripe_payment_method_id);

CREATE UNIQUE INDEX uq_refund_orders_active_per_deposit ON {{SCHEMA}}.refund_orders USING btree (deposit_id) WHERE (state <> 'FAILED'::text);

CREATE UNIQUE INDEX uq_refund_orders_active_per_grant ON {{SCHEMA}}.refund_orders USING btree (grant_id) WHERE (state = ANY (ARRAY['PENDING'::text, 'PROVIDER_REQUESTED'::text]));

CREATE UNIQUE INDEX uq_refund_orders_provider_refund ON {{SCHEMA}}.refund_orders USING btree (provider_refund_id) WHERE (provider_refund_id IS NOT NULL);

CREATE UNIQUE INDEX uq_refund_orders_provider_refund_key ON {{SCHEMA}}.refund_orders USING btree (provider, provider_refund_id) WHERE (provider_refund_id IS NOT NULL);

CREATE UNIQUE INDEX uq_wallet_freeze_holds_active ON {{SCHEMA}}.wallet_freeze_holds USING btree (hold_kind, hold_key) WHERE (released_at IS NULL);

CREATE UNIQUE INDEX uq_wallet_provider_customers_customer ON {{SCHEMA}}.wallet_provider_customers USING btree (provider, provider_customer_id) WHERE (provider_customer_id IS NOT NULL);

CREATE TRIGGER trg_authorization_allocations_no_delete BEFORE DELETE ON {{SCHEMA}}.authorization_allocations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_authorization_allocations_one_way BEFORE UPDATE ON {{SCHEMA}}.authorization_allocations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_hold_release_is_one_way();

CREATE TRIGGER trg_billing_ops_audit_append_only BEFORE DELETE OR UPDATE ON {{SCHEMA}}.billing_ops_audit FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_billing_subject_aliases_append_only BEFORE UPDATE ON {{SCHEMA}}.billing_subject_aliases FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_alias_append_only();

CREATE TRIGGER trg_billing_subject_aliases_no_delete BEFORE DELETE ON {{SCHEMA}}.billing_subject_aliases FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_billing_subjects_no_delete BEFORE DELETE ON {{SCHEMA}}.billing_subjects FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_charge_corrections_append_only BEFORE DELETE OR UPDATE ON {{SCHEMA}}.charge_corrections FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_credit_authorizations_immutable BEFORE UPDATE ON {{SCHEMA}}.credit_authorizations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_authorization_immutable();

CREATE TRIGGER trg_credit_authorizations_no_delete BEFORE DELETE ON {{SCHEMA}}.credit_authorizations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_credit_authorizations_no_rekey BEFORE UPDATE ON {{SCHEMA}}.credit_authorizations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey();

CREATE TRIGGER trg_credit_grants_no_delete BEFORE DELETE ON {{SCHEMA}}.credit_grants FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_credit_grants_no_rekey BEFORE UPDATE ON {{SCHEMA}}.credit_grants FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey();

CREATE TRIGGER trg_debt_movements_append_only BEFORE DELETE OR UPDATE ON {{SCHEMA}}.debt_movements FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_debt_sources_no_delete BEFORE DELETE ON {{SCHEMA}}.debt_sources FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_debt_sources_no_rekey BEFORE UPDATE ON {{SCHEMA}}.debt_sources FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey();

CREATE TRIGGER trg_deposit_disputes_guard BEFORE UPDATE ON {{SCHEMA}}.deposit_disputes FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_dispute_guard();

CREATE TRIGGER trg_deposit_disputes_no_delete BEFORE DELETE ON {{SCHEMA}}.deposit_disputes FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_deposit_disputes_no_rekey BEFORE UPDATE ON {{SCHEMA}}.deposit_disputes FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey();

CREATE TRIGGER trg_deposits_guard BEFORE UPDATE ON {{SCHEMA}}.deposits FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_deposit_guard();

CREATE TRIGGER trg_deposits_no_delete BEFORE DELETE ON {{SCHEMA}}.deposits FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_deposits_no_rekey BEFORE UPDATE ON {{SCHEMA}}.deposits FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey();

CREATE TRIGGER trg_fee_schedules_immutable BEFORE UPDATE ON {{SCHEMA}}.fee_schedules FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_fee_schedule_immutable();

CREATE TRIGGER trg_fee_schedules_no_delete BEFORE DELETE ON {{SCHEMA}}.fee_schedules FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_ledger_effects_append_only BEFORE DELETE OR UPDATE ON {{SCHEMA}}.ledger_effects FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_payment_events_guard BEFORE UPDATE ON {{SCHEMA}}.payment_events FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_payment_event_guard();

CREATE TRIGGER trg_payment_events_no_delete BEFORE DELETE ON {{SCHEMA}}.payment_events FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_payment_methods_guard BEFORE UPDATE ON {{SCHEMA}}.payment_methods FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_payment_method_guard();

CREATE TRIGGER trg_payment_methods_no_delete BEFORE DELETE ON {{SCHEMA}}.payment_methods FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_payment_methods_no_rekey BEFORE UPDATE ON {{SCHEMA}}.payment_methods FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey();

CREATE TRIGGER trg_purchase_operations_guard BEFORE UPDATE ON {{SCHEMA}}.purchase_operations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_purchase_operation_guard();

CREATE TRIGGER trg_purchase_operations_no_delete BEFORE DELETE ON {{SCHEMA}}.purchase_operations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_purchase_operations_no_rekey BEFORE UPDATE ON {{SCHEMA}}.purchase_operations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey();

CREATE TRIGGER trg_refund_orders_derive_state BEFORE INSERT OR UPDATE ON {{SCHEMA}}.refund_orders FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_refund_order_derive_state();

CREATE TRIGGER trg_refund_orders_guard BEFORE UPDATE ON {{SCHEMA}}.refund_orders FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_refund_order_guard();

CREATE TRIGGER trg_refund_orders_no_delete BEFORE DELETE ON {{SCHEMA}}.refund_orders FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_refund_orders_no_rekey BEFORE UPDATE ON {{SCHEMA}}.refund_orders FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey();

CREATE TRIGGER trg_setup_intent_operations_guard BEFORE UPDATE ON {{SCHEMA}}.setup_intent_operations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_setup_intent_operation_guard();

CREATE TRIGGER trg_setup_intent_operations_no_delete BEFORE DELETE ON {{SCHEMA}}.setup_intent_operations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_setup_intent_operations_no_rekey BEFORE UPDATE ON {{SCHEMA}}.setup_intent_operations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey();

CREATE TRIGGER trg_wallet_freeze_holds_guard BEFORE UPDATE ON {{SCHEMA}}.wallet_freeze_holds FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_freeze_hold_guard();

CREATE TRIGGER trg_wallet_freeze_holds_no_delete BEFORE DELETE ON {{SCHEMA}}.wallet_freeze_holds FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_wallet_freeze_holds_no_rekey BEFORE UPDATE ON {{SCHEMA}}.wallet_freeze_holds FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey();

CREATE TRIGGER trg_wallet_provider_customers_guard BEFORE UPDATE ON {{SCHEMA}}.wallet_provider_customers FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_wallet_provider_customer_guard();

CREATE TRIGGER trg_wallet_provider_customers_no_delete BEFORE DELETE ON {{SCHEMA}}.wallet_provider_customers FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_wallets_customer_sync BEFORE UPDATE OF stripe_customer_id ON {{SCHEMA}}.wallets FOR EACH ROW WHEN (((new.stripe_customer_id IS NOT NULL) AND (old.stripe_customer_id IS NULL))) EXECUTE FUNCTION {{SCHEMA}}.billing_wallet_customer_sync();

CREATE TRIGGER trg_wallets_no_customer_rebind BEFORE UPDATE ON {{SCHEMA}}.wallets FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_customer_rebind();

CREATE TRIGGER trg_wallets_no_delete BEFORE DELETE ON {{SCHEMA}}.wallets FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_mutation();

CREATE TRIGGER trg_wallets_no_rekey BEFORE UPDATE ON {{SCHEMA}}.wallets FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_reject_subject_rekey();

ALTER TABLE ONLY {{SCHEMA}}.authorization_allocations
    ADD CONSTRAINT authorization_allocations_auth_wallet FOREIGN KEY (charge_event_id, wallet_id) REFERENCES {{SCHEMA}}.credit_authorizations(charge_event_id, wallet_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.authorization_allocations
    ADD CONSTRAINT authorization_allocations_lot_wallet FOREIGN KEY (grant_id, wallet_id) REFERENCES {{SCHEMA}}.credit_grants(grant_id, wallet_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.billing_subject_aliases
    ADD CONSTRAINT billing_subject_aliases_billing_subject_id_fkey FOREIGN KEY (billing_subject_id) REFERENCES {{SCHEMA}}.billing_subjects(billing_subject_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.billing_subject_aliases
    ADD CONSTRAINT billing_subject_aliases_superseded_by_fkey FOREIGN KEY (superseded_by) REFERENCES {{SCHEMA}}.billing_subject_aliases(id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.charge_correction_states
    ADD CONSTRAINT charge_correction_states_charge_event_id_fkey FOREIGN KEY (charge_event_id) REFERENCES {{SCHEMA}}.credit_authorizations(charge_event_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.charge_corrections
    ADD CONSTRAINT charge_corrections_charge_event_id_fkey FOREIGN KEY (charge_event_id) REFERENCES {{SCHEMA}}.charge_correction_states(charge_event_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.charge_corrections
    ADD CONSTRAINT charge_corrections_state FOREIGN KEY (charge_event_id, execution_id) REFERENCES {{SCHEMA}}.charge_correction_states(charge_event_id, execution_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.credit_authorizations
    ADD CONSTRAINT credit_authorizations_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.credit_grants
    ADD CONSTRAINT credit_grants_original_lot_id_fkey FOREIGN KEY (original_lot_id) REFERENCES {{SCHEMA}}.credit_grants(grant_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.credit_grants
    ADD CONSTRAINT credit_grants_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.debt_movements
    ADD CONSTRAINT debt_movements_source_wallet FOREIGN KEY (debt_source_id, wallet_id) REFERENCES {{SCHEMA}}.debt_sources(debt_source_id, wallet_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.debt_movements
    ADD CONSTRAINT debt_movements_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.debt_sources
    ADD CONSTRAINT debt_sources_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.deposit_disputes
    ADD CONSTRAINT deposit_disputes_deposit_wallet FOREIGN KEY (deposit_id, wallet_id, org_public_id) REFERENCES {{SCHEMA}}.deposits(deposit_id, wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.deposit_disputes
    ADD CONSTRAINT deposit_disputes_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.deposits
    ADD CONSTRAINT deposits_fee_schedule_id_fkey FOREIGN KEY (fee_schedule_id) REFERENCES {{SCHEMA}}.fee_schedules(fee_schedule_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.deposits
    ADD CONSTRAINT deposits_grant_id_fkey FOREIGN KEY (grant_id) REFERENCES {{SCHEMA}}.credit_grants(grant_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.deposits
    ADD CONSTRAINT deposits_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.external_refund_settlements
    ADD CONSTRAINT external_refund_settlements_deposit_id_fkey FOREIGN KEY (deposit_id) REFERENCES {{SCHEMA}}.deposits(deposit_id);

ALTER TABLE ONLY {{SCHEMA}}.external_refund_settlements
    ADD CONSTRAINT external_refund_settlements_wallet_id_fkey FOREIGN KEY (wallet_id) REFERENCES {{SCHEMA}}.wallets(wallet_id);

ALTER TABLE ONLY {{SCHEMA}}.grant_allocations
    ADD CONSTRAINT grant_allocations_lot_wallet FOREIGN KEY (grant_id, wallet_id) REFERENCES {{SCHEMA}}.credit_grants(grant_id, wallet_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.ledger_effects
    ADD CONSTRAINT ledger_effects_linked_effect_id_fkey FOREIGN KEY (linked_effect_id) REFERENCES {{SCHEMA}}.ledger_effects(effect_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.ledger_effects
    ADD CONSTRAINT ledger_effects_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.payment_events
    ADD CONSTRAINT payment_events_blocked_on_deposit_id_fkey FOREIGN KEY (blocked_on_deposit_id) REFERENCES {{SCHEMA}}.deposits(deposit_id) ON DELETE SET NULL;

ALTER TABLE ONLY {{SCHEMA}}.payment_events
    ADD CONSTRAINT payment_events_deposit_id_fkey FOREIGN KEY (deposit_id) REFERENCES {{SCHEMA}}.deposits(deposit_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.payment_methods
    ADD CONSTRAINT payment_methods_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.purchase_operations
    ADD CONSTRAINT purchase_operations_deposit_id_fkey FOREIGN KEY (deposit_id) REFERENCES {{SCHEMA}}.deposits(deposit_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.purchase_operations
    ADD CONSTRAINT purchase_operations_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.refund_orders
    ADD CONSTRAINT refund_orders_deposit_wallet FOREIGN KEY (deposit_id, wallet_id, org_public_id) REFERENCES {{SCHEMA}}.deposits(deposit_id, wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.refund_orders
    ADD CONSTRAINT refund_orders_grant_wallet FOREIGN KEY (grant_id, wallet_id) REFERENCES {{SCHEMA}}.credit_grants(grant_id, wallet_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.refund_orders
    ADD CONSTRAINT refund_orders_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.setup_intent_operations
    ADD CONSTRAINT setup_intent_operations_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.wallet_freeze_holds
    ADD CONSTRAINT wallet_freeze_holds_wallet_subject FOREIGN KEY (wallet_id, org_public_id) REFERENCES {{SCHEMA}}.wallets(wallet_id, org_public_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.wallet_provider_customers
    ADD CONSTRAINT wallet_provider_customers_wallet_id_fkey FOREIGN KEY (wallet_id) REFERENCES {{SCHEMA}}.wallets(wallet_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.wallets
    ADD CONSTRAINT wallets_auto_topup_last_deposit_id_fkey FOREIGN KEY (auto_topup_last_deposit_id) REFERENCES {{SCHEMA}}.deposits(deposit_id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.wallets
    ADD CONSTRAINT wallets_org_public_id_fkey FOREIGN KEY (org_public_id) REFERENCES {{SCHEMA}}.billing_subjects(billing_subject_id) ON DELETE RESTRICT;

-- fee_schedules_no_overlap needs btree_gist (GiST has no built-in text equality
-- opclass). The extension is database-scoped and marked trusted from PostgreSQL
-- 13, so it is installed once per database, preferably in public so it outlives
-- any single billing schema, falling back to the billing schema when the role
-- cannot create in public. Its actual schema is then discovered so the opclass
-- is named where it lives. {{SCHEMA}} arrives from the runner already quoted and
-- is spliced as a literal (quote_ident or %I would quote it twice).
DO $mig$
DECLARE
  ext_schema TEXT;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'btree_gist') THEN
    BEGIN
      EXECUTE 'CREATE EXTENSION btree_gist SCHEMA public';
    EXCEPTION WHEN insufficient_privilege OR invalid_schema_name THEN
      EXECUTE 'CREATE EXTENSION btree_gist SCHEMA {{SCHEMA}}';
    END;
  END IF;
  SELECT n.nspname INTO ext_schema
  FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
  WHERE e.extname = 'btree_gist';
  EXECUTE format(
    'ALTER TABLE {{SCHEMA}}.fee_schedules ADD CONSTRAINT fee_schedules_no_overlap '||
    'EXCLUDE USING gist (currency %I.gist_text_ops WITH =, applies_to %I.gist_text_ops WITH =, '||
    'tstzrange(effective_from, coalesce(effective_to, ''infinity''::timestamptz), ''[)'') WITH &&)',
    ext_schema, ext_schema);
END
$mig$;

-- Seed data a fresh install needs: the launch fee schedule (plan D4).
INSERT INTO {{SCHEMA}}.fee_schedules (
  fee_schedule_id, version, currency, effective_from, effective_to, percentage_rate,
  min_fee_minor, min_principal_minor, max_principal_minor, minor_unit_scale,
  rounding_mode, collects_tax, notes, applies_to
) VALUES (
  'launch-usd-v1', 1, 'USD', '1970-01-01 00:00:00+00', NULL, 0.055000,
  80, 500, 2500000, 2, 'half_up', false,
  'Launch schedule, plan D4: fee = max(5.5%*C, $0.80), 5 <= C <= 25000 USD, C cent-aligned.', 'any'
) ON CONFLICT DO NOTHING;
