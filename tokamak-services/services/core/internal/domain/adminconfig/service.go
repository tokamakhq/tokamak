package adminconfig

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/core/internal/config"
)

// Service manages admin-configurable config overrides.
type Service struct {
	repo Repository
}

func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

// SyncFromConfig records resolved non-secret startup defaults in env_value.
// It never overwrites existing admin overrides (source='admin').
// Called during DataInitializer.Install() after DB is ready.
func (s *Service) SyncFromConfig(ctx context.Context) error {
	if err := s.repo.RetireKeys(ctx, RetiredKeys); err != nil {
		return err
	}
	entries := make([]AdminConfigEntry, 0, len(Registry))
	for _, reg := range Registry {
		envVal := ""
		// A peer-service key has no env_value core could record: core cannot
		// read another binary's environment. The row is still written, so the
		// key is listable and overridable; its baseline is the catalog default
		// carried in RegistryEntry.DefaultValue, not a value core invented.
		if cfg := config.Pristine(); cfg != nil && reg.Service == "core" {
			if field, ok := envField(cfg, reg.ConfigKey); ok && field.IsValid() && field.Kind() != reflect.Invalid {
				envVal = fmt.Sprint(field.Interface())
			}
		}
		entries = append(entries, AdminConfigEntry{
			ConfigKey:   reg.ConfigKey,
			ConfigValue: envVal,
			EnvValue:    envVal,
			Source:      SourceEnv,
			IsSensitive: reg.IsSensitive,
			Category:    reg.Category,
			Description: reg.Description,
		})
	}
	return s.repo.BulkUpsertEnvValues(ctx, entries)
}

// ErrSnapshotNotPublished marks a RebuildSnapshot outcome in which NO new
// snapshot was published — the previous snapshot (or the boot config) remains
// in effect. Callers that track the store fingerprint must NOT advance it on
// this error, so the missed change is retried.
var ErrSnapshotNotPublished = errors.New("runtime snapshot not published")

// ApplyOverrides reads all entries where source='admin' and applies them to cfg.
// Called after SyncFromConfig and before application.Start(): this is the
// restart-class application path, mutating the boot config before wiring.
func (s *Service) ApplyOverrides(ctx context.Context, cfg *config.Config) error {
	entries, err := s.repo.List(ctx)
	if err != nil {
		return fmt.Errorf("list admin config: %w", err)
	}
	return applyStoredOverrides(cfg, entries)
}

// applyStoredOverrides applies every valid stored admin override to cfg and
// reports the rejected ones. Shared by the boot path (ApplyOverrides) and the
// online rebuild path (RebuildSnapshot).
func applyStoredOverrides(cfg *config.Config, entries []AdminConfigEntry) error {
	applicable := make([]AdminConfigEntry, 0, len(entries))
	var rejected []error
	for _, e := range entries {
		if e.Source != SourceAdmin {
			continue
		}
		reg, ok := RegistryMap[e.ConfigKey]
		if !ok || !reg.Editable {
			continue
		}
		// Peer-service overrides are delivered to their owning binary over the
		// internal runtime-config endpoint; they are not core settings and
		// must never be matched against core's own env tags. Skipping before
		// validateValue also keeps a peer key that happens to share a core
		// tag name from writing itself into core's Config.
		if reg.Service != "core" {
			continue
		}
		// No empty-value skip here: the API refuses empty overrides, so an
		// empty admin row means a direct DB edit or legacy data. Letting it
		// fall through to validateValue reports it in the rejection list
		// instead of leaving the UI's "override" badge and the live runtime
		// silently disagreeing.
		if err := validateValue(e.ConfigKey, e.ConfigValue); err != nil {
			rejected = append(rejected, fmt.Errorf("admin override %s rejected: %w", e.ConfigKey, err))
			continue
		}
		if err := validateEffectiveOverride(cfg, e.ConfigKey, e.ConfigValue); err != nil {
			rejected = append(rejected, fmt.Errorf("admin override %s rejected: %w", e.ConfigKey, err))
			continue
		}
		applicable = append(applicable, e)
	}
	for _, e := range applicable {
		applyToConfig(cfg, e.ConfigKey, e.ConfigValue)
	}
	return errors.Join(rejected...)
}

// RebuildSnapshot recomputes the runtime configuration snapshot from the
// pristine baseline plus every currently valid admin override, and publishes
// it for config.Runtime() readers. Restart-class overrides are included too —
// harmless, because only hot-key call sites read the snapshot, and it makes
// promoting a key to hot a call-site-only change.
//
// When the store cannot be read, NOTHING is published and the error wraps
// ErrSnapshotNotPublished: publishing the pristine baseline on a transient
// read failure would silently revert every hot override process-wide, which
// is strictly worse than serving the last good snapshot. Per-key validation
// rejections do not block the rebuild — the valid overrides are published and
// the rejections are reported.
func (s *Service) RebuildSnapshot(ctx context.Context) error {
	base := config.Pristine()
	if base == nil {
		return fmt.Errorf("%w: no configuration baseline available", ErrSnapshotNotPublished)
	}
	entries, err := s.repo.List(ctx)
	if err != nil {
		return fmt.Errorf("%w: list admin config: %w", ErrSnapshotNotPublished, err)
	}
	rejected := applyStoredOverrides(base, entries)
	config.PublishRuntime(base)
	return rejected
}

// List returns every visible entry: editable rows from the store, then
// read-only registry entries served from memory, all with computed metadata.
func (s *Service) List(ctx context.Context) ([]AdminConfigEntry, error) {
	entries, err := s.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]AdminConfigEntry, 0, len(entries)+len(ReadOnlyRegistry))
	for _, e := range entries {
		reg, ok := RegistryMap[e.ConfigKey]
		if !ok {
			continue
		}
		e.Status = computeStatus(e, reg)
		// Deliberate belt-and-braces: registry construction excludes every
		// sensitive key (asserted by TestRegistryExposesNoForbiddenOrSensitiveKey),
		// so this branch is dead today. It stays so that a future relaxation
		// of that invariant masks by default instead of leaking by default.
		if e.IsSensitive {
			e.ConfigValue = MaskValue(e.ConfigValue)
			e.EnvValue = MaskValue(e.EnvValue)
		}
		s.decorate(&e, reg)
		result = append(result, e)
	}
	for _, reg := range ReadOnlyRegistry {
		result = append(result, s.readOnlyEntry(reg))
	}
	return result, nil
}

// decorate fills the computed (non-persisted) fields of an editable entry.
func (s *Service) decorate(e *AdminConfigEntry, reg RegistryEntry) {
	e.Service = reg.Service
	e.RuntimeName = reg.RuntimeName
	e.ValueType = reg.ValueType
	e.Options = reg.Options
	e.DefaultValue = reg.DefaultValue
	e.Reload = reg.Reload
	e.Editable = true
	// Ensure display metadata tracks the registry even for rows written
	// before a category/description change.
	e.Category = reg.Category
	e.Description = reg.Description

	applied := ""
	if reg.Service == "core" {
		var src *config.Config
		if reg.Reload == ReloadHot {
			src = config.Runtime()
		} else {
			src = config.GetGlobal()
		}
		if src != nil {
			if field, ok := envField(src, reg.ConfigKey); ok && field.IsValid() {
				applied = fmt.Sprint(field.Interface())
			}
		}
	} else if e.Source == SourceAdmin {
		// The applied value of a peer key is whatever core is publishing for
		// it — core cannot observe what the peer actually resolved. With no
		// override core publishes nothing, so "applied" is honestly unknown
		// rather than the catalog default.
		applied = e.ConfigValue
	}
	e.AppliedValue = applied
	e.PendingRestart = reg.Service == "core" && reg.Reload == ReloadRestart &&
		e.Source == SourceAdmin && e.ConfigValue != "" &&
		!valuesEquivalent(reg.ValueType, e.ConfigValue, applied)
}

// valuesEquivalent compares a stored override with an applied value under the
// key's declared type: "300s" and "5m0s" are the same duration, "TRUE" and
// "true" the same bool. The applied side comes from fmt.Sprint of the Config
// field, so its lexeme rarely matches the operator's spelling byte-for-byte.
func valuesEquivalent(valueType, stored, applied string) bool {
	s, a := strings.TrimSpace(stored), strings.TrimSpace(applied)
	switch valueType {
	case "duration":
		sd, serr := time.ParseDuration(s)
		ad, aerr := time.ParseDuration(a)
		return serr == nil && aerr == nil && sd == ad
	case "bool":
		sb, serr := strconv.ParseBool(s)
		ab, aerr := strconv.ParseBool(a)
		return serr == nil && aerr == nil && sb == ab
	case "int":
		si, serr := strconv.ParseInt(s, 10, 64)
		ai, aerr := strconv.ParseInt(a, 10, 64)
		return serr == nil && aerr == nil && si == ai
	case "float":
		sf, serr := strconv.ParseFloat(s, 64)
		af, aerr := strconv.ParseFloat(a, 64)
		return serr == nil && aerr == nil && sf == af
	default:
		return s == a
	}
}

// readOnlyEntry synthesizes the response row for a read-only registry entry.
// Core rows show the live boot value; peer-service rows carry metadata only,
// because core cannot see another binary's environment.
func (s *Service) readOnlyEntry(reg RegistryEntry) AdminConfigEntry {
	e := AdminConfigEntry{
		ConfigKey:    reg.ConfigKey,
		Source:       SourceEnv,
		Category:     reg.Category,
		Description:  reg.Description,
		Service:      reg.Service,
		RuntimeName:  reg.RuntimeName,
		ValueType:    reg.ValueType,
		Options:      reg.Options,
		DefaultValue: reg.DefaultValue,
	}
	if reg.Service == "core" {
		if cfg := config.GetGlobal(); cfg != nil {
			if field, ok := envField(cfg, reg.ConfigKey); ok && field.IsValid() {
				v := fmt.Sprint(field.Interface())
				if reg.MaskDisplay {
					v = MaskValue(v)
				}
				e.EnvValue = v
				e.AppliedValue = v
				e.ConfigValue = v
			}
		}
	}
	return e
}

// GetEntry returns a single config entry without masking.
func (s *Service) GetEntry(ctx context.Context, key string) (*AdminConfigEntry, error) {
	if _, ok := RegistryMap[key]; !ok {
		return nil, fmt.Errorf("config key is not admin-configurable")
	}
	return s.repo.GetByKey(ctx, key)
}

// GetValue returns the active config value for a key or an empty string when unset.
func (s *Service) GetValue(ctx context.Context, key string) (string, error) {
	entry, err := s.GetEntry(ctx, key)
	if err != nil || entry == nil {
		return "", err
	}
	return strings.TrimSpace(entry.ConfigValue), nil
}

// computeStatus determines the display status of a config entry.
//
// reg decides what an empty value MEANS. For a core key an empty value is a
// gap — core resolved nothing for a setting it owns. For a peer key it is the
// normal resting state: no override stored, the owning binary is running its
// own environment, and core has nothing to report. Calling that "missing"
// would flag every unmodified peer row as a problem.
func computeStatus(e AdminConfigEntry, reg RegistryEntry) ConfigStatus {
	if e.ConfigValue == "" {
		if reg.Service == "core" {
			return StatusMissing
		}
		return StatusSynced
	}
	if e.Source == SourceAdmin {
		return StatusOverridden
	}
	return StatusSynced
}

// UpdateEntry validates and stores an override (source='admin'), rebuilds the
// runtime snapshot, and returns the decorated entry.
func (s *Service) UpdateEntry(ctx context.Context, key, value, updatedBy string) (*AdminConfigEntry, error) {
	reg, ok := RegistryMap[key]
	if !ok || !reg.Editable {
		return nil, fmt.Errorf("config key %q is not in the admin-visible registry", key)
	}

	// Canonicalize once at the write boundary: the stored value, the value
	// validation checks and the value the applier writes are the same string.
	value = strings.TrimSpace(value)
	if err := validateValue(key, value); err != nil {
		return nil, err
	}
	if err := validateEffectiveOverride(config.Pristine(), key, value); err != nil {
		return nil, err
	}
	existing, err := s.repo.GetByKey(ctx, key)
	if err != nil {
		return nil, err
	}

	entry := &AdminConfigEntry{
		ConfigKey:   key,
		ConfigValue: value,
		Source:      SourceAdmin,
		IsSensitive: reg.IsSensitive,
		Category:    reg.Category,
		Description: reg.Description,
		UpdatedBy:   updatedBy,
	}
	if existing != nil {
		entry.EnvValue = existing.EnvValue
		entry.ID = existing.ID
	}

	saved, err := s.repo.Upsert(ctx, entry)
	if err != nil {
		return nil, err
	}
	s.rebuildAfterWrite(ctx, key)
	saved.Status = computeStatus(*saved, reg)
	s.decorate(saved, reg)
	return saved, nil
}

// rebuildAfterWrite refreshes the runtime snapshot after a durable write and
// only logs problems: the write already happened, so failing the response
// would misreport a success as an error. A not-published rebuild (transient
// store failure) is healed by the poller — the write changed the fingerprint,
// and the poller does not advance its fingerprint past a failed rebuild. A
// rejection report concerns some OTHER stored override; this write's value
// was validated before the upsert.
func (s *Service) rebuildAfterWrite(ctx context.Context, key string) {
	if err := s.RebuildSnapshot(ctx); err != nil {
		log.Warn().Err(err).Str("config_key", key).
			Msg("platform settings: snapshot rebuild after durable write")
	}
}

// ResetEntry clears one override back to the environment value, rebuilds the
// snapshot, and returns the decorated entry.
func (s *Service) ResetEntry(ctx context.Context, key string) (*AdminConfigEntry, error) {
	reg, ok := RegistryMap[key]
	if !ok || !reg.Editable {
		return nil, fmt.Errorf("config key %q is not in the admin-visible registry", key)
	}
	// Check existence BEFORE writing: resetting a key with no stored row is
	// an operator-visible precondition failure, not a reason to run a no-op
	// UPDATE plus a pointless snapshot rebuild and then report an internal
	// storage condition.
	existing, err := s.repo.GetByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("config key %q has no stored override row to reset", key)
	}
	if err := s.repo.ResetKeyToEnv(ctx, key); err != nil {
		return nil, err
	}
	s.rebuildAfterWrite(ctx, key)
	entry, err := s.repo.GetByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, fmt.Errorf("config key %q has no stored override row to reset", key)
	}
	entry.Status = computeStatus(*entry, reg)
	s.decorate(entry, reg)
	return entry, nil
}

// ReloadFromEnv resets all entries to source='env' and config_value=env_value,
// then rebuilds the snapshot so hot settings revert online. Restart-class
// settings revert at the next boot. Like every write path, a rebuild problem
// after the durable reset is logged, not returned.
func (s *Service) ReloadFromEnv(ctx context.Context) error {
	if err := s.repo.ResetAllToEnv(ctx); err != nil {
		return err
	}
	s.rebuildAfterWrite(ctx, "all")
	return nil
}

// Fingerprint exposes the repository change fingerprint for the poll loop.
func (s *Service) Fingerprint(ctx context.Context) (string, error) {
	return s.repo.Fingerprint(ctx)
}

// MaskValue returns first 4 chars + "..." + last char for display.
func MaskValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if len(v) <= 5 {
		return "****"
	}
	return v[:4] + "..." + string(v[len(v)-1])
}
