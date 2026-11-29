package adminconfig

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"

	"github.com/rs/zerolog/log"
)

// ErrNotPeerService marks a request for a service that owns no admin-editable
// settings. Callers distinguish it from a store failure: the first is a
// permanent 404, the second a transient 503 the peer must retry.
var ErrNotPeerService = errors.New("service has no admin-editable settings")

// PeerSnapshot is the runtime-config payload one peer service polls from core.
//
// Settings carries ONLY keys with a stored admin override, keyed by runtime
// name. A key the operator has not touched is deliberately absent rather than
// present with a catalog default: the peer must keep resolving it from its own
// environment, which core cannot see. "Absent" therefore means "you decide",
// and the peer's re-apply is a total replacement of the override set — a key
// that disappears from one poll to the next has been reset, and the peer
// reverts it to its own environment value.
type PeerSnapshot struct {
	Service     string            `json:"service"`
	Fingerprint string            `json:"fingerprint"`
	Settings    map[string]string `json:"settings"`
}

// PeerSnapshot builds the delivery payload for one peer service.
//
// A stored value that no longer validates (registry narrowed, or a direct DB
// edit) is dropped from the payload and logged rather than failing the whole
// response: one bad row must not strand every other override at the peer.
func (s *Service) PeerSnapshot(ctx context.Context, service string) (*PeerSnapshot, error) {
	if !PeerServices[service] {
		return nil, fmt.Errorf("%w: %q", ErrNotPeerService, service)
	}
	entries, err := s.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	settings := make(map[string]string)
	for _, e := range entries {
		reg, ok := RegistryMap[e.ConfigKey]
		if !ok || !reg.Editable || reg.Service != service {
			continue
		}
		if e.Source != SourceAdmin || e.ConfigValue == "" {
			continue
		}
		if err := validateValue(e.ConfigKey, e.ConfigValue); err != nil {
			log.Warn().Err(err).Str("config_key", e.ConfigKey).Str("service", service).
				Msg("platform settings: stored peer override rejected, not delivered")
			continue
		}
		settings[reg.RuntimeName] = e.ConfigValue
	}
	return &PeerSnapshot{
		Service:     service,
		Fingerprint: peerFingerprint(settings),
		Settings:    settings,
	}, nil
}

// peerFingerprint digests the delivered content, not the store.
//
// Repository.Fingerprint moves whenever ANY row changes, including a core-only
// edit that no peer cares about; using it here would make every gateway
// re-apply its traffic plane on an unrelated write. A content digest changes
// exactly when what this service receives changes, so an unchanged digest is a
// real "nothing to do".
func peerFingerprint(settings map[string]string) string {
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		// Length-prefixed so no value can forge a different key/value split.
		fmt.Fprintf(h, "%d:%s=%d:%s\n", len(k), k, len(settings[k]), settings[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}
