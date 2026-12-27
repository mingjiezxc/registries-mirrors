package config

import (
	"strings"
	"testing"
	"time"
)

func TestCleanupDefaults(t *testing.T) {
	cfg, err := Parse([]byte(minimal()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !cfg.Cleanup.IsEnabled() {
		t.Fatal("cleanup should be enabled by default")
	}
	if got, want := cfg.Cleanup.Interval.Std(), 24*time.Hour; got != want {
		t.Errorf("cleanup.interval = %v, want %v", got, want)
	}
	if got, want := cfg.Cleanup.Local.EffectiveDays(), 180; got != want {
		t.Errorf("cleanup.local.days = %d, want %d", got, want)
	}
	if got, want := cfg.Cleanup.Local.EffectiveKeep(DefaultCleanupKeepLocal), 10; got != want {
		t.Errorf("cleanup.local.keep = %d, want %d", got, want)
	}
	if got, want := cfg.Cleanup.Proxy.EffectiveDays(), 180; got != want {
		t.Errorf("cleanup.proxy.days = %d, want %d", got, want)
	}
	if got, want := cfg.Cleanup.Proxy.EffectiveKeep(DefaultCleanupKeepProxy), 0; got != want {
		t.Errorf("cleanup.proxy.keep = %d, want %d", got, want)
	}
}

func TestCleanupEffectiveIntervalFallback(t *testing.T) {
	var cfg Cleanup
	if got, want := cfg.EffectiveInterval(), DefaultCleanupInterval; got != want {
		t.Errorf("zero Cleanup.EffectiveInterval() = %v, want %v", got, want)
	}
	cfg.Interval = Duration(6 * time.Hour)
	if got, want := cfg.EffectiveInterval(), 6*time.Hour; got != want {
		t.Errorf("configured Cleanup.EffectiveInterval() = %v, want %v", got, want)
	}
}

func TestCleanupOverrides(t *testing.T) {
	body := minimal() + `
cleanup:
  enabled: false
  interval: 6h
  local:
    days: 30
    keep: 0
  proxy:
    days: 90
    keep: 5
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Cleanup.IsEnabled() {
		t.Fatal("cleanup should be disabled")
	}
	if got, want := cfg.Cleanup.Interval.Std(), 6*time.Hour; got != want {
		t.Errorf("cleanup.interval = %v, want %v", got, want)
	}
	if got, want := cfg.Cleanup.Local.EffectiveDays(), 30; got != want {
		t.Errorf("cleanup.local.days = %d, want %d", got, want)
	}
	if got := cfg.Cleanup.Local.EffectiveKeep(DefaultCleanupKeepLocal); got != 0 {
		t.Errorf("cleanup.local.keep = %d, want explicit 0", got)
	}
	if got, want := cfg.Cleanup.Proxy.EffectiveDays(), 90; got != want {
		t.Errorf("cleanup.proxy.days = %d, want %d", got, want)
	}
	if got := cfg.Cleanup.Proxy.EffectiveKeep(DefaultCleanupKeepProxy); got != 5 {
		t.Errorf("cleanup.proxy.keep = %d, want 5", got)
	}
}

func TestCleanupValidation(t *testing.T) {
	tests := []struct {
		name    string
		cleanup string
		wantErr string
	}{
		{
			name: "explicit zero days is rejected",
			cleanup: `
cleanup:
  local:
    days: 0
`,
			wantErr: "cleanup.local.days",
		},
		{
			name: "negative days is rejected",
			cleanup: `
cleanup:
  proxy:
    days: -1
`,
			wantErr: "cleanup.proxy.days",
		},
		{
			name: "days over maximum is rejected",
			cleanup: `
cleanup:
  local:
    days: 36501
`,
			wantErr: "cleanup.local.days",
		},
		{
			name: "negative keep is rejected",
			cleanup: `
cleanup:
  local:
    keep: -1
`,
			wantErr: "cleanup.local.keep",
		},
		{
			name: "keep over maximum is rejected",
			cleanup: `
cleanup:
  proxy:
    keep: 100001
`,
			wantErr: "cleanup.proxy.keep",
		},
		{
			name: "non-positive interval is rejected",
			cleanup: `
cleanup:
  interval: -1h
`,
			wantErr: "cleanup.interval",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(minimal() + tc.cleanup))
			if err == nil {
				t.Fatal("Parse succeeded, want validation error")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Parse error = %q, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestCleanupRejectsUnknownKeys(t *testing.T) {
	_, err := Parse([]byte(minimal() + `
cleanup:
  retention: 180d
`))
	if err == nil {
		t.Fatal("Parse succeeded, want unknown key error")
	}
	if !strings.Contains(err.Error(), "retention") {
		t.Fatalf("Parse error = %q, want unknown key named", err)
	}
}
