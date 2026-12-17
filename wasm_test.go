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
	for _, sym := range []string{"handle_http", "on_source", "on_mcp_tool", "on_event", "on_action", "on_tick", "on_config_changed", "on_activate", "on_deactivate"} {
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
		Providers struct {
			Ext map[string][]struct {
				ID          string          `json:"id"`
				Description string          `json:"description"`
				Risk        string          `json:"risk"`
				InputSchema json.RawMessage `json:"input_schema"`
			} `json:"ext"`
		} `json:"providers"`
		ConfigSchema struct {
			XActions   []json.RawMessage `json:"x-actions"`
			Properties map[string]struct {
				Type           string   `json:"type"`
				TitleKey       string   `json:"title_key"`
				DescriptionKey string   `json:"description_key"`
				Minimum        *float64 `json:"minimum"`
				Maximum        *float64 `json:"maximum"`
			} `json:"properties"`
		} `json:"config_schema"`
		Frontend struct {
			Entry       string   `json:"entry"`
			Stylesheets []string `json:"stylesheets"`
			RenderMode  string   `json:"render_mode"`
		} `json:"frontend"`
		I18n struct {
			Textdomain string `json:"textdomain"`
			LocalesDir string `json:"locales_dir"`
		} `json:"i18n"`
		UISlots        []any             `json:"ui_slots"`
		CommandActions []any             `json:"command_actions"`
		HomeWidgets    []any             `json:"home_widgets"`
		Hooks          []json.RawMessage `json:"hooks"`
		BackendHooks   []json.RawMessage `json:"backend_hooks"`
		Routes         []json.RawMessage `json:"routes"`
		Scopes         []string          `json:"scopes"`
		DelegatedScop  []string          `json:"delegated_scopes"`
		Events         []string          `json:"events"`
		Ticks          []struct {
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
	if manifest.Version != "4.3.1" {
		t.Errorf("manifest.version = %q, want %q", manifest.Version, "4.3.1")
	}
	if manifest.Compatibility.UIContract == nil || *manifest.Compatibility.UIContract != 2 {
		t.Errorf("compatibility.ui_contract = %v, want 2", manifest.Compatibility.UIContract)
	}
	if manifest.Compatibility.HostABI != "^3.1.0" {
		t.Errorf("compatibility.host_abi = %q, want %q", manifest.Compatibility.HostABI, "^3.1.0")
	}
	if manifest.Compatibility.UrmailVersion != ">=2.12.0 <3.0.0" {
		t.Errorf("compatibility.urmail_version = %q, want %q", manifest.Compatibility.UrmailVersion, ">=2.12.0 <3.0.0")
	}
	if manifest.Compatibility.CoreSDK != "^3.0.0" {
		t.Errorf("compatibility.core_sdk = %q, want %q", manifest.Compatibility.CoreSDK, "^3.0.0")
	}
	if manifest.Compatibility.TestedUpTo != "2.12.0" {
		t.Errorf("compatibility.tested_up_to = %q, want %q", manifest.Compatibility.TestedUpTo, "2.12.0")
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
	if manifest.Icon != "assets/icon.svg" {
		t.Errorf("manifest.icon = %q, want %q", manifest.Icon, "assets/icon.svg")
	}
	if iconRaw, err := os.ReadFile(manifest.Icon); err != nil || !strings.Contains(string(iconRaw), "<svg") {
		t.Errorf("manifest.icon %q must exist and contain an SVG element (err=%v)", manifest.Icon, err)
	}
	wantScopes := []string{"source.mail:read", "source.mail:write", "source.mail:send", "mcp.tool:expose"}
	if manifest.Frontend.Entry != "" || !reflect.DeepEqual(manifest.DelegatedScop, wantScopes) || !reflect.DeepEqual(manifest.Scopes, wantScopes) {
		t.Fatalf("scopes=%v delegated_scopes=%v, want %v", manifest.Scopes, manifest.DelegatedScop, wantScopes)
	}
	if manifest.I18n.Textdomain != "plugin:external-mail" || manifest.I18n.LocalesDir != "i18n" {
		t.Errorf("i18n = %+v, want textdomain=plugin:external-mail locales_dir=i18n", manifest.I18n)
	}
	if manifest.NavPlacement != "" || len(manifest.UISlots) > 0 || len(manifest.CommandActions) > 0 || len(manifest.HomeWidgets) > 0 {
		t.Errorf("deprecated v3 fields must be removed in manifest v5")
	}
	if len(manifest.ConfigSchema.XActions) != 0 {
		t.Errorf("duplicate root config_schema.x-actions must be omitted (section x-actions already declares sync_now)")
	}
	for prop, def := range manifest.ConfigSchema.Properties {
		if def.TitleKey == "" || def.DescriptionKey == "" {
			t.Errorf("config_schema.properties.%s must declare explicit title_key and description_key", prop)
		}
		if def.Type == "integer" && (def.Minimum == nil || def.Maximum == nil) {
			t.Errorf("integer config_schema.properties.%s must declare minimum and maximum bounds", prop)
		}
	}

	mcpTools := manifest.Providers.Ext["mcp.tool@1"]
	wantTools := map[string]string{
		"list_accounts":  "read",
		"list_messages":  "read",
		"read_message":   "read",
		"send_message":   "write",
		"delete_message": "destructive",
	}
	if len(mcpTools) != len(wantTools) {
		t.Fatalf("mcp.tool@1 count = %d, want %d", len(mcpTools), len(wantTools))
	}
	for _, tool := range mcpTools {
		wantRisk, ok := wantTools[tool.ID]
		if !ok {
			t.Errorf("unexpected mcp.tool@1 tool %q", tool.ID)
			continue
		}
		if tool.Risk != wantRisk {
			t.Errorf("mcp tool %q risk = %q, want %q", tool.ID, tool.Risk, wantRisk)
		}
		if strings.TrimSpace(tool.Description) == "" || len(tool.InputSchema) == 0 {
			t.Errorf("mcp tool %q must have non-empty description and input_schema", tool.ID)
		}
	}
}

func TestIsolatedAccountManagementPage(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("ui", "accounts.html"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, feature := range []string{
		"plugin-ui-sdk.js",
		"createPluginUIBridge",
		"oauth.authorize",
		"accounts/test",
		"urmail-ui-ready",
		"onThemeChanged",
		"starttls",
	} {
		if !strings.Contains(text, feature) {
			t.Errorf("missing account feature %s", feature)
		}
	}
	for _, forbidden := range []string{"--um-ground", "--um-ink", "overflow-x: hidden", "overflow-x:hidden"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("ui/accounts.html must not contain %q", forbidden)
		}
	}
}

func TestI18nCatalogsMatch(t *testing.T) {
	loadCatalog := func(path string) map[string]string {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var m map[string]string
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if len(m) == 0 {
			t.Fatalf("%s must not be empty", path)
		}
		for k, v := range m {
			if strings.TrimSpace(v) == "" {
				t.Errorf("%s key %q has empty value", path, k)
			}
		}
		return m
	}

	enMap := loadCatalog(filepath.Join("i18n", "en.json"))
	zhMap := loadCatalog(filepath.Join("i18n", "zh-CN.json"))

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

	// Required plugin metadata keys.
	for _, reqKey := range []string{
		"plugin.external-mail.name",
		"plugin.external-mail.description",
		"plugin.external-mail.readme",
	} {
		if _, ok := enMap[reqKey]; !ok {
			t.Errorf("missing required metadata i18n key %q", reqKey)
		}
	}

	// Every config_schema property title_key / description_key and section title_key must exist.
	manifestRaw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var m struct {
		ConfigSchema struct {
			Sections []struct {
				TitleKey string `json:"title_key"`
			} `json:"x-sections"`
			Properties map[string]struct {
				TitleKey       string `json:"title_key"`
				DescriptionKey string `json:"description_key"`
			} `json:"properties"`
		} `json:"config_schema"`
	}
	if err := json.Unmarshal(manifestRaw, &m); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}
	for _, sec := range m.ConfigSchema.Sections {
		if sec.TitleKey != "" {
			if _, ok := enMap[sec.TitleKey]; !ok {
				t.Errorf("manifest section title_key %q missing in i18n/en.json", sec.TitleKey)
			}
		}
	}
	for prop, def := range m.ConfigSchema.Properties {
		for _, k := range []string{
			def.TitleKey,
			def.DescriptionKey,
			"plugin.external-mail.config." + prop + ".title",
			"plugin.external-mail.config." + prop + ".description",
		} {
			if _, ok := enMap[k]; !ok {
				t.Errorf("config_schema property %q key %q missing in i18n/en.json", prop, k)
			}
		}
	}

	// Every static key referenced in ui/accounts.html must exist in both catalogs.
	uiRaw, err := os.ReadFile(filepath.Join("ui", "accounts.html"))
	if err != nil {
		t.Fatalf("read ui/accounts.html: %v", err)
	}
	uiKeyRE := regexp.MustCompile(`plugin\.external[_-]mail\.[a-z0-9_.]+`)
	for _, key := range uiKeyRE.FindAllString(string(uiRaw), -1) {
		if _, ok := enMap[key]; !ok {
			t.Errorf("ui/accounts.html references i18n key %q missing in i18n/en.json", key)
		}
		if _, ok := zhMap[key]; !ok {
			t.Errorf("ui/accounts.html references i18n key %q missing in i18n/zh-CN.json", key)
		}
	}
}
