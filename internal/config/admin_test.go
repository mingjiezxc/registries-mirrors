package config

import (
	"strings"
	"testing"
)

func TestAdminDefaults(t *testing.T) {
	cfg, err := Parse([]byte(minimal()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !cfg.Admin.IsEnabled() {
		t.Fatal("admin should be enabled by default")
	}
	if got, want := cfg.Admin.Listen, DefaultAdminListen; got != want {
		t.Errorf("admin.listen = %q, want %q", got, want)
	}
}

func TestAdminDisabled(t *testing.T) {
	body := minimal() + `
admin:
  enabled: false
  listen: "0.0.0.0:9101"
`
	cfg, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Admin.IsEnabled() {
		t.Fatal("admin should be disabled")
	}
	// A disabled listener is not validated: this must not fail with the
	// non-loopback-without-credentials error.
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestAdminValidation(t *testing.T) {
	tests := []struct {
		name    string
		admin   Admin
		wantErr string
	}{
		{
			name:  "loopback without credentials is allowed",
			admin: Admin{Listen: "127.0.0.1:9101"},
		},
		{
			name:  "localhost loopback without credentials is allowed",
			admin: Admin{Listen: "localhost:9101"},
		},
		{
			name:    "non-loopback without credentials is rejected",
			admin:   Admin{Listen: "0.0.0.0:9101"},
			wantErr: "requires admin.username and admin.password",
		},
		{
			name:    "empty host is non-loopback",
			admin:   Admin{Listen: ":9101"},
			wantErr: "requires admin.username and admin.password",
		},
		{
			name:  "non-loopback with credentials is allowed",
			admin: Admin{Listen: "0.0.0.0:9101", Username: "admin", Password: "secret"},
		},
		{
			name:    "username without password",
			admin:   Admin{Listen: "127.0.0.1:9101", Username: "admin"},
			wantErr: "must be set together",
		},
		{
			name:    "password without username",
			admin:   Admin{Listen: "127.0.0.1:9101", Password: "secret"},
			wantErr: "must be set together",
		},
		{
			name:    "invalid listener",
			admin:   Admin{Listen: "nope"},
			wantErr: "admin.listen",
		},
		{
			name:    "clashes with registry",
			admin:   Admin{Listen: "0.0.0.0:5000", Username: "admin", Password: "secret"},
			wantErr: "must differ from server.listen",
		},
		{
			name:    "clashes with metrics",
			admin:   Admin{Listen: "0.0.0.0:9100", Username: "admin", Password: "secret"},
			wantErr: "must differ from observability.metrics.listen",
		},
		{
			name:    "clashes with metrics via loopback and wildcard",
			admin:   Admin{Listen: "127.0.0.1:9100", Username: "admin", Password: "secret"},
			wantErr: "must differ from observability.metrics.listen",
		},
		{
			name:    "clashes with registry via localhost",
			admin:   Admin{Listen: "localhost:5000", Username: "admin", Password: "secret"},
			wantErr: "must differ from server.listen",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(minimal()))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			cfg.Admin = tc.admin
			err = cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}
