-- Down migration for the billing baseline.
--
-- The runner is up-only (AGENTS.md R6); this file is the rehearsed rollback
-- and is exercised by migrate_down_test.go. It drops every object the
-- baseline creates. The schema and schema_migrations ledger are created by
-- the runner before any file runs, so they are deliberately left in place.

DROP TABLE IF EXISTS {{SCHEMA}}.wallets CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.wallet_provider_customers CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.wallet_freeze_holds CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.shedlock CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.setup_intent_operations CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.refund_orders CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.purchase_operations CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.payment_methods CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.payment_events CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.ledger_effects CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.grant_allocations CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.fee_schedules CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.external_refund_settlements CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.dispute_discovery_watermarks CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.deposits CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.deposit_disputes CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.delegation_revocations CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.debt_sources CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.debt_movements CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.credit_grants CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.credit_authorizations CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.charge_corrections CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.charge_correction_states CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.billing_subjects CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.billing_subject_events CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.billing_subject_aliases CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.billing_ops_audit CASCADE;
DROP TABLE IF EXISTS {{SCHEMA}}.authorization_allocations CASCADE;

DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_alias_append_only();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_authorization_immutable();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_deposit_guard();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_dispute_guard();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_dispute_state_rank(text);
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_fee_schedule_immutable();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_freeze_hold_guard();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_hold_release_is_one_way();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_payment_event_guard();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_payment_method_guard();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_payment_status_rank(text);
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_purchase_operation_guard();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_refund_order_derive_state();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_refund_order_guard();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_refund_order_transition_legal(text, text);
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_reject_customer_rebind();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_reject_mutation();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_reject_subject_rekey();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_setup_intent_operation_guard();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_stripe_refund_state(text);
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_wallet_customer_sync();
DROP FUNCTION IF EXISTS {{SCHEMA}}.billing_wallet_provider_customer_guard();
