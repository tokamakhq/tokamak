-- 000001: auth baseline.
--
-- One-time squash of the historical auth chain (000001..000048) into a single
-- schema for the open-source release. Applying this file to an empty schema
-- yields the same tables, constraints, indexes, trigger functions, triggers,
-- comments and seed rows that the full chain produced.
--
-- Seed rows kept (a fresh install cannot function without them):
--   rbac_permission_catalog, rbac_role_definitions, rbac_role_grants,
--   rbac_meta, api_key_binding_policy, identity_event_floor.
-- public_id values of catalog/role rows are generated per install, as before.
-- Rows the old chain only ever moved around (backfills of existing orgs, users,
-- keys, assignments) are not reproduced: there is no data to backfill.
--
-- The runner wraps this file in one transaction and substitutes {{SCHEMA}}.
-- pg_dump emitted check_function_bodies = false so a function may name a table
-- created later in the file.
SET LOCAL check_function_bodies = false;

CREATE FUNCTION {{SCHEMA}}.api_key_agent_revisions_append_only() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  RAISE EXCEPTION 'api_key_agent_revisions is append-only';
END;
$$;

CREATE FUNCTION {{SCHEMA}}.api_keys_agent_revision_monotone() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.agent_revision < OLD.agent_revision THEN
    RAISE EXCEPTION 'api_keys.agent_revision cannot decrease';
  END IF;
  IF NEW.agent_revision = OLD.agent_revision
     AND (NEW.agent_type IS DISTINCT FROM OLD.agent_type
          OR NEW.agent_label IS DISTINCT FROM OLD.agent_label
          OR NEW.agent_key IS DISTINCT FROM OLD.agent_key) THEN
    RAISE EXCEPTION 'api_keys agent assignment changed without a new agent_revision';
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.api_keys_container_is_immutable() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path FROM CURRENT
    AS $$
BEGIN
  IF NEW.service_account_id IS DISTINCT FROM OLD.service_account_id THEN
    RAISE EXCEPTION 'api_keys.service_account_id is immutable (key %); revoke and reissue instead', OLD.id;
  END IF;
  IF NEW.team_id IS DISTINCT FROM OLD.team_id THEN
    RAISE EXCEPTION 'api_keys.team_id is immutable (key %); revoke and reissue instead', OLD.id;
  END IF;
  -- The pairing check deliberately does NOT run here. It runs on INSERT
  -- (api_keys_team_matches_owner) where the value is first established, and
  -- re-running it on UPDATE is not a second line of defence — it is a trap.
  --
  -- Both container columns are frozen above, and service_accounts.team_id is
  -- frozen below, so a key's pairing cannot drift from either side once it is
  -- coherent. But if a mismatched row ever DOES exist — a pre-existing row, a
  -- superuser write, a future migration — re-checking on UPDATE makes that key
  -- PERMANENTLY UN-REVOCABLE: setting revoked_at is an UPDATE, the pairing
  -- check fails, and the only way to disable a live credential is refused by
  -- the integrity trigger meant to protect it.
  --
  -- Refusing to revoke a key is strictly worse than tolerating an incoherent
  -- container on one, so the invariant is enforced where it can be enforced
  -- safely and not where it cannot.

  -- organization_id is deliberately NOT frozen here: existing keys legitimately
  -- float (organization_id is nulled when an org is deleted, and system keys
  -- are created unbound), so freezing it would break rows that predate this.
  -- Tightening it needs the floating-key migration, which is Phase 4.
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.api_keys_default_team_is_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.default_team_id IS DISTINCT FROM OLD.default_team_id THEN
    RAISE EXCEPTION 'api_keys.default_team_id is immutable; revoke and reissue instead';
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.api_keys_record_agent_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  INSERT INTO {{SCHEMA}}.api_key_agent_revisions
      (api_key_id, revision, organization_id, agent_type, agent_label, agent_key, assigned_by, assigned_at)
  VALUES (NEW.id, NEW.agent_revision, NEW.organization_id, NEW.agent_type, NEW.agent_label, NEW.agent_key,
          NEW.agent_assigned_by, COALESCE(NEW.agent_assigned_at, now()))
  ON CONFLICT DO NOTHING;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.api_keys_team_matches_owner() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path FROM CURRENT
    AS $$
BEGIN
  -- Checked whenever the key has a service-account owner, NOT only when its
  -- team_id is set: an earlier version skipped the NULL case, which let a
  -- team-scoped service account mint a team-less key. The org ids are compared
  -- too — a key tagged to a different organization than its owner is exactly
  -- the incoherent container the immutability trigger would then freeze in.
  -- user_id IS NULL as well: a row carrying BOTH owners is malformed for a more
  -- basic reason, and the single-owner CHECK should be what reports it. A
  -- BEFORE INSERT trigger runs ahead of CHECK constraints, so without this the
  -- containment error would mask it.
  IF NEW.service_account_id IS NOT NULL AND NEW.user_id IS NULL THEN
    PERFORM 1 FROM {{SCHEMA}}.service_accounts sa
     WHERE sa.id = NEW.service_account_id
       AND sa.team_id IS NOT DISTINCT FROM NEW.team_id
       AND sa.organization_id IS NOT DISTINCT FROM NEW.organization_id;
    IF NOT FOUND THEN
      RAISE EXCEPTION
        'api_keys container (org %, team %) must match its service account''s',
        NEW.organization_id, NEW.team_id;
    END IF;
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.auth_api_key_binding_is_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF OLD.organization_id IS NOT NULL
     AND (NEW.organization_id IS NULL OR NEW.organization_id <> OLD.organization_id) THEN
    RAISE EXCEPTION
      'api_keys.organization_id is immutable once bound (key %, bound to org %, attempted %)',
      OLD.id, OLD.organization_id, NEW.organization_id
      USING ERRCODE = 'restrict_violation';
  END IF;
  IF OLD.billing_subject_id IS NOT NULL
     AND COALESCE(NEW.billing_subject_id, '') <> OLD.billing_subject_id THEN
    RAISE EXCEPTION
      'api_keys.billing_subject_id is immutable once bound (key %, bound to %, attempted %)',
      OLD.id, OLD.billing_subject_id, NEW.billing_subject_id
      USING ERRCODE = 'restrict_violation';
  END IF;
  -- The intent link is INSERT-ONLY: every UPDATE that changes it is refused,
  -- including NULL -> non-NULL.
  --
  -- Permitting the NULL -> non-NULL direction contradicted the insert-only
  -- claim and, combined with the post-binding check, was exploitable: a key
  -- already bound to org A could be attached to another user's intent for
  -- org B. The insert guard never sees it (this is an UPDATE), and activation
  -- skips it (it only binds rows whose binding columns are null), so it would
  -- sit inside the intent's key set with the wrong payer.
  --
  -- Nothing legitimate writes this column after insert: activation writes
  -- organization_id and billing_subject_id, revocation writes revoked_at.
  IF NEW.provisioning_intent_id IS DISTINCT FROM OLD.provisioning_intent_id THEN
    RAISE EXCEPTION
      'api_keys.provisioning_intent_id is insert-only (key %, intent %, attempted %)',
      OLD.id, OLD.provisioning_intent_id, NEW.provisioning_intent_id
      USING ERRCODE = 'restrict_violation';
  END IF;
  RETURN NEW;
END $$;

CREATE FUNCTION {{SCHEMA}}.auth_api_key_requires_binding() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
  intent_owner BIGINT;
  intent_state TEXT;
BEGIN
  IF NEW.provisioning_intent_id IS NULL THEN
    IF NEW.billing_subject_id IS NULL THEN
      RAISE EXCEPTION
        'api_keys requires a billing_subject_id or a provisioning_intent_id (PB-4); refusing to create an unbound key'
        USING ERRCODE = 'restrict_violation';
    END IF;
    -- Bound at insert, no intent involved: the ordinary mint. The pair CHECK
    -- has already verified the binding's shape.
    RETURN NEW;
  END IF;

  -- An intent is present. Supplying a BINDING as well is refused outright.
  --
  -- A legitimate provisioning key is inserted UNBOUND and acquires its binding
  -- by UPDATE during activation; nothing in the mint path produces both at
  -- once (resolveBinding yields either a subject or an intent, never both). So
  -- the combination has no legitimate producer — and it was a live hole,
  -- because the guard used to return early on any non-null subject and never
  -- looked at the intent at all. A key carrying an intent plus an arbitrary
  -- payer could therefore be inserted into an intent's key set at any time,
  -- INCLUDING after activation had finished verifying that every key in that
  -- set carries the activated org and subject. Activation's check cannot see a
  -- row that does not exist yet.
  --
  -- Rejecting the shape is stronger than validating it: there is nothing to
  -- get right at read time, and no ordering in which a late insert can smuggle
  -- a second payer past a completed activation.
  IF NEW.billing_subject_id IS NOT NULL OR NEW.organization_id IS NOT NULL THEN
    RAISE EXCEPTION
      'api_keys may not be inserted with both a provisioning_intent_id and a binding; provisioning keys are bound by activation (key intent %, org %, subject %)',
      NEW.provisioning_intent_id, NEW.organization_id, NEW.billing_subject_id
      USING ERRCODE = 'restrict_violation';
  END IF;

  SELECT owner_user_id, state
    INTO intent_owner, intent_state
    FROM {{SCHEMA}}.org_provisioning_intents
   WHERE id = NEW.provisioning_intent_id
     FOR SHARE;

  IF NOT FOUND THEN
    RAISE EXCEPTION
      'api_keys.provisioning_intent_id % does not exist', NEW.provisioning_intent_id
      USING ERRCODE = 'restrict_violation';
  END IF;

  IF intent_owner IS DISTINCT FROM NEW.user_id THEN
    RAISE EXCEPTION
      'provisioning intent % belongs to user %, not to the key owner % (PB-4)',
      NEW.provisioning_intent_id, intent_owner, NEW.user_id
      USING ERRCODE = 'restrict_violation';
  END IF;

  IF intent_state NOT IN ('REQUESTED', 'PROVISIONED_CORE', 'PROVISIONED_BOTH') THEN
    RAISE EXCEPTION
      'provisioning intent % is %, not live; an unbound key attached to it would never be bound (PB-4)',
      NEW.provisioning_intent_id, intent_state
      USING ERRCODE = 'restrict_violation';
  END IF;

  RETURN NEW;
END $$;

CREATE FUNCTION {{SCHEMA}}.identity_event(org bigint, event_kind text, uid bigint, payload jsonb) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO {{SCHEMA}}, 'pg_catalog'
    AS $$
BEGIN
    IF org IS NULL THEN
        RETURN;
    END IF;
    INSERT INTO identity_events (organization_id, kind, user_id, user_public_id, data)
    VALUES (org, event_kind, uid, (SELECT public_id FROM users WHERE id = uid), COALESCE(payload, '{}'::jsonb));
END $$;

CREATE TABLE {{SCHEMA}}.rbac_assignments (
    id bigint NOT NULL,
    public_id text NOT NULL,
    principal_kind text NOT NULL,
    principal_id text NOT NULL,
    role_id bigint NOT NULL,
    scope_kind text NOT NULL,
    scope_id bigint,
    organization_id bigint,
    granted_by_user_id bigint,
    granted_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone,
    role_code text,
    CONSTRAINT ck_auth_rbac_assignments_scope_id_nullability CHECK ((((scope_kind = 'platform'::text) AND (scope_id IS NULL)) OR ((scope_kind <> 'platform'::text) AND (scope_id IS NOT NULL)))),
    CONSTRAINT rbac_assignments_principal_kind_check CHECK ((principal_kind = ANY (ARRAY['user'::text, 'api_key'::text, 'service'::text]))),
    CONSTRAINT rbac_assignments_scope_kind_check CHECK ((scope_kind = ANY (ARRAY['platform'::text, 'org'::text, 'team'::text])))
);

CREATE FUNCTION {{SCHEMA}}.identity_event_assignment(r {{SCHEMA}}.rbac_assignments, event_kind text) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO {{SCHEMA}}, 'pg_catalog'
    AS $_$
BEGIN
    IF r.principal_kind <> 'user' OR r.organization_id IS NULL OR r.principal_id !~ '^[0-9]+$' THEN
        RETURN;
    END IF;
    PERFORM identity_event(r.organization_id, event_kind, r.principal_id::bigint,
        jsonb_build_object('assignment_id', r.public_id, 'role', COALESCE(r.role_code, ''), 'scope_kind', r.scope_kind,
            'scope_id', r.scope_id, 'expires_at', r.expires_at));
END $_$;

CREATE FUNCTION {{SCHEMA}}.identity_events_applications() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO {{SCHEMA}}, 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM identity_event(NEW.organization_id, 'application.enabled', NULL, jsonb_build_object('application_id', NEW.application_id));
    ELSE
        PERFORM identity_event(OLD.organization_id, 'application.disabled', NULL, jsonb_build_object('application_id', OLD.application_id));
    END IF;
    RETURN NULL;
END $$;

CREATE FUNCTION {{SCHEMA}}.identity_events_assignments() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO {{SCHEMA}}, 'pg_catalog'
    AS $$
DECLARE
    old_live boolean;
    new_live boolean;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.expires_at IS NULL OR NEW.expires_at > now() THEN
            PERFORM identity_event_assignment(NEW, 'role.granted');
        END IF;
        RETURN NULL;
    ELSIF TG_OP = 'DELETE' THEN
        PERFORM identity_event_assignment(OLD, 'role.revoked');
        RETURN NULL;
    END IF;
    old_live := OLD.expires_at IS NULL OR OLD.expires_at > now();
    new_live := NEW.expires_at IS NULL OR NEW.expires_at > now();
    IF (NEW.principal_kind, NEW.principal_id, NEW.organization_id, NEW.role_id, NEW.role_code, NEW.scope_kind, NEW.scope_id)
       IS DISTINCT FROM (OLD.principal_kind, OLD.principal_id, OLD.organization_id, OLD.role_id, OLD.role_code, OLD.scope_kind, OLD.scope_id) THEN
        -- A different assignment in place of the old one.
        PERFORM identity_event_assignment(OLD, 'role.revoked');
        IF new_live THEN
            PERFORM identity_event_assignment(NEW, 'role.granted');
        END IF;
    ELSIF NEW.expires_at IS DISTINCT FROM OLD.expires_at THEN
        IF new_live THEN
            -- Renewed, re-granted after lapsing, or its expiry moved.
            PERFORM identity_event_assignment(NEW, 'role.granted');
        ELSIF old_live THEN
            PERFORM identity_event_assignment(NEW, 'role.revoked');
        END IF;
    END IF;
    RETURN NULL;
END $$;

CREATE FUNCTION {{SCHEMA}}.identity_events_credentials() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO {{SCHEMA}}, 'pg_catalog'
    AS $$
DECLARE
    credential_kind text := CASE TG_TABLE_NAME WHEN 'directory_tokens' THEN 'directory_token' ELSE 'mcp_service_token' END;
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM identity_event(NEW.organization_id, 'credential.issued', NULL,
            jsonb_build_object('credential_id', NEW.id, 'credential_kind', credential_kind, 'application_id', NEW.application_id, 'expires_at', NEW.expires_at));
    ELSIF NEW.revoked_at IS NOT NULL AND OLD.revoked_at IS NULL THEN
        PERFORM identity_event(NEW.organization_id, 'credential.revoked', NULL,
            jsonb_build_object('credential_id', NEW.id, 'credential_kind', credential_kind, 'application_id', NEW.application_id));
    END IF;
    RETURN NULL;
END $$;

CREATE FUNCTION {{SCHEMA}}.identity_events_delegations() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO {{SCHEMA}}, 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM identity_event(NEW.organization_id, 'delegation.granted', NEW.user_id,
            jsonb_build_object('delegation_id', NEW.id, 'application_id', NEW.application_id, 'scopes', NEW.scopes, 'expires_at', NEW.expires_at));
    ELSIF NEW.revoked_at IS NOT NULL AND OLD.revoked_at IS NULL THEN
        PERFORM identity_event(NEW.organization_id, 'delegation.revoked', NEW.user_id,
            jsonb_build_object('delegation_id', NEW.id, 'application_id', NEW.application_id));
    END IF;
    RETURN NULL;
END $$;

CREATE FUNCTION {{SCHEMA}}.identity_events_memberships() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO {{SCHEMA}}, 'pg_catalog'
    AS $$
DECLARE
    was_live boolean := TG_OP <> 'INSERT' AND OLD.deleted_at IS NULL AND OLD.status = 'active';
    is_live  boolean := TG_OP <> 'DELETE' AND NEW.deleted_at IS NULL AND NEW.status = 'active';
BEGIN
    IF is_live AND NOT was_live THEN
        PERFORM identity_event(NEW.organization_id, 'membership.added', NEW.user_id,
            jsonb_build_object('membership_id', NEW.id, 'role', NEW.role_name));
    ELSIF was_live AND NOT is_live THEN
        PERFORM identity_event(OLD.organization_id, 'membership.removed', OLD.user_id,
            jsonb_build_object('membership_id', OLD.id));
        UPDATE application_delegations SET revoked_at = now()
        WHERE organization_id = OLD.organization_id AND user_id = OLD.user_id AND revoked_at IS NULL;
    ELSIF is_live AND was_live AND NEW.role_name IS DISTINCT FROM OLD.role_name THEN
        PERFORM identity_event(NEW.organization_id, 'membership.role_changed', NEW.user_id,
            jsonb_build_object('membership_id', NEW.id, 'role', NEW.role_name, 'previous_role', OLD.role_name));
    END IF;
    RETURN NULL;
END $$;

CREATE FUNCTION {{SCHEMA}}.identity_events_organizations() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO {{SCHEMA}}, 'pg_catalog'
    AS $$
BEGIN
    IF (NEW.archived_at IS NOT NULL OR NEW.deleted_at IS NOT NULL) AND OLD.archived_at IS NULL AND OLD.deleted_at IS NULL THEN
        PERFORM identity_event(NEW.id, 'organization.archived', NULL, '{}'::jsonb);
    ELSIF NEW.archived_at IS NULL AND NEW.deleted_at IS NULL AND (OLD.archived_at IS NOT NULL OR OLD.deleted_at IS NOT NULL) THEN
        PERFORM identity_event(NEW.id, 'organization.restored', NULL, '{}'::jsonb);
    END IF;
    RETURN NULL;
END $$;

CREATE FUNCTION {{SCHEMA}}.identity_events_users() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO {{SCHEMA}}, 'pg_catalog'
    AS $$
DECLARE
    event_kind text;
    payload jsonb := '{}'::jsonb;
    org bigint;
BEGIN
    IF NEW.deleted_at IS NOT NULL AND OLD.deleted_at IS NULL THEN
        event_kind := 'user.deleted';
    ELSIF NEW.disabled_at IS NOT NULL AND OLD.disabled_at IS NULL THEN
        event_kind := 'user.suspended';
    ELSIF NEW.disabled_at IS NULL AND OLD.disabled_at IS NOT NULL THEN
        event_kind := 'user.restored';
    ELSIF NEW.issuer IS DISTINCT FROM OLD.issuer OR NEW.subject IS DISTINCT FROM OLD.subject THEN
        event_kind := 'user.identity_rebound';
        payload := jsonb_build_object('previous_issuer', OLD.issuer, 'issuer', NEW.issuer);
    ELSE
        RETURN NULL;
    END IF;
    FOR org IN SELECT organization_id FROM memberships WHERE user_id = NEW.id AND deleted_at IS NULL LOOP
        PERFORM identity_event(org, event_kind, NEW.id, payload);
    END LOOP;
    RETURN NULL;
END $$;

CREATE FUNCTION {{SCHEMA}}.rbac_assignments_sync_role_code() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path FROM CURRENT
    AS $$
BEGIN
  -- ALWAYS derive from role_id while role_id exists. role_id is the source of
  -- truth for the whole transitional period; role_code is a projection of it,
  -- and a projection nobody may hand-write.
  --
  -- Two narrower conditions were tried and both left holes:
  --
  --   "role_code IS NULL" alone — an UPDATE that changes role_id while
  --   carrying a non-NULL role_code leaves the code describing the OLD role.
  --   The backfill's conflict path does exactly that.
  --
  --   ...plus "or role_id changed" — still lets a caller SUPPLY a mismatched
  --   code. INSERT (role_id = <member>, role_code = 'platform:admin') has a
  --   non-NULL code and is not an UPDATE, so nothing fires and the row commits
  --   as written. An UPDATE that touches only role_code is the same hole: the
  --   id is unchanged, so the code is accepted verbatim.
  --
  -- Neither is inert. The planned cutover makes the resolver READ role_code,
  -- at which point such a row is a silent privilege elevation that no
  -- assignment API ever authorized — written through a column that looked like
  -- a cache.
  --
  -- Overwriting an explicitly supplied role_code is the intended behaviour, not
  -- a side effect: while role_id is set, the only correct code is the derived
  -- one, so a writer that supplies a matching value loses nothing and a writer
  -- that supplies a conflicting one must not win. Once role_id goes, this
  -- trigger goes with it.
  IF NEW.role_id IS NOT NULL THEN
    SELECT r.scope_kind || ':' || r.name INTO NEW.role_code
    FROM {{SCHEMA}}.rbac_role_definitions r WHERE r.id = NEW.role_id;
  END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION {{SCHEMA}}.service_accounts_container_is_immutable() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path FROM CURRENT
    AS $$
BEGIN
  IF NEW.team_id IS DISTINCT FROM OLD.team_id THEN
    RAISE EXCEPTION
      'service_accounts.team_id is immutable (account %); its keys already record team %, and moving the account would silently desynchronise them',
      OLD.id, COALESCE(OLD.team_id::text, 'NULL (organization-level)');
  END IF;
  -- organization_id IS frozen here, unlike on api_keys. The reason api_keys
  -- leaves it floating does not apply: that column is NULLABLE and gets nulled
  -- when an organization goes away, so freezing it would break those rows.
  -- service_accounts.organization_id is NOT NULL with ON DELETE CASCADE — the
  -- row is deleted, never rewritten — so nothing legitimate ever updates it,
  -- and moving an account between organizations would desynchronise its keys
  -- exactly the way moving its team would.
  IF NEW.organization_id IS DISTINCT FROM OLD.organization_id THEN
    RAISE EXCEPTION
      'service_accounts.organization_id is immutable (account %); create the account in the target organization instead',
      OLD.id;
  END IF;
  RETURN NEW;
END;
$$;

CREATE TABLE {{SCHEMA}}.api_key_agent_revisions (
    api_key_id uuid NOT NULL,
    revision integer NOT NULL,
    organization_id bigint,
    agent_type text,
    agent_label text,
    agent_key text,
    assigned_by bigint,
    assigned_at timestamp with time zone DEFAULT now() NOT NULL
);

COMMENT ON TABLE {{SCHEMA}}.api_key_agent_revisions IS 'Append-only audit of API-key agent assignments; one row per revision, written by trigger. Survives key deletion on purpose.';

CREATE TABLE {{SCHEMA}}.api_key_binding_policy (
    id smallint DEFAULT 1 NOT NULL,
    legacy_cutover_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_auth_api_key_binding_policy_singleton CHECK ((id = 1))
);

CREATE TABLE {{SCHEMA}}.api_key_issuance_events (
    user_id bigint NOT NULL,
    organization_id bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE {{SCHEMA}}.api_keys (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id bigint,
    organization_id bigint,
    name text NOT NULL,
    prefix text NOT NULL,
    suffix text NOT NULL,
    hash text NOT NULL,
    source text DEFAULT 'manual'::text NOT NULL,
    is_system boolean DEFAULT false NOT NULL,
    scopes jsonb DEFAULT '[]'::jsonb NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    last_used_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    kind text DEFAULT 'inference'::text NOT NULL,
    disabled_at timestamp with time zone,
    billing_subject_id text,
    provisioning_intent_id uuid,
    service_account_id bigint,
    team_id bigint,
    default_team_id bigint,
    installation_id uuid,
    client_name character varying(128),
    agent_type text,
    agent_label text,
    agent_key text,
    agent_revision integer DEFAULT 0 NOT NULL,
    agent_assigned_at timestamp with time zone,
    agent_assigned_by bigint,
    disabled_reason text,
    CONSTRAINT ck_api_keys_service_inference CHECK (((service_account_id IS NULL) OR ((kind = 'inference'::text) AND (agent_type IS NULL)))),
    CONSTRAINT ck_api_keys_single_owner CHECK ((num_nonnulls(user_id, service_account_id) = 1)),
    CONSTRAINT ck_api_keys_team_is_service CHECK (((team_id IS NULL) OR (service_account_id IS NOT NULL)))
);

COMMENT ON COLUMN {{SCHEMA}}.api_keys.agent_type IS 'Manual agent classification: claude_code | codex | opencode | custom; NULL = unassigned. Attribution label only; grants nothing.';

COMMENT ON COLUMN {{SCHEMA}}.api_keys.agent_key IS 'Stable grouping identity for analytics (contract/agentattr.Identity): the type name, or custom:<16 hex> from the folded label.';

COMMENT ON COLUMN {{SCHEMA}}.api_keys.agent_revision IS 'Assignment revision; 0 = never classified. Incremented on every change and carried on each usage fact the key produces.';

CREATE TABLE {{SCHEMA}}.application_delegations (
    id uuid NOT NULL,
    organization_id bigint NOT NULL,
    user_id bigint NOT NULL,
    application_id text NOT NULL,
    scopes jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    CONSTRAINT application_delegations_check CHECK (((expires_at > created_at) AND (expires_at <= (created_at + '366 days'::interval)))),
    CONSTRAINT application_delegations_scopes_check CHECK (((jsonb_typeof(scopes) = 'array'::text) AND ((jsonb_array_length(scopes) >= 1) AND (jsonb_array_length(scopes) <= 2))))
);

CREATE TABLE {{SCHEMA}}.cli_login_sessions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_code text NOT NULL,
    code_challenge text NOT NULL,
    client_name text,
    status text DEFAULT 'pending'::text NOT NULL,
    user_id bigint,
    approved_at timestamp with time zone,
    claimed_at timestamp with time zone,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    installation_id uuid,
    organization_id bigint,
    replace_key_id uuid,
    default_team_id bigint,
    CONSTRAINT cli_login_sessions_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'approved'::text, 'denied'::text, 'claimed'::text])))
);

COMMENT ON COLUMN {{SCHEMA}}.cli_login_sessions.default_team_id IS 'Team the approver chose for the key this session will mint. Re-validated against live membership at mint time; NULL means no team attribution.';

CREATE TABLE {{SCHEMA}}.directory_tokens (
    id uuid NOT NULL,
    organization_id bigint NOT NULL,
    application_id text NOT NULL,
    name text NOT NULL,
    token_hash text NOT NULL,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    last_used_at timestamp with time zone,
    CONSTRAINT directory_tokens_check CHECK (((expires_at > created_at) AND (expires_at <= (created_at + '366 days'::interval)))),
    CONSTRAINT directory_tokens_name_check CHECK (((char_length(name) >= 1) AND (char_length(name) <= 64)))
);

CREATE TABLE {{SCHEMA}}.email_login_challenges (
    id text NOT NULL,
    email text NOT NULL,
    code_hash bytea NOT NULL,
    link_hash bytea NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    consumed_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT email_login_challenges_attempts_check CHECK ((attempts >= 0))
);

COMMENT ON TABLE {{SCHEMA}}.email_login_challenges IS 'One-time email sign-in challenges. Codes and link secrets are stored only as keyed HMACs; rows are single-use, short-lived and attempt-bounded.';

CREATE TABLE {{SCHEMA}}.identity_event_floor (
    id smallint NOT NULL,
    pruned_txid xid8 DEFAULT '0'::xid8 NOT NULL,
    pruned_at timestamp with time zone,
    CONSTRAINT identity_event_floor_id_check CHECK ((id = 1))
);

CREATE TABLE {{SCHEMA}}.identity_events (
    id bigint NOT NULL,
    txid xid8 DEFAULT pg_current_xact_id() NOT NULL,
    organization_id bigint NOT NULL,
    kind text NOT NULL,
    user_id bigint,
    user_public_id text,
    data jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE SEQUENCE {{SCHEMA}}.identity_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.identity_events_id_seq OWNED BY {{SCHEMA}}.identity_events.id;

CREATE TABLE {{SCHEMA}}.idp_sync_runs (
    id bigint NOT NULL,
    trigger text NOT NULL,
    started_at timestamp with time zone NOT NULL,
    finished_at timestamp with time zone,
    outcome text DEFAULT 'running'::text NOT NULL,
    checked integer DEFAULT 0 NOT NULL,
    planned_suspensions integer DEFAULT 0 NOT NULL,
    suspended integer DEFAULT 0 NOT NULL,
    restored integer DEFAULT 0 NOT NULL,
    errors integer DEFAULT 0 NOT NULL,
    detail text DEFAULT ''::text NOT NULL,
    CONSTRAINT idp_sync_runs_outcome_check CHECK ((outcome = ANY (ARRAY['running'::text, 'completed'::text, 'directory_unavailable'::text, 'guard_tripped'::text, 'failed'::text]))),
    CONSTRAINT idp_sync_runs_trigger_check CHECK ((trigger = ANY (ARRAY['schedule'::text, 'manual'::text])))
);

CREATE SEQUENCE {{SCHEMA}}.idp_sync_runs_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.idp_sync_runs_id_seq OWNED BY {{SCHEMA}}.idp_sync_runs.id;

CREATE TABLE {{SCHEMA}}.invite_requests (
    id text NOT NULL,
    email text NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    invite_token text,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    reviewed_at timestamp with time zone,
    reviewed_by bigint,
    expires_at timestamp with time zone,
    used_at timestamp with time zone,
    notes text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    organization_id bigint,
    role_name text DEFAULT 'member'::text NOT NULL,
    invited_by_user_id bigint,
    organization_name text DEFAULT ''::text NOT NULL,
    team_ids jsonb DEFAULT '[]'::jsonb NOT NULL,
    delivery_status text DEFAULT 'not_configured'::text NOT NULL,
    delivery_attempts integer DEFAULT 0 NOT NULL,
    delivery_error text DEFAULT ''::text NOT NULL,
    delivered_at timestamp with time zone,
    accepted_by_user_id bigint,
    acceptance_completed_at timestamp with time zone,
    CONSTRAINT invite_requests_delivery_attempts_check CHECK ((delivery_attempts >= 0)),
    CONSTRAINT invite_requests_delivery_status_check CHECK ((delivery_status = ANY (ARRAY['not_configured'::text, 'pending'::text, 'delivered'::text, 'failed'::text]))),
    CONSTRAINT invite_requests_role_name_check CHECK ((role_name = ANY (ARRAY['admin'::text, 'billing_admin'::text, 'member'::text]))),
    CONSTRAINT invite_requests_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'approved'::text, 'rejected'::text, 'used'::text]))),
    CONSTRAINT invite_requests_team_ids_check CHECK (((jsonb_typeof(team_ids) = 'array'::text) AND (jsonb_array_length(team_ids) <= 100)))
);

COMMENT ON TABLE {{SCHEMA}}.invite_requests IS 'Invite requests waiting for admin approval. Phase 2 of the microservices split moves invite acceptance from Core llm_api to tokamak_auth.';

CREATE TABLE {{SCHEMA}}.mcp_clients (
    id text NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    redirect_uris jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone,
    CONSTRAINT mcp_clients_id_check CHECK ((id ~ '^tmcp_client_[A-Za-z0-9_-]{22}$'::text)),
    CONSTRAINT mcp_clients_name_check CHECK ((char_length(name) <= 100)),
    CONSTRAINT mcp_clients_redirect_uris_check CHECK (((jsonb_typeof(redirect_uris) = 'array'::text) AND ((jsonb_array_length(redirect_uris) >= 1) AND (jsonb_array_length(redirect_uris) <= 10))))
);

CREATE TABLE {{SCHEMA}}.mcp_organization_settings (
    organization_id bigint NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    updated_by bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    identity_domains jsonb DEFAULT '[]'::jsonb NOT NULL,
    principal_user_id bigint,
    legacy_email_actor boolean DEFAULT false NOT NULL
);

CREATE TABLE {{SCHEMA}}.mcp_read_grants (
    id uuid NOT NULL,
    user_id bigint NOT NULL,
    organization_id bigint NOT NULL,
    client_id text NOT NULL,
    scopes jsonb NOT NULL,
    resource text NOT NULL,
    redirect_uri text NOT NULL,
    code_hash text NOT NULL,
    code_challenge text NOT NULL,
    code_expires_at timestamp with time zone NOT NULL,
    code_used_at timestamp with time zone,
    created_at timestamp with time zone NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    last_used_at timestamp with time zone,
    CONSTRAINT mcp_read_grants_check CHECK ((expires_at > created_at)),
    CONSTRAINT mcp_read_grants_scopes_check CHECK ((jsonb_typeof(scopes) = 'array'::text))
);

CREATE TABLE {{SCHEMA}}.mcp_read_tokens (
    token_hash text NOT NULL,
    grant_id uuid NOT NULL,
    kind text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    consumed_at timestamp with time zone,
    CONSTRAINT mcp_read_tokens_kind_check CHECK ((kind = ANY (ARRAY['access'::text, 'refresh'::text])))
);

CREATE TABLE {{SCHEMA}}.mcp_service_tokens (
    id uuid NOT NULL,
    organization_id bigint NOT NULL,
    name text NOT NULL,
    scopes jsonb NOT NULL,
    token_hash text NOT NULL,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    last_used_at timestamp with time zone,
    application_id text,
    CONSTRAINT mcp_service_tokens_check CHECK (((expires_at > created_at) AND (expires_at <= (created_at + '366 days'::interval)))),
    CONSTRAINT mcp_service_tokens_name_check CHECK (((char_length(name) >= 1) AND (char_length(name) <= 64))),
    CONSTRAINT mcp_service_tokens_scopes_check CHECK (((jsonb_typeof(scopes) = 'array'::text) AND ((jsonb_array_length(scopes) >= 1) AND (jsonb_array_length(scopes) <= 2)) AND (scopes <@ '["tokamak.usage.read", "tokamak.insights.read"]'::jsonb)))
);

CREATE TABLE {{SCHEMA}}.memberships (
    id bigint NOT NULL,
    organization_id bigint NOT NULL,
    user_id bigint NOT NULL,
    role_name text DEFAULT 'member'::text NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    disabled_at timestamp with time zone
);

CREATE SEQUENCE {{SCHEMA}}.memberships_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.memberships_id_seq OWNED BY {{SCHEMA}}.memberships.id;

CREATE TABLE {{SCHEMA}}.org_provisioning_intents (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    owner_user_id bigint NOT NULL,
    state text DEFAULT 'REQUESTED'::text NOT NULL,
    failure_reason text,
    organization_id bigint,
    billing_subject_id text,
    deadline_at timestamp with time zone NOT NULL,
    state_version bigint DEFAULT 1 NOT NULL,
    activated_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_auth_org_prov_active_is_resolved CHECK (((state <> 'ACTIVE'::text) OR ((organization_id IS NOT NULL) AND (billing_subject_id IS NOT NULL) AND (billing_subject_id <> ''::text)))),
    CONSTRAINT ck_auth_org_prov_reason CHECK (((failure_reason IS NULL) OR (failure_reason = ANY (ARRAY['core_insert'::text, 'auth_permanent'::text, 'public_id_divergence'::text, 'timeout'::text, 'subject_not_admissible'::text])))),
    CONSTRAINT ck_auth_org_prov_reason_matches_state CHECK ((((state = ANY (ARRAY['FAILED'::text, 'BLOCKED'::text, 'ABANDONED'::text])) AND (failure_reason IS NOT NULL)) OR ((state <> ALL (ARRAY['FAILED'::text, 'BLOCKED'::text, 'ABANDONED'::text])) AND (failure_reason IS NULL)))),
    CONSTRAINT ck_auth_org_prov_state CHECK ((state = ANY (ARRAY['REQUESTED'::text, 'PROVISIONED_CORE'::text, 'PROVISIONED_BOTH'::text, 'ACTIVE'::text, 'BLOCKED'::text, 'FAILED'::text, 'ABANDONED'::text]))),
    CONSTRAINT ck_auth_org_prov_subject_shape CHECK (((billing_subject_id IS NULL) OR (billing_subject_id ~ '^org_[0-9a-f]{16}$'::text)))
);

CREATE TABLE {{SCHEMA}}.organization_applications (
    organization_id bigint NOT NULL,
    application_id text NOT NULL,
    enabled_by bigint,
    enabled_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT organization_applications_application_id_check CHECK ((application_id ~ '^[a-z][a-z0-9-]{1,39}$'::text))
);

CREATE TABLE {{SCHEMA}}.organizations (
    id bigint NOT NULL,
    public_id text NOT NULL,
    slug text,
    name text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    archived_at timestamp with time zone,
    is_personal boolean DEFAULT false NOT NULL
);

CREATE SEQUENCE {{SCHEMA}}.organizations_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.organizations_id_seq OWNED BY {{SCHEMA}}.organizations.id;

CREATE TABLE {{SCHEMA}}.provider_api_keys (
    id bigint NOT NULL,
    organization_id bigint NOT NULL,
    provider_id text NOT NULL,
    encrypted_key text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone
);

CREATE SEQUENCE {{SCHEMA}}.provider_api_keys_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.provider_api_keys_id_seq OWNED BY {{SCHEMA}}.provider_api_keys.id;

CREATE SEQUENCE {{SCHEMA}}.rbac_assignments_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.rbac_assignments_id_seq OWNED BY {{SCHEMA}}.rbac_assignments.id;

CREATE TABLE {{SCHEMA}}.rbac_audit_log (
    id bigint NOT NULL,
    occurred_at timestamp with time zone DEFAULT now() NOT NULL,
    actor_kind text DEFAULT 'system'::text NOT NULL,
    actor_id bigint,
    action text NOT NULL,
    target_kind text NOT NULL,
    target_id bigint DEFAULT 0 NOT NULL,
    before jsonb,
    after jsonb,
    reason text,
    ip_address text,
    request_id text
);

CREATE SEQUENCE {{SCHEMA}}.rbac_audit_log_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.rbac_audit_log_id_seq OWNED BY {{SCHEMA}}.rbac_audit_log.id;

CREATE TABLE {{SCHEMA}}.rbac_meta (
    id integer DEFAULT 1 NOT NULL,
    schema_version integer DEFAULT 1 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    team_derivation_cutoff timestamp with time zone,
    CONSTRAINT rbac_meta_id_check CHECK ((id = 1))
);

COMMENT ON COLUMN {{SCHEMA}}.rbac_meta.team_derivation_cutoff IS 'Keys created before this instant predate team selection at creation, so a NULL default_team_id on them means "never asked" and ValidateAPIKey derives the owner''s first team. A key created after it was asked, and a NULL means the answer was "no team attribution". NULL here disables the cutoff entirely (derive for all), which is the pre-000030 behaviour.';

CREATE TABLE {{SCHEMA}}.rbac_permission_catalog (
    id bigint NOT NULL,
    public_id text NOT NULL,
    name text NOT NULL,
    description text,
    scope_kind text NOT NULL,
    resource text NOT NULL,
    action text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT rbac_permission_catalog_scope_kind_check CHECK ((scope_kind = ANY (ARRAY['platform'::text, 'org'::text, 'team'::text])))
);

CREATE SEQUENCE {{SCHEMA}}.rbac_permission_catalog_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.rbac_permission_catalog_id_seq OWNED BY {{SCHEMA}}.rbac_permission_catalog.id;

CREATE TABLE {{SCHEMA}}.rbac_role_definitions (
    id bigint NOT NULL,
    public_id text NOT NULL,
    name text NOT NULL,
    display_name text NOT NULL,
    description text,
    scope_kind text NOT NULL,
    is_system boolean DEFAULT false NOT NULL,
    organization_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT rbac_role_definitions_scope_kind_check CHECK ((scope_kind = ANY (ARRAY['platform'::text, 'org'::text, 'team'::text])))
);

CREATE SEQUENCE {{SCHEMA}}.rbac_role_definitions_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.rbac_role_definitions_id_seq OWNED BY {{SCHEMA}}.rbac_role_definitions.id;

CREATE TABLE {{SCHEMA}}.rbac_role_grants (
    role_id bigint NOT NULL,
    permission_id bigint NOT NULL,
    granted_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE {{SCHEMA}}.rbac_role_hierarchy (
    id bigint NOT NULL,
    role_id bigint NOT NULL,
    inherits_from_role_id bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_auth_rbac_role_hierarchy_no_self CHECK ((role_id <> inherits_from_role_id))
);

CREATE SEQUENCE {{SCHEMA}}.rbac_role_hierarchy_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.rbac_role_hierarchy_id_seq OWNED BY {{SCHEMA}}.rbac_role_hierarchy.id;

CREATE TABLE {{SCHEMA}}.rbac_scope_role_grants (
    id bigint NOT NULL,
    public_id text NOT NULL,
    scope_kind text NOT NULL,
    scope_id bigint,
    role_id bigint NOT NULL,
    granted_by_user_id bigint,
    granted_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone,
    reason text,
    CONSTRAINT ck_auth_scope_role_grants_scope_id_nullability CHECK ((((scope_kind = 'platform'::text) AND (scope_id IS NULL)) OR ((scope_kind <> 'platform'::text) AND (scope_id IS NOT NULL)))),
    CONSTRAINT rbac_scope_role_grants_scope_kind_check CHECK ((scope_kind = ANY (ARRAY['platform'::text, 'org'::text, 'team'::text])))
);

CREATE SEQUENCE {{SCHEMA}}.rbac_scope_role_grants_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.rbac_scope_role_grants_id_seq OWNED BY {{SCHEMA}}.rbac_scope_role_grants.id;

CREATE TABLE {{SCHEMA}}.refresh_tokens (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id bigint NOT NULL,
    session_id uuid,
    token_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE {{SCHEMA}}.service_accounts (
    id bigint NOT NULL,
    public_id text NOT NULL,
    name text NOT NULL,
    organization_id bigint NOT NULL,
    team_id bigint,
    created_by bigint,
    disabled_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    principal_user_id bigint,
    description text DEFAULT ''::text NOT NULL,
    revision integer DEFAULT 1 NOT NULL,
    deleted_at timestamp with time zone,
    capture_mode text DEFAULT 'inherit'::text NOT NULL,
    CONSTRAINT ck_service_accounts_capture_mode CHECK ((capture_mode = ANY (ARRAY['inherit'::text, 'metadata_only'::text, 'off'::text])))
);

COMMENT ON COLUMN {{SCHEMA}}.service_accounts.capture_mode IS 'Data-capture ceiling for this agent''s requests: inherit (organization policy), metadata_only (no content) or off (nothing recorded). Can only lower the organization''s capture decision.';

CREATE SEQUENCE {{SCHEMA}}.service_accounts_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.service_accounts_id_seq OWNED BY {{SCHEMA}}.service_accounts.id;

CREATE TABLE {{SCHEMA}}.service_tokens (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    service_name text NOT NULL,
    token_hash text NOT NULL,
    audience text NOT NULL,
    scopes jsonb DEFAULT '[]'::jsonb NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE {{SCHEMA}}.sessions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id bigint NOT NULL,
    organization_id bigint,
    session_hash text NOT NULL,
    user_agent text,
    ip_hash text,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE {{SCHEMA}}.signin_settings (
    key text NOT NULL,
    enabled boolean NOT NULL,
    updated_by text DEFAULT ''::text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT signin_settings_key_check CHECK ((key = ANY (ARRAY['password'::text, 'email_code'::text, 'self_signup'::text])))
);

COMMENT ON TABLE {{SCHEMA}}.signin_settings IS 'Platform-admin overrides of the env defaults for Tokamak-served sign-in methods. A missing row means the env default applies.';

CREATE TABLE {{SCHEMA}}.sso_alias_domains (
    alias character varying(64) NOT NULL,
    domain character varying(253) NOT NULL,
    first_seen_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE {{SCHEMA}}.sso_connection_domains (
    domain character varying(253) NOT NULL,
    connection_id bigint NOT NULL,
    CONSTRAINT sso_connection_domains_lowercase_chk CHECK ((((domain)::text = lower(btrim((domain)::text))) AND ((domain)::text <> ''::text)))
);

CREATE TABLE {{SCHEMA}}.sso_connections (
    id bigint NOT NULL,
    public_id character varying(64) NOT NULL,
    organization_id bigint NOT NULL,
    alias character varying(64) NOT NULL,
    protocol character varying(8) NOT NULL,
    display_name character varying(120) NOT NULL,
    metadata_url text NOT NULL,
    client_id text DEFAULT ''::text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    enforced boolean DEFAULT false NOT NULL,
    created_by_user_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT sso_connections_alias_chk CHECK (((alias)::text ~ '^tokamak-org-[0-9]+$'::text)),
    CONSTRAINT sso_connections_protocol_chk CHECK (protocol IN ('oidc', 'saml'))
);

CREATE SEQUENCE {{SCHEMA}}.sso_connections_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.sso_connections_id_seq OWNED BY {{SCHEMA}}.sso_connections.id;

CREATE TABLE {{SCHEMA}}.users (
    id bigint NOT NULL,
    public_id text DEFAULT ('usr_'::text || replace((gen_random_uuid())::text, '-'::text, ''::text)) NOT NULL,
    auth_provider text DEFAULT 'keycloak'::text NOT NULL,
    issuer text NOT NULL,
    subject text NOT NULL,
    username text,
    email text,
    name text,
    picture text,
    active_organization_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    disabled_at timestamp with time zone,
    principal_kind text DEFAULT 'human'::text NOT NULL,
    email_verified boolean DEFAULT false NOT NULL,
    disabled_source text,
    CONSTRAINT ck_users_principal_kind CHECK ((principal_kind = ANY (ARRAY['human'::text, 'service'::text])))
);

COMMENT ON COLUMN {{SCHEMA}}.users.principal_kind IS 'human = a person; service = the backing principal of one service account (agent). Service rows never sign in, hold no membership and are excluded from people lists.';

CREATE SEQUENCE {{SCHEMA}}.users_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE {{SCHEMA}}.users_id_seq OWNED BY {{SCHEMA}}.users.id;

ALTER TABLE ONLY {{SCHEMA}}.identity_events ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.identity_events_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.idp_sync_runs ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.idp_sync_runs_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.memberships ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.memberships_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.organizations ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.organizations_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.provider_api_keys ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.provider_api_keys_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.rbac_assignments ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.rbac_assignments_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.rbac_audit_log ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.rbac_audit_log_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.rbac_permission_catalog ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.rbac_permission_catalog_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_definitions ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.rbac_role_definitions_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_hierarchy ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.rbac_role_hierarchy_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.rbac_scope_role_grants ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.rbac_scope_role_grants_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.service_accounts ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.service_accounts_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.sso_connections ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.sso_connections_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.users ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.users_id_seq'::regclass);

ALTER TABLE ONLY {{SCHEMA}}.api_key_agent_revisions
    ADD CONSTRAINT api_key_agent_revisions_pkey PRIMARY KEY (api_key_id, revision);

ALTER TABLE ONLY {{SCHEMA}}.api_key_binding_policy
    ADD CONSTRAINT api_key_binding_policy_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.api_keys
    ADD CONSTRAINT api_keys_hash_key UNIQUE (hash);

ALTER TABLE ONLY {{SCHEMA}}.api_keys
    ADD CONSTRAINT api_keys_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.application_delegations
    ADD CONSTRAINT application_delegations_pkey PRIMARY KEY (id);

ALTER TABLE {{SCHEMA}}.api_keys
    ADD CONSTRAINT ck_api_keys_agent_shape CHECK ((((agent_type IS NULL) AND (agent_label IS NULL) AND (agent_key IS NULL)) OR ((agent_type = ANY (ARRAY['claude_code'::text, 'codex'::text, 'opencode'::text])) AND (agent_label IS NULL) AND (agent_key = agent_type)) OR ((agent_type = 'custom'::text) AND (agent_label IS NOT NULL) AND ((length(agent_label) >= 1) AND (length(agent_label) <= 60)) AND (agent_key ~ '^custom:[0-9a-f]{16}$'::text)))) NOT VALID;

ALTER TABLE {{SCHEMA}}.api_keys
    ADD CONSTRAINT ck_api_keys_default_team CHECK (((default_team_id IS NULL) OR ((default_team_id > 0) AND (user_id IS NOT NULL) AND (service_account_id IS NULL) AND (team_id IS NULL) AND (organization_id IS NOT NULL) AND (kind = 'inference'::text) AND (billing_subject_id IS NOT NULL)))) NOT VALID;

ALTER TABLE {{SCHEMA}}.api_keys
    ADD CONSTRAINT ck_auth_api_keys_binding_pair CHECK ((((organization_id IS NULL) AND (billing_subject_id IS NULL)) OR ((organization_id IS NOT NULL) AND (billing_subject_id ~ '^org_[0-9a-f]{16}$'::text)))) NOT VALID;

ALTER TABLE {{SCHEMA}}.api_keys
    ADD CONSTRAINT ck_auth_api_keys_disabled_reason CHECK (((disabled_reason IS NULL) OR ((disabled_at IS NOT NULL) AND ((char_length(disabled_reason) >= 1) AND (char_length(disabled_reason) <= 64))))) NOT VALID;

ALTER TABLE {{SCHEMA}}.api_keys
    ADD CONSTRAINT ck_auth_api_keys_kind CHECK ((kind = ANY (ARRAY['inference'::text, 'management'::text]))) NOT VALID;

ALTER TABLE {{SCHEMA}}.users
    ADD CONSTRAINT ck_auth_users_disabled_source CHECK (((disabled_source IS NULL) OR (disabled_source = ANY (ARRAY['admin'::text, 'idp_sync'::text])))) NOT VALID;

ALTER TABLE {{SCHEMA}}.service_accounts
    ADD CONSTRAINT ck_service_accounts_name CHECK ((name ~ '^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$'::text)) NOT VALID;

ALTER TABLE ONLY {{SCHEMA}}.cli_login_sessions
    ADD CONSTRAINT cli_login_sessions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.cli_login_sessions
    ADD CONSTRAINT cli_login_sessions_user_code_key UNIQUE (user_code);

ALTER TABLE ONLY {{SCHEMA}}.directory_tokens
    ADD CONSTRAINT directory_tokens_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.directory_tokens
    ADD CONSTRAINT directory_tokens_token_hash_key UNIQUE (token_hash);

ALTER TABLE ONLY {{SCHEMA}}.email_login_challenges
    ADD CONSTRAINT email_login_challenges_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.identity_event_floor
    ADD CONSTRAINT identity_event_floor_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.identity_events
    ADD CONSTRAINT identity_events_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.idp_sync_runs
    ADD CONSTRAINT idp_sync_runs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.invite_requests
    ADD CONSTRAINT invite_requests_invite_token_key UNIQUE (invite_token);

ALTER TABLE ONLY {{SCHEMA}}.invite_requests
    ADD CONSTRAINT invite_requests_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.mcp_clients
    ADD CONSTRAINT mcp_clients_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.mcp_organization_settings
    ADD CONSTRAINT mcp_organization_settings_pkey PRIMARY KEY (organization_id);

ALTER TABLE ONLY {{SCHEMA}}.mcp_read_grants
    ADD CONSTRAINT mcp_read_grants_code_hash_key UNIQUE (code_hash);

ALTER TABLE ONLY {{SCHEMA}}.mcp_read_grants
    ADD CONSTRAINT mcp_read_grants_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.mcp_read_tokens
    ADD CONSTRAINT mcp_read_tokens_pkey PRIMARY KEY (token_hash);

ALTER TABLE ONLY {{SCHEMA}}.mcp_service_tokens
    ADD CONSTRAINT mcp_service_tokens_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.mcp_service_tokens
    ADD CONSTRAINT mcp_service_tokens_token_hash_key UNIQUE (token_hash);

ALTER TABLE ONLY {{SCHEMA}}.memberships
    ADD CONSTRAINT memberships_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.org_provisioning_intents
    ADD CONSTRAINT org_provisioning_intents_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.organization_applications
    ADD CONSTRAINT organization_applications_pkey PRIMARY KEY (organization_id, application_id);

ALTER TABLE ONLY {{SCHEMA}}.organizations
    ADD CONSTRAINT organizations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.organizations
    ADD CONSTRAINT organizations_public_id_key UNIQUE (public_id);

ALTER TABLE ONLY {{SCHEMA}}.organizations
    ADD CONSTRAINT organizations_slug_key UNIQUE (slug);

ALTER TABLE ONLY {{SCHEMA}}.provider_api_keys
    ADD CONSTRAINT provider_api_keys_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_assignments
    ADD CONSTRAINT rbac_assignments_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_assignments
    ADD CONSTRAINT rbac_assignments_public_id_key UNIQUE (public_id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_audit_log
    ADD CONSTRAINT rbac_audit_log_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_meta
    ADD CONSTRAINT rbac_meta_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_permission_catalog
    ADD CONSTRAINT rbac_permission_catalog_name_key UNIQUE (name);

ALTER TABLE ONLY {{SCHEMA}}.rbac_permission_catalog
    ADD CONSTRAINT rbac_permission_catalog_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_permission_catalog
    ADD CONSTRAINT rbac_permission_catalog_public_id_key UNIQUE (public_id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_definitions
    ADD CONSTRAINT rbac_role_definitions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_definitions
    ADD CONSTRAINT rbac_role_definitions_public_id_key UNIQUE (public_id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_grants
    ADD CONSTRAINT rbac_role_grants_pkey PRIMARY KEY (role_id, permission_id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_hierarchy
    ADD CONSTRAINT rbac_role_hierarchy_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_scope_role_grants
    ADD CONSTRAINT rbac_scope_role_grants_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_scope_role_grants
    ADD CONSTRAINT rbac_scope_role_grants_public_id_key UNIQUE (public_id);

ALTER TABLE ONLY {{SCHEMA}}.refresh_tokens
    ADD CONSTRAINT refresh_tokens_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.refresh_tokens
    ADD CONSTRAINT refresh_tokens_token_hash_key UNIQUE (token_hash);

ALTER TABLE ONLY {{SCHEMA}}.service_accounts
    ADD CONSTRAINT service_accounts_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.service_accounts
    ADD CONSTRAINT service_accounts_public_id_key UNIQUE (public_id);

ALTER TABLE ONLY {{SCHEMA}}.service_tokens
    ADD CONSTRAINT service_tokens_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.service_tokens
    ADD CONSTRAINT service_tokens_token_hash_key UNIQUE (token_hash);

ALTER TABLE ONLY {{SCHEMA}}.sessions
    ADD CONSTRAINT sessions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.sessions
    ADD CONSTRAINT sessions_session_hash_key UNIQUE (session_hash);

ALTER TABLE ONLY {{SCHEMA}}.signin_settings
    ADD CONSTRAINT signin_settings_pkey PRIMARY KEY (key);

ALTER TABLE ONLY {{SCHEMA}}.sso_alias_domains
    ADD CONSTRAINT sso_alias_domains_pkey PRIMARY KEY (alias, domain);

ALTER TABLE ONLY {{SCHEMA}}.sso_connection_domains
    ADD CONSTRAINT sso_connection_domains_pkey PRIMARY KEY (domain);

ALTER TABLE ONLY {{SCHEMA}}.sso_connections
    ADD CONSTRAINT sso_connections_alias_key UNIQUE (alias);

ALTER TABLE ONLY {{SCHEMA}}.sso_connections
    ADD CONSTRAINT sso_connections_organization_id_key UNIQUE (organization_id);

ALTER TABLE ONLY {{SCHEMA}}.sso_connections
    ADD CONSTRAINT sso_connections_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.sso_connections
    ADD CONSTRAINT sso_connections_public_id_key UNIQUE (public_id);

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_hierarchy
    ADD CONSTRAINT uq_auth_rbac_role_hierarchy UNIQUE (role_id, inherits_from_role_id);

ALTER TABLE ONLY {{SCHEMA}}.provider_api_keys
    ADD CONSTRAINT uq_provider_api_keys_org_provider UNIQUE (organization_id, provider_id);

ALTER TABLE ONLY {{SCHEMA}}.users
    ADD CONSTRAINT users_pkey PRIMARY KEY (id);

ALTER TABLE ONLY {{SCHEMA}}.users
    ADD CONSTRAINT users_public_id_key UNIQUE (public_id);

ALTER TABLE ONLY {{SCHEMA}}.memberships
    ADD CONSTRAINT ux_auth_memberships_org_user UNIQUE (organization_id, user_id);

ALTER TABLE ONLY {{SCHEMA}}.users
    ADD CONSTRAINT ux_auth_users_issuer_subject UNIQUE (issuer, subject);

CREATE INDEX api_key_issuance_recent ON {{SCHEMA}}.api_key_issuance_events USING btree (user_id, organization_id, created_at);

CREATE UNIQUE INDEX api_keys_cli_installation_current ON {{SCHEMA}}.api_keys USING btree (user_id, COALESCE(organization_id, (0)::bigint), installation_id, kind) WHERE ((source = 'cli'::text) AND (installation_id IS NOT NULL) AND (revoked_at IS NULL));

CREATE INDEX api_keys_issuance_owner ON {{SCHEMA}}.api_keys USING btree (user_id, organization_id, created_at);

CREATE UNIQUE INDEX application_delegations_live ON {{SCHEMA}}.application_delegations USING btree (organization_id, user_id, application_id) WHERE (revoked_at IS NULL);

CREATE INDEX directory_tokens_org_live ON {{SCHEMA}}.directory_tokens USING btree (organization_id) WHERE (revoked_at IS NULL);

CREATE INDEX identity_events_created ON {{SCHEMA}}.identity_events USING btree (created_at);

CREATE INDEX identity_events_org_cursor ON {{SCHEMA}}.identity_events USING btree (organization_id, txid, id);

CREATE INDEX idx_api_key_agent_revisions_org_key ON {{SCHEMA}}.api_key_agent_revisions USING btree (organization_id, agent_key) WHERE (agent_key IS NOT NULL);

CREATE INDEX idx_api_keys_org_agent_key ON {{SCHEMA}}.api_keys USING btree (organization_id, agent_key) WHERE (organization_id IS NOT NULL);

CREATE INDEX idx_auth_api_keys_active ON {{SCHEMA}}.api_keys USING btree (user_id, revoked_at, expires_at);

CREATE INDEX idx_auth_api_keys_hash ON {{SCHEMA}}.api_keys USING btree (hash);

CREATE INDEX idx_auth_api_keys_prefix ON {{SCHEMA}}.api_keys USING btree (prefix);

CREATE INDEX idx_auth_api_keys_service_account ON {{SCHEMA}}.api_keys USING btree (service_account_id) WHERE (service_account_id IS NOT NULL);

CREATE INDEX idx_auth_api_keys_source ON {{SCHEMA}}.api_keys USING btree (source);

CREATE INDEX idx_auth_api_keys_team ON {{SCHEMA}}.api_keys USING btree (team_id) WHERE (team_id IS NOT NULL);

CREATE INDEX idx_auth_api_keys_user ON {{SCHEMA}}.api_keys USING btree (user_id);

CREATE INDEX idx_auth_cli_login_sessions_expires ON {{SCHEMA}}.cli_login_sessions USING btree (expires_at);

CREATE INDEX idx_auth_idp_sync_runs_started ON {{SCHEMA}}.idp_sync_runs USING btree (started_at DESC);

CREATE INDEX idx_auth_invite_requests_email ON {{SCHEMA}}.invite_requests USING btree (lower(email));

CREATE INDEX idx_auth_invite_requests_requested_at ON {{SCHEMA}}.invite_requests USING btree (requested_at DESC);

CREATE INDEX idx_auth_invite_requests_status ON {{SCHEMA}}.invite_requests USING btree (status);

CREATE INDEX idx_auth_invite_requests_token ON {{SCHEMA}}.invite_requests USING btree (invite_token) WHERE (invite_token IS NOT NULL);

CREATE INDEX idx_auth_memberships_org ON {{SCHEMA}}.memberships USING btree (organization_id);

CREATE INDEX idx_auth_memberships_user ON {{SCHEMA}}.memberships USING btree (user_id);

CREATE INDEX idx_auth_org_prov_state_deadline ON {{SCHEMA}}.org_provisioning_intents USING btree (state, deadline_at);

CREATE INDEX idx_auth_rbac_assignments_principal ON {{SCHEMA}}.rbac_assignments USING btree (principal_kind, principal_id);

CREATE INDEX idx_auth_rbac_assignments_role_code ON {{SCHEMA}}.rbac_assignments USING btree (role_code);

CREATE INDEX idx_auth_rbac_assignments_scope ON {{SCHEMA}}.rbac_assignments USING btree (scope_kind, scope_id) WHERE (scope_id IS NOT NULL);

CREATE INDEX idx_auth_rbac_audit_log_occurred ON {{SCHEMA}}.rbac_audit_log USING btree (occurred_at DESC);

CREATE INDEX idx_auth_rbac_audit_log_target ON {{SCHEMA}}.rbac_audit_log USING btree (target_kind, target_id);

CREATE INDEX idx_auth_rbac_permission_catalog_scope ON {{SCHEMA}}.rbac_permission_catalog USING btree (scope_kind, resource);

CREATE INDEX idx_auth_rbac_role_grants_permission ON {{SCHEMA}}.rbac_role_grants USING btree (permission_id);

CREATE INDEX idx_auth_rbac_role_hierarchy_parent ON {{SCHEMA}}.rbac_role_hierarchy USING btree (inherits_from_role_id);

CREATE INDEX idx_auth_rbac_role_hierarchy_role ON {{SCHEMA}}.rbac_role_hierarchy USING btree (role_id);

CREATE INDEX idx_auth_rbac_scope_role_grants_scope ON {{SCHEMA}}.rbac_scope_role_grants USING btree (scope_kind, scope_id);

CREATE INDEX idx_auth_refresh_tokens_hash ON {{SCHEMA}}.refresh_tokens USING btree (token_hash);

CREATE INDEX idx_auth_refresh_tokens_user ON {{SCHEMA}}.refresh_tokens USING btree (user_id);

CREATE INDEX idx_auth_service_accounts_org ON {{SCHEMA}}.service_accounts USING btree (organization_id);

CREATE INDEX idx_auth_service_accounts_team ON {{SCHEMA}}.service_accounts USING btree (team_id) WHERE (team_id IS NOT NULL);

CREATE INDEX idx_auth_service_tokens_hash ON {{SCHEMA}}.service_tokens USING btree (token_hash);

CREATE INDEX idx_auth_service_tokens_service ON {{SCHEMA}}.service_tokens USING btree (service_name);

CREATE INDEX idx_auth_sessions_expires ON {{SCHEMA}}.sessions USING btree (expires_at);

CREATE INDEX idx_auth_sessions_user ON {{SCHEMA}}.sessions USING btree (user_id);

CREATE INDEX idx_auth_users_active_org ON {{SCHEMA}}.users USING btree (active_organization_id) WHERE (active_organization_id IS NOT NULL);

CREATE INDEX idx_auth_users_disabled_at ON {{SCHEMA}}.users USING btree (disabled_at) WHERE (disabled_at IS NOT NULL);

CREATE INDEX idx_auth_users_email ON {{SCHEMA}}.users USING btree (lower(email)) WHERE (email IS NOT NULL);

CREATE INDEX idx_email_login_challenges_email_live ON {{SCHEMA}}.email_login_challenges USING btree (lower(email)) WHERE (consumed_at IS NULL);

CREATE INDEX idx_email_login_challenges_expires ON {{SCHEMA}}.email_login_challenges USING btree (expires_at);

CREATE INDEX idx_invite_requests_organization_id ON {{SCHEMA}}.invite_requests USING btree (organization_id) WHERE (organization_id IS NOT NULL);

CREATE INDEX idx_provider_api_keys_org ON {{SCHEMA}}.provider_api_keys USING btree (organization_id);

CREATE INDEX mcp_clients_stale_idx ON {{SCHEMA}}.mcp_clients USING btree (last_used_at) WHERE (last_used_at IS NOT NULL);

CREATE INDEX mcp_clients_unused_idx ON {{SCHEMA}}.mcp_clients USING btree (created_at) WHERE (last_used_at IS NULL);

CREATE UNIQUE INDEX mcp_organization_settings_principal ON {{SCHEMA}}.mcp_organization_settings USING btree (principal_user_id) WHERE (principal_user_id IS NOT NULL);

CREATE INDEX mcp_read_grants_expiry ON {{SCHEMA}}.mcp_read_grants USING btree (expires_at);

CREATE INDEX mcp_read_grants_owner ON {{SCHEMA}}.mcp_read_grants USING btree (user_id, organization_id, created_at DESC);

CREATE INDEX mcp_read_grants_pending_expiry ON {{SCHEMA}}.mcp_read_grants USING btree (code_expires_at) WHERE (code_used_at IS NULL);

CREATE INDEX mcp_read_grants_revocation ON {{SCHEMA}}.mcp_read_grants USING btree (revoked_at) WHERE (revoked_at IS NOT NULL);

CREATE INDEX mcp_read_tokens_expiry ON {{SCHEMA}}.mcp_read_tokens USING btree (expires_at) WHERE (kind = 'access'::text);

CREATE INDEX mcp_read_tokens_grant ON {{SCHEMA}}.mcp_read_tokens USING btree (grant_id);

CREATE INDEX mcp_service_tokens_org ON {{SCHEMA}}.mcp_service_tokens USING btree (organization_id, created_at DESC);

CREATE INDEX mcp_service_tokens_org_live ON {{SCHEMA}}.mcp_service_tokens USING btree (organization_id) WHERE (revoked_at IS NULL);

CREATE INDEX sso_connection_domains_connection_idx ON {{SCHEMA}}.sso_connection_domains USING btree (connection_id);

CREATE UNIQUE INDEX uq_auth_org_prov_anchor_per_user ON {{SCHEMA}}.org_provisioning_intents USING btree (owner_user_id) WHERE ((organization_id IS NOT NULL) OR (state = ANY (ARRAY['REQUESTED'::text, 'PROVISIONED_CORE'::text, 'PROVISIONED_BOTH'::text])));

CREATE UNIQUE INDEX uq_auth_rbac_assignments_platform ON {{SCHEMA}}.rbac_assignments USING btree (principal_kind, principal_id, role_id) WHERE (scope_kind = 'platform'::text);

CREATE UNIQUE INDEX uq_auth_rbac_assignments_scoped ON {{SCHEMA}}.rbac_assignments USING btree (principal_kind, principal_id, role_id, scope_kind, scope_id) WHERE (scope_kind <> 'platform'::text);

CREATE UNIQUE INDEX uq_auth_rbac_role_definitions_per_org ON {{SCHEMA}}.rbac_role_definitions USING btree (scope_kind, name, organization_id) WHERE (organization_id IS NOT NULL);

CREATE UNIQUE INDEX uq_auth_rbac_role_definitions_system ON {{SCHEMA}}.rbac_role_definitions USING btree (scope_kind, name) WHERE (organization_id IS NULL);

CREATE UNIQUE INDEX uq_invite_requests_org_email_live ON {{SCHEMA}}.invite_requests USING btree (organization_id, lower(email)) WHERE ((organization_id IS NOT NULL) AND (deleted_at IS NULL) AND (used_at IS NULL) AND (status = ANY (ARRAY['pending'::text, 'approved'::text])));

CREATE UNIQUE INDEX uq_service_accounts_org_live_name ON {{SCHEMA}}.service_accounts USING btree (organization_id, name) WHERE (deleted_at IS NULL);

CREATE UNIQUE INDEX uq_service_accounts_principal_user ON {{SCHEMA}}.service_accounts USING btree (principal_user_id) WHERE (principal_user_id IS NOT NULL);

CREATE TRIGGER identity_events_applications AFTER INSERT OR DELETE ON {{SCHEMA}}.organization_applications FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.identity_events_applications();

CREATE TRIGGER identity_events_assignments AFTER INSERT OR DELETE OR UPDATE ON {{SCHEMA}}.rbac_assignments FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.identity_events_assignments();

CREATE TRIGGER identity_events_delegations AFTER INSERT OR UPDATE OF revoked_at ON {{SCHEMA}}.application_delegations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.identity_events_delegations();

CREATE TRIGGER identity_events_directory_tokens AFTER INSERT OR UPDATE OF revoked_at ON {{SCHEMA}}.directory_tokens FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.identity_events_credentials();

CREATE TRIGGER identity_events_mcp_service_tokens AFTER INSERT OR UPDATE OF revoked_at ON {{SCHEMA}}.mcp_service_tokens FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.identity_events_credentials();

CREATE TRIGGER identity_events_memberships AFTER INSERT OR DELETE OR UPDATE ON {{SCHEMA}}.memberships FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.identity_events_memberships();

CREATE TRIGGER identity_events_organizations AFTER UPDATE OF archived_at, deleted_at ON {{SCHEMA}}.organizations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.identity_events_organizations();

CREATE TRIGGER identity_events_users AFTER UPDATE OF disabled_at, deleted_at, issuer, subject ON {{SCHEMA}}.users FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.identity_events_users();

CREATE TRIGGER trg_api_key_agent_revisions_append_only BEFORE DELETE OR UPDATE ON {{SCHEMA}}.api_key_agent_revisions FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.api_key_agent_revisions_append_only();

CREATE TRIGGER trg_api_keys_agent_revision_insert AFTER INSERT ON {{SCHEMA}}.api_keys FOR EACH ROW WHEN ((new.agent_revision > 0)) EXECUTE FUNCTION {{SCHEMA}}.api_keys_record_agent_revision();

CREATE TRIGGER trg_api_keys_agent_revision_monotone BEFORE UPDATE ON {{SCHEMA}}.api_keys FOR EACH ROW WHEN (((new.agent_revision IS DISTINCT FROM old.agent_revision) OR (new.agent_type IS DISTINCT FROM old.agent_type) OR (new.agent_label IS DISTINCT FROM old.agent_label) OR (new.agent_key IS DISTINCT FROM old.agent_key))) EXECUTE FUNCTION {{SCHEMA}}.api_keys_agent_revision_monotone();

CREATE TRIGGER trg_api_keys_agent_revision_update AFTER UPDATE ON {{SCHEMA}}.api_keys FOR EACH ROW WHEN ((new.agent_revision IS DISTINCT FROM old.agent_revision)) EXECUTE FUNCTION {{SCHEMA}}.api_keys_record_agent_revision();

CREATE TRIGGER trg_api_keys_container_immutable BEFORE UPDATE ON {{SCHEMA}}.api_keys FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.api_keys_container_is_immutable();

CREATE TRIGGER trg_api_keys_default_team_immutable BEFORE UPDATE ON {{SCHEMA}}.api_keys FOR EACH ROW WHEN ((old.default_team_id IS DISTINCT FROM new.default_team_id)) EXECUTE FUNCTION {{SCHEMA}}.api_keys_default_team_is_immutable();

CREATE TRIGGER trg_api_keys_team_matches_owner BEFORE INSERT ON {{SCHEMA}}.api_keys FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.api_keys_team_matches_owner();

CREATE TRIGGER trg_auth_api_key_binding_immutable BEFORE UPDATE ON {{SCHEMA}}.api_keys FOR EACH ROW WHEN (((old.organization_id IS DISTINCT FROM new.organization_id) OR (old.billing_subject_id IS DISTINCT FROM new.billing_subject_id) OR (old.provisioning_intent_id IS DISTINCT FROM new.provisioning_intent_id))) EXECUTE FUNCTION {{SCHEMA}}.auth_api_key_binding_is_immutable();

CREATE TRIGGER trg_auth_api_key_requires_binding BEFORE INSERT ON {{SCHEMA}}.api_keys FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.auth_api_key_requires_binding();

CREATE TRIGGER trg_rbac_assignments_role_code BEFORE INSERT OR UPDATE ON {{SCHEMA}}.rbac_assignments FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.rbac_assignments_sync_role_code();

CREATE TRIGGER trg_service_accounts_container_immutable BEFORE UPDATE ON {{SCHEMA}}.service_accounts FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.service_accounts_container_is_immutable();

ALTER TABLE ONLY {{SCHEMA}}.api_key_issuance_events
    ADD CONSTRAINT api_key_issuance_events_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.api_keys
    ADD CONSTRAINT api_keys_service_account_id_fkey FOREIGN KEY (service_account_id) REFERENCES {{SCHEMA}}.service_accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.api_keys
    ADD CONSTRAINT api_keys_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.application_delegations
    ADD CONSTRAINT application_delegations_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.application_delegations
    ADD CONSTRAINT application_delegations_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.cli_login_sessions
    ADD CONSTRAINT cli_login_sessions_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

ALTER TABLE ONLY {{SCHEMA}}.cli_login_sessions
    ADD CONSTRAINT cli_login_sessions_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.directory_tokens
    ADD CONSTRAINT directory_tokens_created_by_fkey FOREIGN KEY (created_by) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

ALTER TABLE ONLY {{SCHEMA}}.directory_tokens
    ADD CONSTRAINT directory_tokens_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.api_keys
    ADD CONSTRAINT fk_auth_api_keys_organization FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE RESTRICT NOT VALID;

ALTER TABLE ONLY {{SCHEMA}}.api_keys
    ADD CONSTRAINT fk_auth_api_keys_provisioning_intent FOREIGN KEY (provisioning_intent_id) REFERENCES {{SCHEMA}}.org_provisioning_intents(id) ON DELETE RESTRICT NOT VALID;

ALTER TABLE ONLY {{SCHEMA}}.invite_requests
    ADD CONSTRAINT invite_requests_accepted_by_user_id_fkey FOREIGN KEY (accepted_by_user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

ALTER TABLE ONLY {{SCHEMA}}.invite_requests
    ADD CONSTRAINT invite_requests_invited_by_user_id_fkey FOREIGN KEY (invited_by_user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

ALTER TABLE ONLY {{SCHEMA}}.invite_requests
    ADD CONSTRAINT invite_requests_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.invite_requests
    ADD CONSTRAINT invite_requests_reviewed_by_fkey FOREIGN KEY (reviewed_by) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

ALTER TABLE ONLY {{SCHEMA}}.mcp_organization_settings
    ADD CONSTRAINT mcp_organization_settings_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

ALTER TABLE ONLY {{SCHEMA}}.mcp_organization_settings
    ADD CONSTRAINT mcp_organization_settings_principal_user_id_fkey FOREIGN KEY (principal_user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.mcp_organization_settings
    ADD CONSTRAINT mcp_organization_settings_updated_by_fkey FOREIGN KEY (updated_by) REFERENCES {{SCHEMA}}.users(id);

ALTER TABLE ONLY {{SCHEMA}}.mcp_read_grants
    ADD CONSTRAINT mcp_read_grants_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

ALTER TABLE ONLY {{SCHEMA}}.mcp_read_grants
    ADD CONSTRAINT mcp_read_grants_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id);

ALTER TABLE ONLY {{SCHEMA}}.mcp_read_tokens
    ADD CONSTRAINT mcp_read_tokens_grant_id_fkey FOREIGN KEY (grant_id) REFERENCES {{SCHEMA}}.mcp_read_grants(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.mcp_service_tokens
    ADD CONSTRAINT mcp_service_tokens_created_by_fkey FOREIGN KEY (created_by) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

ALTER TABLE ONLY {{SCHEMA}}.mcp_service_tokens
    ADD CONSTRAINT mcp_service_tokens_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.memberships
    ADD CONSTRAINT memberships_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.memberships
    ADD CONSTRAINT memberships_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.org_provisioning_intents
    ADD CONSTRAINT org_provisioning_intents_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.org_provisioning_intents
    ADD CONSTRAINT org_provisioning_intents_owner_user_id_fkey FOREIGN KEY (owner_user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.organization_applications
    ADD CONSTRAINT organization_applications_enabled_by_fkey FOREIGN KEY (enabled_by) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

ALTER TABLE ONLY {{SCHEMA}}.organization_applications
    ADD CONSTRAINT organization_applications_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.provider_api_keys
    ADD CONSTRAINT provider_api_keys_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.rbac_assignments
    ADD CONSTRAINT rbac_assignments_granted_by_user_id_fkey FOREIGN KEY (granted_by_user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

ALTER TABLE ONLY {{SCHEMA}}.rbac_assignments
    ADD CONSTRAINT rbac_assignments_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.rbac_assignments
    ADD CONSTRAINT rbac_assignments_role_id_fkey FOREIGN KEY (role_id) REFERENCES {{SCHEMA}}.rbac_role_definitions(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_definitions
    ADD CONSTRAINT rbac_role_definitions_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_grants
    ADD CONSTRAINT rbac_role_grants_permission_id_fkey FOREIGN KEY (permission_id) REFERENCES {{SCHEMA}}.rbac_permission_catalog(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_grants
    ADD CONSTRAINT rbac_role_grants_role_id_fkey FOREIGN KEY (role_id) REFERENCES {{SCHEMA}}.rbac_role_definitions(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_hierarchy
    ADD CONSTRAINT rbac_role_hierarchy_inherits_from_role_id_fkey FOREIGN KEY (inherits_from_role_id) REFERENCES {{SCHEMA}}.rbac_role_definitions(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.rbac_role_hierarchy
    ADD CONSTRAINT rbac_role_hierarchy_role_id_fkey FOREIGN KEY (role_id) REFERENCES {{SCHEMA}}.rbac_role_definitions(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.rbac_scope_role_grants
    ADD CONSTRAINT rbac_scope_role_grants_role_id_fkey FOREIGN KEY (role_id) REFERENCES {{SCHEMA}}.rbac_role_definitions(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.refresh_tokens
    ADD CONSTRAINT refresh_tokens_session_id_fkey FOREIGN KEY (session_id) REFERENCES {{SCHEMA}}.sessions(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.refresh_tokens
    ADD CONSTRAINT refresh_tokens_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.service_accounts
    ADD CONSTRAINT service_accounts_created_by_fkey FOREIGN KEY (created_by) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

ALTER TABLE ONLY {{SCHEMA}}.service_accounts
    ADD CONSTRAINT service_accounts_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.service_accounts
    ADD CONSTRAINT service_accounts_principal_user_id_fkey FOREIGN KEY (principal_user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE RESTRICT;

ALTER TABLE ONLY {{SCHEMA}}.sessions
    ADD CONSTRAINT sessions_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE SET NULL;

ALTER TABLE ONLY {{SCHEMA}}.sessions
    ADD CONSTRAINT sessions_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.sso_connection_domains
    ADD CONSTRAINT sso_connection_domains_connection_id_fkey FOREIGN KEY (connection_id) REFERENCES {{SCHEMA}}.sso_connections(id) ON DELETE CASCADE;

ALTER TABLE ONLY {{SCHEMA}}.users
    ADD CONSTRAINT users_active_organization_id_fkey FOREIGN KEY (active_organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE SET NULL;

-- Seed data
INSERT INTO {{SCHEMA}}.api_key_binding_policy (id, legacy_cutover_at, created_at) VALUES (1, now(), now());
INSERT INTO {{SCHEMA}}.identity_event_floor (id, pruned_txid, pruned_at) VALUES (1, '0', NULL);
INSERT INTO {{SCHEMA}}.rbac_meta (id, schema_version, updated_at, team_derivation_cutoff) VALUES (1, 14, now(), now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (3, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'admin.feature_flags.manage', 'Manage feature flags', 'platform', 'admin', 'flags', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (4, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'admin.invites.manage', 'Manage invite requests', 'platform', 'admin', 'invites', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (6, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'admin.models.manage', 'Manage models', 'platform', 'admin', 'models', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (8, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'admin.settings.manage', 'Manage global settings', 'platform', 'admin', 'settings', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (9, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'admin.users.manage', 'Manage users (admin panel)', 'platform', 'admin', 'users', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (10, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'admin.workspace.manage', 'Manage workspace', 'platform', 'admin', 'workspace', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (11, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.admin', 'Administer organization RBAC-gated surfaces', 'org', 'organization', 'admin', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (13, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.billing.manage', 'Manage billing', 'org', 'billing', 'manage', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (14, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.billing.view', 'View billing', 'org', 'billing', 'view', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (15, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.delete', 'Delete the organization', 'org', 'organization', 'delete', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (17, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.members.invite', 'Invite org members', 'org', 'members', 'invite', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (20, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.members.view', 'View org members', 'org', 'members', 'view', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (21, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.models.manage', 'Manage models (providers, provider models, catalogs)', 'org', 'models', 'manage', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (25, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.transfer_ownership', 'Transfer org ownership', 'org', 'organization', 'transfer_ownership', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (26, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'platform.members.invite', 'Invite platform members', 'platform', 'members', 'invite', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (27, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'platform.members.manage_roles', 'Assign platform roles', 'platform', 'members', 'manage_roles', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (28, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'platform.members.view', 'View platform members list', 'platform', 'members', 'view', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (29, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'platform.organization.view', 'View organization summary', 'platform', 'organization', 'view', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (75, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.usage_limits.manage', 'Manage usage-limit policies for the organization, its teams, and its members', 'org', 'usage_limits', 'manage', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (77, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'team.admin', 'Administer team RBAC-gated surfaces', 'team', 'team', 'admin', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (78, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'team.view', 'View the team', 'team', 'team', 'view', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (81, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'team.transfer_ownership', 'Transfer team ownership', 'team', 'team', 'transfer_ownership', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (82, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'team.members.view', 'View team members', 'team', 'members', 'view', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (87, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'team.usage.view', 'View the team''s AI spend and usage', 'team', 'usage', 'view', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (88, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.outcomes.report', 'Report own workload runs and outcomes', 'org', 'outcomes', 'report', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (89, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.outcomes.verify', 'Verify organization outcome evidence', 'org', 'outcomes', 'verify', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (90, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.providers.manage', 'Manage the organization''s own provider keys (bring your own key)', 'org', 'providers', 'manage', now());
INSERT INTO {{SCHEMA}}.rbac_permission_catalog (id, public_id, name, description, scope_kind, resource, action, created_at) VALUES (91, 'perm_' || replace(gen_random_uuid()::text, '-', ''), 'org.agents.manage', 'Create and manage the organization''s agents (service accounts) and their keys', 'org', 'agents', 'manage', now());
INSERT INTO {{SCHEMA}}.rbac_role_definitions (id, public_id, name, display_name, description, scope_kind, is_system, organization_id, created_at, updated_at) VALUES (1, 'role_' || replace(gen_random_uuid()::text, '-', ''), 'admin', 'Admin', 'Manage members, settings, and content within the scope.', 'org', true, NULL, now(), now());
INSERT INTO {{SCHEMA}}.rbac_role_definitions (id, public_id, name, display_name, description, scope_kind, is_system, organization_id, created_at, updated_at) VALUES (3, 'role_' || replace(gen_random_uuid()::text, '-', ''), 'member', 'Member', 'Read access plus collaborative writes; no management actions.', 'org', true, NULL, now(), now());
INSERT INTO {{SCHEMA}}.rbac_role_definitions (id, public_id, name, display_name, description, scope_kind, is_system, organization_id, created_at, updated_at) VALUES (4, 'role_' || replace(gen_random_uuid()::text, '-', ''), 'owner', 'Owner', 'Full control of the scope, including deletion and ownership transfer.', 'org', true, NULL, now(), now());
INSERT INTO {{SCHEMA}}.rbac_role_definitions (id, public_id, name, display_name, description, scope_kind, is_system, organization_id, created_at, updated_at) VALUES (5, 'role_' || replace(gen_random_uuid()::text, '-', ''), 'admin', 'Admin', 'Manage members, settings, and content within the scope.', 'platform', true, NULL, now(), now());
INSERT INTO {{SCHEMA}}.rbac_role_definitions (id, public_id, name, display_name, description, scope_kind, is_system, organization_id, created_at, updated_at) VALUES (7, 'role_' || replace(gen_random_uuid()::text, '-', ''), 'member', 'Member', 'Read access plus collaborative writes; no management actions.', 'platform', true, NULL, now(), now());
INSERT INTO {{SCHEMA}}.rbac_role_definitions (id, public_id, name, display_name, description, scope_kind, is_system, organization_id, created_at, updated_at) VALUES (8, 'role_' || replace(gen_random_uuid()::text, '-', ''), 'owner', 'Owner', 'Full control of the scope, including deletion and ownership transfer.', 'platform', true, NULL, now(), now());
INSERT INTO {{SCHEMA}}.rbac_role_definitions (id, public_id, name, display_name, description, scope_kind, is_system, organization_id, created_at, updated_at) VALUES (13, 'role_' || replace(gen_random_uuid()::text, '-', ''), 'owner', 'Owner', 'Full control of the team, including deletion and ownership transfer.', 'team', true, NULL, now(), now());
INSERT INTO {{SCHEMA}}.rbac_role_definitions (id, public_id, name, display_name, description, scope_kind, is_system, organization_id, created_at, updated_at) VALUES (14, 'role_' || replace(gen_random_uuid()::text, '-', ''), 'admin', 'Admin', 'Manage the team''s members and settings.', 'team', true, NULL, now(), now());
INSERT INTO {{SCHEMA}}.rbac_role_definitions (id, public_id, name, display_name, description, scope_kind, is_system, organization_id, created_at, updated_at) VALUES (16, 'role_' || replace(gen_random_uuid()::text, '-', ''), 'member', 'Member', 'Belong to the team and see who else does.', 'team', true, NULL, now(), now());
INSERT INTO {{SCHEMA}}.rbac_role_definitions (id, public_id, name, display_name, description, scope_kind, is_system, organization_id, created_at, updated_at) VALUES (17, 'role_' || replace(gen_random_uuid()::text, '-', ''), 'billing_admin', 'Billing Admin', 'Read organization usage and manage spend limits. No access to members, settings or org configuration.', 'org', true, NULL, now(), now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (1, 11, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (1, 13, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (1, 14, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (1, 17, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (1, 20, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (1, 21, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (3, 20, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 11, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 13, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 14, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 15, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 17, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 20, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 21, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 25, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (5, 3, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (5, 4, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (5, 6, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (5, 8, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (5, 9, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (5, 10, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (5, 26, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (5, 27, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (5, 28, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (5, 29, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (7, 29, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (8, 3, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (8, 4, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (8, 6, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (8, 8, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (8, 9, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (8, 10, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (8, 26, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (8, 27, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (8, 28, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (8, 29, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (1, 75, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 75, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (13, 77, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (13, 78, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (13, 81, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (13, 82, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (13, 87, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (14, 77, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (14, 78, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (14, 82, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (14, 87, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (16, 78, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (16, 82, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (17, 13, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (17, 14, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (17, 75, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (1, 88, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (1, 89, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (17, 88, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (3, 88, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 88, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 89, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (1, 90, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 90, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (1, 91, now());
INSERT INTO {{SCHEMA}}.rbac_role_grants (role_id, permission_id, granted_at) VALUES (4, 91, now());
SELECT pg_catalog.setval('{{SCHEMA}}.rbac_permission_catalog_id_seq', 91, true);
SELECT pg_catalog.setval('{{SCHEMA}}.rbac_role_definitions_id_seq', 17, true);
