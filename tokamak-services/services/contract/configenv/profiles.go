package configenv

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
)

//go:embed environments/*/*.json deployment-only.json
var profiles embed.FS

const SettingsProfile = "TOKAMAK_SETTINGS_PROFILE"

var deploymentOnlyKeys = func() map[string]bool {
	raw, err := profiles.ReadFile("deployment-only.json")
	if err != nil {
		panic("missing deployment-only configuration policy")
	}
	var keys []string
	if err := json.Unmarshal(raw, &keys); err != nil {
		panic("invalid deployment-only configuration policy")
	}
	result := make(map[string]bool, len(keys))
	for _, key := range keys {
		result[key] = true
	}
	return result
}()

func ReadProfile(service, profile string) (map[string]string, error) {
	if profile == "" {
		return map[string]string{}, nil
	}
	if profile != "dev" && profile != "stag" && profile != "prod" {
		return nil, errors.New("settings profile must be dev, stag or prod")
	}
	if service != "auth" && service != "core" && service != "gateway" && service != "billing" {
		return nil, errors.New("unknown configuration service")
	}
	raw, err := profiles.ReadFile("environments/" + profile + "/" + service + ".json")
	if err != nil {
		return nil, errors.New("settings profile is unavailable in this image")
	}
	var values map[string]string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, errors.New("invalid embedded settings profile")
	}
	return values, nil
}

func Prepare(service string, input map[string]string) (map[string]string, string, error) {
	profile := input[SettingsProfile]
	values, err := ReadProfile(service, profile)
	if err != nil {
		return nil, "", err
	}
	if profile != "" {
		band, err := environment(input)
		if err != nil {
			return nil, "", err
		}
		if band != profile {
			return nil, "", errors.New("settings profile conflicts with TOKAMAK_ENVIRONMENT")
		}
	}
	prepared := make(map[string]string, len(input)+len(values))
	for key, value := range input {
		prepared[key] = value
	}
	entries := map[string]Entry{}
	for _, entry := range ReadCatalog().Entries {
		if entry.Service == service {
			entries[entry.Runtime] = entry
		}
	}
	for key, value := range values {
		entry, known := entries[key]
		if !known || entry.Sensitive || key == "TOKAMAK_ENVIRONMENT" || deploymentOnlyKeys[entry.Key] || deploymentOnlyKeys[key] {
			return nil, "", fmt.Errorf("settings profile contains prohibited key %s", key)
		}
		if _, supplied := input[key]; supplied {
			continue
		}
		if _, supplied := input[entry.Key]; supplied {
			continue
		}
		prepared[key] = value
	}
	return prepared, profile, nil
}
