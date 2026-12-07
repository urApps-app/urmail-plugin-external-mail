package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
		ID        string `json:"id"`
		Version   string `json:"version"`
		Kind      string `json:"kind"`
		Publisher string `json:"publisher"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}

	if manifest.ID != "external-mail" {
		t.Errorf("manifest.id = %q, want %q", manifest.ID, "external-mail")
	}
	if manifest.Version == "" {
		t.Error("manifest.version must not be empty")
	}
	if manifest.Kind != "plugin" {
		t.Errorf("manifest.kind = %q, want %q", manifest.Kind, "plugin")
	}
	if manifest.Publisher != "urmail-official" {
		t.Errorf("manifest.publisher = %q, want %q", manifest.Publisher, "urmail-official")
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
