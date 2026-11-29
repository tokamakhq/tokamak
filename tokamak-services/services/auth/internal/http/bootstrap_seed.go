package httpapi

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/application"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// startExpirySweeper hard-deletes expired assignments / scope grants on an
// hourly tick. Expired rows are inert (every read filters them) — this is
// hygiene, replacing the sweep job that lived next to the retired core RBAC
// engine. The goroutine exits when the parent context is cancelled.
//
// Expired assignments protected by the owner floor (the scope's last owner)
// are skipped by the store and reported here at warn level: the scope needs
// an explicit ownership transfer, not silent deletion of its only owner.
func startExpirySweeper(parent context.Context, store *authpostgres.Store) {
	if store == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-parent.Done():
				return
			case <-ticker.C:
			}
			ctx, cancel := context.WithTimeout(parent, 30*time.Second)
			swept, skipped, err := store.SweepExpiredGrants(ctx)
			cancel()
			if err != nil {
				log.Warn().Err(err).Msg("rbac expiry sweep failed")
				continue
			}
			if swept > 0 {
				log.Info().Int64("rows", swept).Msg("rbac expiry sweep removed expired grants")
			}
			if skipped > 0 {
				log.Warn().Int64("rows", skipped).
					Msg("rbac expiry sweep kept expired last-owner assignments — transfer ownership to release them")
			}
		}
	}()
}

// startProvisioningReaper enforces the personal-org provisioning deadline
// (contract PP-5): every intent whose deadline has passed while still live is
// driven to FAILED(timeout) and the keys waiting on it are revoked.
//
// This is the guarantee that makes the intent state machine safe to expose. A
// zero-org user's first key is created UNUSABLE and stays that way until core
// completes the handshake; if core never does — it is down, the outbox is
// stuck, the feature is not deployed yet — the key would otherwise answer 503
// forever and the user could not tell it from a transient fault. PP-5's answer
// is that the platform must eventually say "no": revoke the key so the user
// sees a dead credential and retries.
//
// The tick is a minute rather than the hour the RBAC sweeper uses because the
// deadline is minutes (15 by default), so an hourly sweep would overshoot it
// by up to 4x and make the observed timeout mostly a function of the tick.
func startProvisioningReaper(parent context.Context, svc *application.OrgProvisioningService) {
	if svc == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-parent.Done():
				return
			case <-ticker.C:
			}
			ctx, cancel := context.WithTimeout(parent, 30*time.Second)
			closed, err := svc.SweepExpired(ctx, time.Now().UTC())
			cancel()
			if err != nil {
				log.Warn().Err(err).Msg("org provisioning deadline sweep failed")
				continue
			}
			if len(closed) > 0 {
				// Warn, not info: a timed-out provisioning intent means a user
				// asked for a key and the platform failed to deliver one. It
				// should be visible even when nobody is looking at auth.
				log.Warn().Int("intents", len(closed)).
					Msg("org provisioning intents timed out; their api keys were revoked")
			}
		}
	}()
}

// seedPlatformOwners grants the platform/owner RBAC assignment to every
// SYSTEM_ADMIN_EMAIL operator who already has a users row. Auth is the
// authoritative RBAC store, so the seed runs here at startup — not in core —
// and converges on every deploy.
//
// Operators who have never logged in have no users row yet; they are skipped
// (logged at info) and still pass admin gates through the email allowlist in
// the authorize/identity handlers until the next restart after first login
// picks them up.
func seedPlatformOwners(ctx context.Context, store *authpostgres.Store, emails []string) {
	if store == nil || len(emails) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, email := range emails {
		granted, err := store.EnsurePlatformOwnerByEmail(ctx, email)
		if err != nil {
			// Non-fatal: the email-allowlist path still admits the operator;
			// the next boot retries the durable grant.
			log.Warn().Err(err).Str("email", email).
				Msg("system_admin_email seed: platform-owner grant failed")
			continue
		}
		if granted > 0 {
			log.Info().Str("email", email).Int("users_granted", granted).
				Msg("system_admin_email seed: granted platform/owner")
		}
	}
}
