package adminconfig

import (
	"sort"

	"tokamak/contract/configenv"
)

type keyClass string

const (
	classExcluded keyClass = "excluded" // sensitive/forbidden/retired: never returned
	classHidden   keyClass = "hidden"   // security/financial policy: never returned
	classReadOnly keyClass = "readonly" // visible metadata, never writable
	classEditable keyClass = "editable" // writable; hot or restart per hotKeys
)

// classifyCore places one core catalog key into a class. Exact names beat
// prefixes so a name listed as read-only (TOKAMAK_BILLING_URL) escapes a
// hidden prefix (TOKAMAK_BILLING_), and an editable exception
// (MEDIA_S3_URL_ENABLED) escapes a read-only prefix (MEDIA_S3_).
//
// The fall-through default is editable ON PURPOSE, and it is not the safety
// mechanism: TestCoreCatalogClassificationIsPinned pins the class of every
// exposable core catalog key, so a newly added key FAILS CI until an engineer
// classifies it there — "editable by accident" cannot reach a release. The
// permissive default merely decides what the reviewer of that failing test
// sees as the rules' proposal.
func classifyCore(key string) keyClass {
	if editableExceptions[key] {
		return classEditable
	}
	if hiddenNames[key] {
		return classHidden
	}
	if readonlyNames[key] {
		return classReadOnly
	}
	if hasAnyPrefix(key, hiddenPrefixes) {
		return classHidden
	}
	if hasAnyPrefix(key, readonlyPrefixes) {
		return classReadOnly
	}
	return classEditable
}

// buildRegistry projects the embedded configenv catalog through the overlay
// into the editable Registry and the visible read-only list. It runs once at
// init; the catalog is embedded in the binary, so this cannot fail at runtime
// on deployed configuration.
func buildRegistry() (editable, readOnly []RegistryEntry) {
	cat := configenv.ReadCatalog()

	forbidden := make(map[string]map[string]bool, len(cat.Forbidden))
	for svc, keys := range cat.Forbidden {
		m := make(map[string]bool, len(keys))
		for _, k := range keys {
			m[k] = true
		}
		forbidden[svc] = m
	}
	retired := make(map[string]bool, len(RetiredKeys))
	for _, k := range RetiredKeys {
		retired[k] = true
	}

	for _, e := range cat.Entries {
		if e.Sensitive || forbidden[e.Service][e.Key] {
			continue
		}
		if e.Service == "core" && retired[e.Key] {
			continue
		}

		def := ""
		if e.Default != nil {
			def = *e.Default
		}
		entry := RegistryEntry{
			ConfigKey:    e.Key,
			RuntimeName:  e.Runtime,
			Service:      e.Service,
			Category:     deriveCategory(e.Key),
			ValueType:    e.Type,
			DefaultValue: def,
		}
		if ov, ok := overlay[e.Key]; ok && e.Service == "core" {
			if ov.Category != "" {
				entry.Category = ov.Category
			}
			entry.Description = ov.Description
			entry.Options = ov.Options
			entry.Validate = ov.Validate
		}

		if e.Service != "core" {
			// Core cannot see another binary's environment, so a peer key is
			// keyed by the unique runtime name and is metadata only — unless
			// peerEditable claims it, in which case core stores the override
			// and the owning service polls it over the internal runtime-config
			// endpoint (rule 5's exception; see registry_peer.go).
			entry.ConfigKey = e.Runtime
			pe, editablePeer := peerEditable[e.Runtime]
			if !editablePeer {
				readOnly = append(readOnly, entry)
				continue
			}
			if pe.Category != "" {
				entry.Category = pe.Category
			}
			entry.Description = pe.Description
			entry.Options = pe.Options
			entry.Validate = pe.Validate
			entry.Editable = true
			entry.Reload = pe.Reload
			editable = append(editable, entry)
			continue
		}

		switch classifyCore(e.Key) {
		case classHidden:
			continue
		case classReadOnly:
			entry.MaskDisplay = maskedDisplay[e.Key]
			readOnly = append(readOnly, entry)
		case classEditable:
			entry.Editable = true
			entry.Reload = ReloadRestart
			if hotKeys[e.Key] {
				entry.Reload = ReloadHot
			}
			editable = append(editable, entry)
		default:
			// values not listed above need no handling here
		}
	}

	byKey := func(list []RegistryEntry) func(i, j int) bool {
		return func(i, j int) bool {
			a, b := list[i], list[j]
			if a.Service != b.Service {
				// core first, then peers alphabetically
				if a.Service == "core" {
					return true
				}
				if b.Service == "core" {
					return false
				}
				return a.Service < b.Service
			}
			if a.Category != b.Category {
				return a.Category < b.Category
			}
			return a.ConfigKey < b.ConfigKey
		}
	}
	sort.Slice(editable, byKey(editable))
	sort.Slice(readOnly, byKey(readOnly))
	return editable, readOnly
}
