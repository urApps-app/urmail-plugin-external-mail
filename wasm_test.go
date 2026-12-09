package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
}

func TestManifestValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}

	var manifest struct {
		ID           string `json:"id"`
		Version      string `json:"version"`
		Kind         string `json:"kind"`
		Publisher    string `json:"publisher"`
		NavPlacement string `json:"nav_placement"`
		HomeWidgets  []struct {
			ID             string         `json:"id"`
			DefaultEnabled bool           `json:"default_enabled"`
			ConfigSchema   map[string]any `json:"config_schema"`
		} `json:"home_widgets"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}

	if manifest.ID != "external-mail" {
		t.Errorf("manifest.id = %q, want %q", manifest.ID, "external-mail")
	}
	if manifest.Version != "2.2.0" {
		t.Errorf("manifest.version = %q, want %q", manifest.Version, "2.2.0")
	}
	if manifest.Kind != "plugin" {
		t.Errorf("manifest.kind = %q, want %q", manifest.Kind, "plugin")
	}
	if manifest.Publisher != "urmail-official" {
		t.Errorf("manifest.publisher = %q, want %q", manifest.Publisher, "urmail-official")
	}
	if manifest.NavPlacement != "settings_only" {
		t.Errorf("manifest.nav_placement = %q, want %q", manifest.NavPlacement, "settings_only")
	}
	if len(manifest.HomeWidgets) == 0 {
		t.Fatal("manifest.home_widgets must not be empty")
	}
	hw := manifest.HomeWidgets[0]
	if hw.ID != "external_mail_status" {
		t.Errorf("home_widgets[0].id = %q, want %q", hw.ID, "external_mail_status")
	}
	if !hw.DefaultEnabled {
		t.Error("home_widgets[0].default_enabled must be true")
	}
	props, _ := hw.ConfigSchema["properties"].(map[string]any)
	if _, ok := props["max_accounts"]; !ok {
		t.Error("home_widgets[0].config_schema.properties missing max_accounts")
	}
	if _, ok := props["show_sync_button"]; !ok {
		t.Error("home_widgets[0].config_schema.properties missing show_sync_button")
	}
}

func TestUIUsesCoreHostedSDK(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("ui", "index.html"))
	if err != nil {
		t.Fatalf("read ui/index.html: %v", err)
	}
	html := string(raw)
	if !strings.Contains(html, "/_plugin-sdk/plugin-ui-sdk.js") {
		t.Error("ui/index.html must reference /_plugin-sdk/plugin-ui-sdk.js")
	}
	if !strings.Contains(html, "/_plugin-sdk/ui-base.css") {
		t.Error("ui/index.html must reference /_plugin-sdk/ui-base.css")
	}
	if strings.Contains(html, `"./plugin-ui-sdk.js"`) || strings.Contains(html, `"plugin-ui-sdk.js"`) {
		t.Error("ui/index.html must not reference local plugin-ui-sdk.js")
	}
	if _, err := os.Stat(filepath.Join("ui", "plugin-ui-sdk.js")); !os.IsNotExist(err) {
		t.Error("ui/plugin-ui-sdk.js should be removed")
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
