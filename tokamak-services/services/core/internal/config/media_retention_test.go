package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestMediaRetentionConfig(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{name: "default", want: 30},
		{name: "one day", value: "1", want: 1},
		{name: "explicit default", value: "30", want: 30},
		{name: "maximum duration", value: "106751", want: 106751},
		{name: "zero", value: "0", wantErr: true},
		{name: "negative", value: "-1", wantErr: true},
		{name: "duration overflow", value: "106752", wantErr: true},
		{name: "large duration overflow", value: "2147483647", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MEDIA_RETENTION_DAYS", tc.value)
			if tc.value == "" {
				if err := os.Unsetenv("MEDIA_RETENTION_DAYS"); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := loadWithBilling(t, nil)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "MEDIA_RETENTION_DAYS must be between 1 and 106751") || cfg != nil {
					t.Fatalf("invalid retention returned config=%v, error=%v", cfg != nil, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.MediaRetentionDays != tc.want {
				t.Fatalf("retention = %d, want %d", cfg.MediaRetentionDays, tc.want)
			}
			if duration := time.Duration(cfg.MediaRetentionDays) * 24 * time.Hour; duration <= 0 || duration/(24*time.Hour) != time.Duration(tc.want) {
				t.Fatalf("retention does not round-trip as a positive duration: %v", duration)
			}
		})
	}
}
