package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const expectedUrmailCTLRef = "dca800353d96f6d0269975386d14ccb2823846b2"

func readReleaseWorkflow(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(".github/workflows/release.yml")
	if err != nil {
		t.Fatalf("read release workflow: %v", err)
	}
	return string(raw)
}

func releaseStep(t *testing.T, wf, name string) string {
	t.Helper()
	for _, step := range strings.Split(wf, "\n      - name: ")[1:] {
		stepName, body, found := strings.Cut(step, "\n")
		if found && stepName == name {
			return body
		}
	}
	t.Fatalf("release workflow step %q not found", name)
	return ""
}

func TestReleaseWorkflowTriggerIsTagsOnly(t *testing.T) {
	wf := readReleaseWorkflow(t)
	if regexp.MustCompile("(?m)^  workflow_dispatch:\\s*$").MatchString(wf) {
		t.Fatal("release workflow must not expose signing secrets to workflow_dispatch")
	}
	if !regexp.MustCompile("(?ms)^on:\\n  push:\\n    tags:\\n      - \\\"v\\*\\\"\\n").MatchString(wf) {
		t.Fatal("release workflow trigger must be push on v* tags only")
	}
	for _, forbidden := range []string{"pull_request:", "pull_request_target:", "workflow_run:", "repository_dispatch:", "schedule:"} {
		if strings.Contains(wf, "\n  "+forbidden) || strings.Contains(wf, "\n"+forbidden) {
			t.Fatalf("unexpected trigger %q", forbidden)
		}
	}
}

func TestReleaseWorkflowRequiresProtectedEnvironmentAndMainAncestry(t *testing.T) {
	wf := readReleaseWorkflow(t)
	if !regexp.MustCompile("(?m)^    environment: release\\s*$").MatchString(wf) {
		t.Fatal("release job must run in the protected release environment")
	}
	if !regexp.MustCompile("(?m)^    if: startsWith\\(github\\.ref, 'refs/tags/v'\\)\\s*$").MatchString(wf) {
		t.Fatal("release job must be restricted to v* tags")
	}
	if !strings.Contains(wf, "fetch-depth: 0") {
		t.Fatal("checkout must fetch full history to verify main ancestry")
	}
	if !strings.Contains(wf, "git merge-base --is-ancestor") || !strings.Contains(wf, "refs/remotes/origin/main") {
		t.Fatal("release workflow must verify the tagged commit is reachable from main")
	}
	verifyAt := strings.Index(wf, "Verify tagged commit belongs to protected main")
	coreAt := strings.Index(wf, "Checkout urmail at pinned ref for urmailctl")
	if verifyAt < 0 || coreAt < 0 || verifyAt > coreAt {
		t.Fatal("main ancestry check must run before building pinned urmailctl code")
	}
	manifestStep := releaseStep(t, wf, "Check tag matches manifest version")
	if !strings.Contains(manifestStep, "MANIFEST_VERSION") || !strings.Contains(manifestStep, "RELEASE_TAG") {
		t.Fatal("tag must be checked against manifest.json version")
	}
}

func TestReleaseWorkflowPinsUrmailCTLToImmutableCommit(t *testing.T) {
	wf := readReleaseWorkflow(t)
	m := regexp.MustCompile("(?m)^  URMAILCTL_REF: (\\S+)\\s*$").FindStringSubmatch(wf)
	if m == nil {
		t.Fatal("URMAILCTL_REF is not set")
	}
	if m[1] != expectedUrmailCTLRef {
		t.Fatalf("URMAILCTL_REF = %q, want immutable commit %q (v2.15.0)", m[1], expectedUrmailCTLRef)
	}
	if !regexp.MustCompile("^[0-9a-f]{40}$").MatchString(m[1]) {
		t.Fatalf("URMAILCTL_REF must be a full commit SHA, got %q", m[1])
	}
}

func TestReleaseWorkflowSigningStepIsGuarded(t *testing.T) {
	wf := readReleaseWorkflow(t)
	step := releaseStep(t, wf, "Pack and sign .urplug")
	if !regexp.MustCompile("(?m)^        if: startsWith\\(github\\.ref, 'refs/tags/v'\\) && steps.asset.outputs.reuse != 'true'\\s*$").MatchString(step) {
		t.Fatal("Pack and sign step must be restricted to v* tags")
	}
	if !strings.Contains(step, "URMAIL_OFFICIAL_SIGNING_KEY") {
		t.Fatal("expected signing key to be referenced by the signing step")
	}
	if !strings.Contains(step, "unset URMAIL_OFFICIAL_SIGNING_KEY") {
		t.Fatal("signing key must not stay in the signing child process environment")
	}
}

func TestCatalogRegistration(t *testing.T) {
	wf := readReleaseWorkflow(t)
	for _, required := range []string{"overwrite_files: false", "steps.asset.outputs.reuse", "bash scripts/register-catalog-release.sh", "catalog-release.json"} {
		if !strings.Contains(wf, required) {
			t.Fatalf("missing catalog release safeguard: %s", required)
		}
	}
}
