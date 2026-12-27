package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigValidatePrintsCleanupPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rms.yaml")
	body := `
server:
  listen: "127.0.0.1:5000"
auth:
  type: none
namespaces:
  local: [me]
  proxy:
    docker.io:
      upstreams: ["https://registry-1.docker.io"]
cleanup:
  interval: 6h
  local:
    days: 30
    keep: 10
  proxy:
    days: 90
    keep: 0
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if err := run([]string{"config", "validate", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("config validate: %v (stderr=%s)", err, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"cleanup: enabled every 6h0m0s",
		"local 30 days (keep 10)",
		"proxy 90 days (keep 0)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("config validate output missing %q:\n%s", want, out)
		}
	}
}

func TestConfigValidatePrintsDisabledCleanup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rms.yaml")
	body := `
server:
  listen: "127.0.0.1:5000"
auth:
  type: none
namespaces:
  local: [me]
  proxy:
    docker.io:
      upstreams: ["https://registry-1.docker.io"]
cleanup:
  enabled: false
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if err := run([]string{"config", "validate", "--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("config validate: %v", err)
	}
	if !strings.Contains(stdout.String(), "cleanup: disabled") {
		t.Errorf("config validate output missing disabled cleanup:\n%s", stdout.String())
	}
}
