package requests

import (
	"bytes"
	"encoding/json"
	"strings"
)

// FlexibleStringSlice accepts either a JSON array or a comma-separated string.
type FlexibleStringSlice []string

func (f *FlexibleStringSlice) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = nil
		return nil
	}

	if len(trimmed) > 0 && trimmed[0] == '[' {
		var values []string
		if err := json.Unmarshal(trimmed, &values); err != nil {
			return err
		}
		*f = splitFlexibleStrings(values)
		return nil
	}

	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return err
	}
	*f = splitFlexibleStrings([]string{value})
	return nil
}

func (f FlexibleStringSlice) Values() []string {
	if len(f) == 0 {
		return nil
	}
	values := make([]string, 0, len(f))
	for _, value := range f {
		if clean := strings.TrimSpace(value); clean != "" {
			values = append(values, clean)
		}
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

func splitFlexibleStrings(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if clean := strings.TrimSpace(part); clean != "" {
				result = append(result, clean)
			}
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}
