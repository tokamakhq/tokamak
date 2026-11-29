package orgcredential

import (
	"context"
	"fmt"

	"github.com/rs/zerolog/log"
)

// Background upkeep for stored keys (jobs.BYOKMaintenanceJob): re-sealing
// secrets under the current encryption key, and a daily re-check that each
// active key still reaches the models it maps.

// KeyRotator is the part of the cipher Rekey needs beyond Cipher (the Claude
// Pool cipher has it).
type KeyRotator interface {
	CurrentKeyID() string
	DecryptableKeyIDs() []string
}

// Rekey re-encrypts up to limit keys that are not under the current
// encryption key, so a previous key can be retired after a rotation. A key it
// cannot open is left as it is and logged: a background sweep with no request
// behind it must not disable keys because this server is misconfigured.
func (s *Service) Rekey(ctx context.Context, limit int) (int, error) {
	kr, ok := s.cipher.(KeyRotator)
	if s.cipher == nil || !ok {
		return 0, nil
	}
	rows, err := s.repo.ListForRekey(ctx, kr.CurrentKeyID(), kr.DecryptableKeyIDs(), limit)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, c := range rows {
		plain, err := s.cipher.Decrypt(c.KeyID, c.Ciphertext, aad(c.OrganizationID, c.PublicID))
		if err != nil {
			log.Error().Err(err).Str("credential", c.PublicID).Str("key_id", c.KeyID).
				Msg("[byok] rekey: cannot decrypt an organization key; left unchanged for the next sweep")
			continue
		}
		ct, kid, err := s.cipher.Encrypt(plain, aad(c.OrganizationID, c.PublicID))
		if err != nil {
			return done, err
		}
		if err := s.repo.UpdateCiphertext(ctx, c.ID, ct, kid); err != nil {
			return done, err
		}
		s.invalidate(c.OrganizationID, c.PublicID)
		done++
	}
	return done, nil
}

// Reverify re-checks up to limit active keys with an id above afterID and
// returns the last id it looked at (0 when the pass is complete). For each key
// it lists the account's models: a rejected key (401) is disabled exactly as
// on the request path. Otherwise each enabled mapping is probed again, free of
// charge: a model the account can no longer use stops serving from the key,
// and a verified one records when it was last seen working.
func (s *Service) Reverify(ctx context.Context, afterID int64, limit int) (int64, error) {
	if s.cipher == nil {
		return 0, nil
	}
	creds, err := s.repo.ActiveCredentialsAfter(ctx, afterID, limit)
	if err != nil {
		return afterID, err
	}
	if len(creds) == 0 {
		return 0, nil
	}
	enabled := map[uint]bool{}
	for i := range creds {
		c := creds[i]
		on, seen := enabled[c.OrganizationID]
		if !seen {
			on = s.Enabled(ctx, c.OrganizationID)
			enabled[c.OrganizationID] = on
		}
		if !on {
			continue
		}
		s.reverifyOne(ctx, &c)
	}
	last := creds[len(creds)-1].ID
	if len(creds) < limit {
		return 0, nil
	}
	return last, nil
}

func (s *Service) reverifyOne(ctx context.Context, c *Credential) {
	ep, ok := s.cfg.Endpoints.EndpointFor(c.Kind)
	if !ok {
		return
	}
	secret, err := s.decrypt(c)
	if err != nil {
		return // this server's configuration; the request path records it
	}
	probe := s.prober.ListModels(ctx, ep, secret)
	if !probe.OK {
		if probe.Status == 401 {
			s.autoDisable(ctx, c, "401 authentication_error",
				fmt.Sprintf("%s rejected the key in the daily check (%s)", providerName(c.Kind), probe.Reason))
		}
		return // anything else says nothing about the key
	}
	models, err := s.repo.ListModels(ctx, []int64{c.ID})
	if err != nil {
		return
	}
	for _, m := range models {
		if !m.Enabled {
			continue
		}
		access, detail := s.prober.CheckModel(ctx, ep, secret, m.UpstreamModelID)
		switch access {
		case AccessVerified:
			_ = s.repo.SetModelAccess(ctx, c.ID, m.ModelPublicID, AccessVerified, "")
		case AccessDenied, AccessUnlisted:
			if err := s.repo.SetModelAccess(ctx, c.ID, m.ModelPublicID, access, detail); err == nil {
				s.event(ctx, c, EventModelDenied, fmt.Sprintf("%s: the daily check found %s (%s)", m.ModelPublicID, access, detail), nil)
				s.invalidate(c.OrganizationID, c.PublicID)
			}
		}
	}
}
