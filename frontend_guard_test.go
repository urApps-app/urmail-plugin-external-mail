package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// manifestVersion reads the single source of truth for the plugin version.
func manifestVersion(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var m struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	return m.Version
}

func TestReadmeMentionsManifestVersion(t *testing.T) {
	raw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	if want := manifestVersion(t); !strings.Contains(string(raw), "**"+want+"**") {
		t.Fatalf("README.md must mention the current manifest version %q", want)
	}
}

// TestEveryWASMExportRecovers makes sure no //go:wasmexport entry can let a
// panic escape into the host.
func TestEveryWASMExportRecovers(t *testing.T) {
	raw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	parts := strings.Split(string(raw), "//go:wasmexport ")
	if len(parts) < 8 {
		t.Fatalf("expected at least 7 wasm exports, found %d", len(parts)-1)
	}
	for _, part := range parts[1:] {
		name, rest, _ := strings.Cut(part, "\n")
		body := rest
		if i := strings.Index(rest, "\n}\n"); i >= 0 {
			body = rest[:i]
		}
		if !strings.Contains(body, "defer func()") || !strings.Contains(body, "recover()") {
			t.Errorf("wasm export %q must recover from panics", strings.TrimSpace(name))
		}
	}
}
