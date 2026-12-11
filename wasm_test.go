package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestWASMBuild(t *testing.T) {
	outPath := filepath.Join(t.TempDir(), "plugin.wasm")
	cmd := exec.Command("go", "build", "-buildmode=c-shared", "-o", outPath, ".")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wasm build failed: %v\n%s", err, string(out))
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read wasm output: %v", err)
	}
	if len(raw) < 8 || !bytes.Equal(raw[:4], []byte("\x00asm")) {
		t.Fatalf("invalid wasm binary header: got %x", raw[:min(len(raw), 8)])
	}
	exports, err := parseWASMExports(raw)
	if err != nil {
		t.Fatalf("parse wasm exports: %v", err)
	}
	for _, sym := range []string{"handle_http", "on_source", "on_event", "on_action", "on_tick", "on_config_changed", "on_activate", "on_deactivate"} {
		if !exports[sym] {
			t.Errorf("compiled wasm missing required export %q", sym)
		}
	}
}

func parseWASMExports(raw []byte) (map[string]bool, error) {
	if len(raw) < 8 || !bytes.Equal(raw[:4], []byte("\x00asm")) {
		return nil, os.ErrInvalid
	}
	readULEB := func(pos int) (uint32, int, bool) {
		var val uint32
		var shift uint
		for pos < len(raw) && shift < 35 {
			b := raw[pos]
			pos++
			val |= uint32(b&0x7f) << shift
			if b&0x80 == 0 {
				return val, pos, true
			}
			shift += 7
		}
		return 0, pos, false
	}
	exports := make(map[string]bool)
	pos := 8
	for pos < len(raw) {
		secID := raw[pos]
		pos++
		secLen, nextPos, ok := readULEB(pos)
		if !ok {
			return nil, os.ErrInvalid
		}
		pos = nextPos
		end := pos + int(secLen)
		if end > len(raw) {
			return nil, os.ErrInvalid
		}
		if secID == 7 {
			count, p, ok := readULEB(pos)
			if !ok {
				return nil, os.ErrInvalid
			}
			for i := uint32(0); i < count; i++ {
				nameLen, np, ok := readULEB(p)
				if !ok || np+int(nameLen) > end {
					return nil, os.ErrInvalid
				}
				name := string(raw[np : np+int(nameLen)])
				p = np + int(nameLen)
				if p >= end {
					return nil, os.ErrInvalid
				}
				p++ // export kind byte
				_, idxNext, ok := readULEB(p)
				if !ok {
					return nil, os.ErrInvalid
				}
				p = idxNext
				exports[name] = true
			}
			return exports, nil
		}
		pos = end
	}
	return exports, nil
}

var semverRE = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

func TestManifestValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}

	var manifest struct {
		SchemaVersion int    `json:"schema_version"`
		ID            string `json:"id"`
		Version       string `json:"version"`
		Icon          string `json:"icon"`
		Kind          string `json:"kind"`
		Publisher     string `json:"publisher"`
		NavPlacement  string `json:"nav_placement"`
		Compatibility struct {
			HostABI       string `json:"host_abi"`
			HostAPI       string `json:"host_api"`
			CoreSDK       string `json:"core_sdk"`
			UrmailVersion string `json:"urmail_version"`
			TestedUpTo    string `json:"tested_up_to"`
			UIContract    *int   `json:"ui_contract"`
		} `json:"compatibility"`
		Frontend struct {
			Entry       string   `json:"entry"`
			Stylesheets []string `json:"stylesheets"`
			RenderMode  string   `json:"render_mode"`
		} `json:"frontend"`
		I18n struct {
			Textdomain string `json:"textdomain"`
			LocalesDir string `json:"locales_dir"`
		} `json:"i18n"`
		UISlots        []any `json:"ui_slots"`
		CommandActions []any `json:"command_actions"`
		HomeWidgets    []any `json:"home_widgets"`
		// Declarations that must stay empty: external-mail has no hooks,
		// routes, scopes or events, so nothing may be declared for them.
		Hooks         []json.RawMessage `json:"hooks"`
		BackendHooks  []json.RawMessage `json:"backend_hooks"`
		Routes        []json.RawMessage `json:"routes"`
		Scopes        []string          `json:"scopes"`
		DelegatedScop []string          `json:"delegated_scopes"`
		Events        []string          `json:"events"`
		Ticks         []struct {
			Name     string `json:"name"`
			Interval string `json:"interval"`
		} `json:"ticks"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}

	if manifest.SchemaVersion != 5 {
		t.Errorf("manifest.schema_version = %d, want 5", manifest.SchemaVersion)
	}
	if manifest.ID != "external-mail" {
		t.Errorf("manifest.id = %q, want %q", manifest.ID, "external-mail")
	}
	if !semverRE.MatchString(manifest.Version) {
		t.Errorf("manifest.version = %q, want MAJOR.MINOR.PATCH", manifest.Version)
	}
	if manifest.Compatibility.UIContract == nil || *manifest.Compatibility.UIContract != 2 {
		t.Errorf("compatibility.ui_contract = %v, want 2", manifest.Compatibility.UIContract)
	}
	if len(manifest.Hooks)+len(manifest.BackendHooks)+len(manifest.Routes)+len(manifest.Events) != 0 {
		t.Errorf("external-mail declares no hooks/routes/events; declarations must match behaviour")
	}
	if len(manifest.Ticks) != 1 || manifest.Ticks[0].Name != "sync_external_mail" || manifest.Ticks[0].Interval != "5m" {
		t.Errorf("unexpected ticks: %+v", manifest.Ticks)
	}
	if len(manifest.Frontend.Stylesheets) != 0 {
		t.Errorf("frontend.stylesheets must be omitted: %+v", manifest.Frontend.Stylesheets)
	}
	if manifest.Kind != "plugin" {
		t.Errorf("manifest.kind = %q, want %q", manifest.Kind, "plugin")
	}
	if manifest.Publisher != "urmail-official" {
		t.Errorf("manifest.publisher = %q, want %q", manifest.Publisher, "urmail-official")
	}
	if manifest.Compatibility.CoreSDK != "^3.0.0" {
		t.Errorf("compatibility.core_sdk = %q, want %q", manifest.Compatibility.CoreSDK, "^3.0.0")
	}
	if manifest.Compatibility.TestedUpTo != "2.4.0" {
		t.Errorf("compatibility.tested_up_to = %q, want %q", manifest.Compatibility.TestedUpTo, "2.4.0")
	}
	if manifest.Icon != "assets/icon.svg" {
		t.Errorf("manifest.icon = %q, want %q", manifest.Icon, "assets/icon.svg")
	}
	if iconRaw, err := os.ReadFile(manifest.Icon); err != nil || !strings.Contains(string(iconRaw), "<svg") {
		t.Errorf("manifest.icon %q must exist and contain an SVG element (err=%v)", manifest.Icon, err)
	}
	if manifest.Frontend.Entry != "" || !reflect.DeepEqual(manifest.DelegatedScop, []string{"source.mail:read", "source.mail:write", "source.mail:send"}) || !reflect.DeepEqual(manifest.Scopes, manifest.DelegatedScop) {
		t.Fatal("source access scopes and isolated navigation must match the v5 contract")
	}
	if manifest.I18n.Textdomain != "plugin:external-mail" || manifest.I18n.LocalesDir != "i18n" {
		t.Errorf("i18n = %+v, want textdomain=plugin:external-mail locales_dir=i18n", manifest.I18n)
	}
	if manifest.NavPlacement != "" || len(manifest.UISlots) > 0 || len(manifest.CommandActions) > 0 || len(manifest.HomeWidgets) > 0 {
		t.Errorf("deprecated v3 fields must be removed in manifest v4")
	}
}

func TestIsolatedAccountManagementPage(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("ui", "accounts.html"))
	if err != nil {
		t.Fatal(err)
	}
	for _, feature := range []string{"plugin-ui-sdk.js", "createPluginUIBridge", "oauth.authorize", "accounts/test"} {
		if !strings.Contains(string(raw), feature) {
			t.Errorf("missing account feature %s", feature)
		}
	}
}

func TestI18nCatalogsMatch(t *testing.T) {
	enRaw, err := os.ReadFile(filepath.Join("i18n", "en.json"))
	if err != nil {
		t.Fatalf("read i18n/en.json: %v", err)
	}
	var enMap map[string]string
	if err := json.Unmarshal(enRaw, &enMap); err != nil {
		t.Fatalf("parse i18n/en.json: %v", err)
	}
	if len(enMap) == 0 {
		t.Fatal("i18n/en.json must not be empty")
	}

	zhPath := filepath.Join("i18n", "zh-CN.json")
	zhRaw, err := os.ReadFile(zhPath)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		t.Fatalf("read i18n/zh-CN.json: %v", err)
	}
	var zhMap map[string]string
	if err := json.Unmarshal(zhRaw, &zhMap); err != nil {
		t.Fatalf("parse i18n/zh-CN.json: %v", err)
	}

	enKeys := make(map[string]struct{}, len(enMap))
	for k := range enMap {
		enKeys[k] = struct{}{}
	}
	zhKeys := make(map[string]struct{}, len(zhMap))
	for k := range zhMap {
		zhKeys[k] = struct{}{}
	}
	if !reflect.DeepEqual(enKeys, zhKeys) {
		for k := range enKeys {
			if _, ok := zhKeys[k]; !ok {
				t.Errorf("key %q present in en.json but missing in zh-CN.json", k)
			}
		}
		for k := range zhKeys {
			if _, ok := enKeys[k]; !ok {
				t.Errorf("key %q present in zh-CN.json but missing in en.json", k)
			}
		}
	}
}
