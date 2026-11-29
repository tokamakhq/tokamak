package adminconfig

import (
	"context"
	"time"
)

// ConfigSource indicates where the active value comes from.
type ConfigSource string

const (
	SourceEnv   ConfigSource = "env"
	SourceAdmin ConfigSource = "admin"
)

// ConfigStatus describes the health of a config entry for admin display.
type ConfigStatus string

const (
	StatusSynced     ConfigStatus = "synced"     // source=env, has value
	StatusMissing    ConfigStatus = "missing"    // active value is empty
	StatusOverridden ConfigStatus = "overridden" // source=admin, differs from env
)

// ReloadClass says how an admin override reaches the running process.
type ReloadClass string

const (
	// ReloadHot settings are applied online through the config.Runtime()
	// snapshot: every consumer reads the snapshot per use.
	ReloadHot ReloadClass = "hot"
	// ReloadRestart settings are stored and applied by ApplyOverrides at the
	// next core boot; consumers copy them at construction time.
	ReloadRestart ReloadClass = "restart"
)

// AdminConfigEntry is the domain model for a single admin-visible config
// field. Only the fields present in the admin_config table are persisted;
// Service through PendingRestart are computed per response from the registry
// and the live configuration.
type AdminConfigEntry struct {
	ID          uint         `json:"id"`
	ConfigKey   string       `json:"config_key"`
	ConfigValue string       `json:"config_value"`
	EnvValue    string       `json:"env_value"`
	Source      ConfigSource `json:"source"`
	IsSensitive bool         `json:"is_sensitive"`
	Category    string       `json:"category"`
	Description string       `json:"description"`
	UpdatedBy   string       `json:"updated_by,omitempty"`
	CreatedAt   time.Time    `json:"created_at"`
	UpdatedAt   time.Time    `json:"updated_at"`
	Status      ConfigStatus `json:"status,omitempty"`

	// Computed, never persisted.
	Service        string      `json:"service"`
	RuntimeName    string      `json:"runtime_name"`
	ValueType      string      `json:"value_type"`
	Options        []string    `json:"options,omitempty"`
	DefaultValue   string      `json:"default_value"`
	AppliedValue   string      `json:"applied_value"`
	Reload         ReloadClass `json:"reload_class,omitempty"`
	Editable       bool        `json:"editable"`
	PendingRestart bool        `json:"pending_restart"`
}

// RegistryEntry describes a single admin-visible config field, projected from
// the embedded configenv catalog through the hand-maintained overlay
// (registry_overlay.go). Editable entries are persisted as admin_config rows;
// read-only entries are served from memory.
type RegistryEntry struct {
	ConfigKey    string // legacy reader key for core rows; runtime name for peer services
	RuntimeName  string
	Service      string
	Category     string
	Description  string
	IsSensitive  bool // always false: sensitive keys never enter the registry
	ValueType    string
	DefaultValue string
	Options      []string
	Reload       ReloadClass
	Editable     bool
	MaskDisplay  bool               // display-mask values that may embed credentials
	Validate     func(string) error // optional extra validator from the overlay
}

// Registry is the editable subset: non-sensitive core settings that admin
// overrides may change. Built from the configenv catalog at init.
var Registry []RegistryEntry

// ReadOnlyRegistry is the visible-but-immutable remainder: boot-structural
// core settings plus every peer service's non-sensitive catalog entries.
var ReadOnlyRegistry []RegistryEntry

// RegistryMap provides O(1) lookup of EDITABLE entries by config key.
var RegistryMap map[string]RegistryEntry

// PeerServices names every non-core service that owns at least one editable
// entry. The internal runtime-config endpoint answers only for these, so an
// unknown or not-yet-onboarded service gets a 404 instead of an empty
// settings map that a poller would apply as "all overrides cleared".
var PeerServices map[string]bool

func init() {
	Registry, ReadOnlyRegistry = buildRegistry()
	RegistryMap = make(map[string]RegistryEntry, len(Registry))
	PeerServices = make(map[string]bool, 2)
	for _, e := range Registry {
		RegistryMap[e.ConfigKey] = e
		if e.Service != "core" {
			PeerServices[e.Service] = true
		}
	}
}

// Repository defines persistence operations for admin config entries.
type Repository interface {
	List(ctx context.Context) ([]AdminConfigEntry, error)
	GetByKey(ctx context.Context, key string) (*AdminConfigEntry, error)
	Upsert(ctx context.Context, entry *AdminConfigEntry) (*AdminConfigEntry, error)
	BulkUpsertEnvValues(ctx context.Context, entries []AdminConfigEntry) error
	ResetAllToEnv(ctx context.Context) error
	ResetKeyToEnv(ctx context.Context, key string) error
	RetireKeys(ctx context.Context, keys []string) error
	// Fingerprint changes whenever any row changes; replicas poll it to
	// discover writes made elsewhere.
	Fingerprint(ctx context.Context) (string, error)
}
