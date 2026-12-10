package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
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

func TestFrontendPackageVersionMatchesManifest(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("frontend", "package.json"))
	if err != nil {
		t.Fatalf("read frontend/package.json: %v", err)
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		t.Fatalf("unmarshal frontend/package.json: %v", err)
	}
	if want := manifestVersion(t); pkg.Version != want {
		t.Fatalf("frontend/package.json version = %q, want manifest version %q", pkg.Version, want)
	}
}


// loadCoreDefinedUMVars reads the stable --um-* / --brand-* names from the
// core UI contract. Paths tried, in order: UI_CONTRACT_JSON env, then the
// usual sibling checkout ../../urmail/sdk/ui-contract.json. Missing file
// skips the dependent assertions so a standalone plugin CI without the core
// tree can still run the rest of the suite.
func loadCoreDefinedUMVars(t *testing.T) map[string]bool {
	t.Helper()
	candidates := []string{}
	if env := strings.TrimSpace(os.Getenv("UI_CONTRACT_JSON")); env != "" {
		candidates = append(candidates, env)
	}
	candidates = append(candidates,
		filepath.Join("..", "urmail", "sdk", "ui-contract.json"),
		filepath.Join("..", "..", "urmail", "sdk", "ui-contract.json"),
	)
	var raw []byte
	var err error
	var used string
	for _, c := range candidates {
		raw, err = os.ReadFile(c)
		if err == nil {
			used = c
			break
		}
	}
	if err != nil || len(raw) == 0 {
		t.Skipf("ui-contract.json not found (set UI_CONTRACT_JSON or check out urmail next to this plugin); last err: %v", err)
	}
	var contract struct {
		CSSVariables []struct {
			Name       string `json:"name"`
			Stability  string `json:"stability"`
		} `json:"cssVariables"`
	}
	if err := json.Unmarshal(raw, &contract); err != nil {
		t.Fatalf("parse %s: %v", used, err)
	}
	out := make(map[string]bool, len(contract.CSSVariables))
	for _, v := range contract.CSSVariables {
		if v.Stability == "stable" && (strings.HasPrefix(v.Name, "--um-") || strings.HasPrefix(v.Name, "--brand-")) {
			out[v.Name] = true
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s listed no stable CSS variables", used)
	}
	return out
}

// TestFrontendSourceHonoursUIContract is the lightweight UI unit test for the
// ESM frontend: the repo has no JS test runner, so the contract rules are
// enforced statically on the TypeScript sources and the esbuild bridge.
func TestFrontendSourceHonoursUIContract(t *testing.T) {
	coreDefinedUMVars := loadCoreDefinedUMVars(t)
	umVar := regexp.MustCompile(`--(?:um|brand)-[a-z0-9-]+`)
	forbidden := []string{
		"localStorage", "sessionStorage", "document.cookie",
		"defaultHookRegistry", "removeAllByNamespace", "LOCALE_STORAGE_KEY",
		"__URMAIL_", // only the runtime bridge in build-esm.mjs may touch __URMAIL_RUNTIME__
	}
	var files []string
	err := filepath.WalkDir(filepath.Join("frontend", "src"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && (strings.HasSuffix(path, ".ts") || strings.HasSuffix(path, ".tsx")) {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk frontend/src: %v", err)
	}
	files = append(files, filepath.Join("frontend", "build-esm.mjs"))
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		src := string(raw)
		for _, bad := range forbidden {
			if strings.Contains(src, bad) && !(strings.HasSuffix(file, "build-esm.mjs") && bad == "__URMAIL_") {
				t.Errorf("%s uses forbidden core-private API %q", file, bad)
			}
		}
		for _, v := range umVar.FindAllString(src, -1) {
			if strings.HasPrefix(v, "--um-ext-") {
				continue // extension-owned namespace
			}
			if !coreDefinedUMVars[v] {
				t.Errorf("%s references CSS variable %q that is not a stable UI-contract entry", file, v)
			}
		}
		if strings.Contains(src, "data-um-") {
			t.Errorf("%s must not emit core-owned data-um-* attributes", file)
		}
	}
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

func TestPackageLockVersionMatchesManifest(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("frontend", "package-lock.json"))
	if err != nil {
		t.Fatalf("read package-lock.json: %v", err)
	}
	var lock struct {
		Version  string `json:"version"`
		Packages map[string]struct {
			Version string `json:"version"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(raw, &lock); err != nil {
		t.Fatalf("unmarshal package-lock.json: %v", err)
	}
	want := manifestVersion(t)
	if lock.Version != want || lock.Packages[""].Version != want {
		t.Fatalf("package-lock.json version = %q/%q, want %q", lock.Version, lock.Packages[""].Version, want)
	}
}

func TestLegacyStaticUIRemoved(t *testing.T) {
	if _, err := os.Stat(filepath.Join("ui", "index.html")); err == nil {
		t.Fatal("ui/index.html is an unpackaged legacy page and must not be shipped")
	}
}
