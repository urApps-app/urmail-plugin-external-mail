package extapp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

// Regression tests for the P2 Medium/Low hardening batch.

func plugingoHTTPRequest(t *testing.T, method, path, mailboxID string, body any) (out plugingo.HTTPRequest) {
	t.Helper()
	out = plugingo.HTTPRequest{Method: method, Path: path, Headers: map[string]string{"X-Urmail-Mailbox-ID": mailboxID}}
	if body != nil {
		raw, _ := json.Marshal(body)
		out.BodyB64 = encodeB64(raw)
	}
	return out
}

func TestAccountTestRouteHonorsBindingPolicy(t *testing.T) {
	plat := newMockPlatform()
	plat.configJSON = `{"config":{"allow_user_binding":false}}`
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	resp := p.HandleHTTP(context.Background(), plugingoHTTPRequest(t, "POST", "/accounts/test", "5", map[string]any{
		"email": "a@example.com", "imap_host": "imap.example.com", "imap_port": 993, "username": "a", "password": "pw",
	}))
	if resp.Status != http.StatusForbidden {
		t.Fatalf("/accounts/test with binding disabled: status = %d, want 403 (F-a20e45fd8e)", resp.Status)
	}
}

func TestOauthAppsListingRemoved(t *testing.T) {
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	resp := p.HandleHTTP(context.Background(), plugingoHTTPRequest(t, "GET", "/oauth/apps", "", nil))
	if resp.Status != http.StatusNotFound {
		t.Fatalf("GET /oauth/apps must be removed (X-359cd11f0f), got %d", resp.Status)
	}
}

func TestGetAppFailsClosedOnDisabledProvider(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	// Legacy KV app entries must not serve a provider the admin disabled
	// (X-9f86e84668 / X-bdd28e0335).
	raw, _ := json.Marshal(OAuthAppConfig{Provider: ProviderGmail, ClientID: "legacy-id", RedirectURI: "https://mail.example.com/api/v1/oauth/plugin/external-mail/callback", Enabled: true})
	_ = plat.KVPut(ctx, "oauth:app:gmail", raw, 0)
	cfg := PluginConfig{GoogleEnabled: false}
	if _, err := p.oauth.GetApp(ctx, ProviderGmail, cfg); err == nil {
		t.Fatal("disabled provider must fail closed even with legacy KV entries")
	}
	// A valid config with the provider enabled still resolves.
	cfg2 := PluginConfig{GoogleEnabled: true, GoogleClientID: "cfg-id", GoogleClientSecret: "s", GoogleRedirectURI: "https://mail.example.com/api/v1/oauth/plugin/external-mail/callback"}
	if app, err := p.oauth.GetApp(ctx, ProviderGmail, cfg2); err != nil || app == nil || app.ClientID != "cfg-id" {
		t.Fatalf("enabled config provider must resolve, got %v %v", app, err)
	}
}

func TestDisabledAccountHidesUnreadCount(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	acct := LinkedAccount{ID: "acct-x", MailboxID: 5, Email: "x@example.com", Provider: ProviderGenericIMAPSMTP, Enabled: false}
	if err := p.sync.SaveAccount(ctx, &acct); err != nil {
		t.Fatal(err)
	}
	// Seed a stale unread counter source; the disabled account must not
	// expose a cached counter (X-730ea796ac).
	_ = plat.KVPut(ctx, "idx:5:acct-x:INBOX", []byte(`[{"provider_native_id":"m1"}]`), 0)
	resp := p.HandleHTTP(ctx, plugingoHTTPRequest(t, "GET", "/accounts", "5", nil))
	if resp.Status != 200 {
		t.Fatalf("GET /accounts status = %d", resp.Status)
	}
	raw, _ := decodeB64(resp.BodyB64)
	var out struct {
		Accounts []RedactedLinkedAccount `json:"accounts"`
	}
	if json.Unmarshal(raw, &out) != nil || len(out.Accounts) != 1 {
		t.Fatalf("bad accounts response: %s", string(raw))
	}
	if out.Accounts[0].UnreadCount != 0 {
		t.Fatalf("disabled account exposed unread count %d (X-730ea796ac)", out.Accounts[0].UnreadCount)
	}
}

func TestSyncWindowOverrideClearedOnCreate(t *testing.T) {
	plat := newMockPlatform()
	plat.configJSON = `{"config":{"sync_window_days":14}}`
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	resp := p.HandleHTTP(context.Background(), plugingoHTTPRequest(t, "POST", "/accounts", "5", map[string]any{
		"email": "w@example.com", "imap_host": "imap.example.com", "imap_port": 993, "username": "w", "password": "pw", "sync_window_days": 365,
	}))
	if resp.Status != http.StatusCreated {
		t.Fatalf("create status = %d", resp.Status)
	}
	raw, _ := decodeB64(resp.BodyB64)
	var out struct {
		Account LinkedAccount `json:"account"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.Account.SyncWindowDays != 0 {
		t.Fatalf("per-account sync window override survived creation (X-1e22e364c3): %d", out.Account.SyncWindowDays)
	}
}

type failingConfigPlatform struct {
	*mockPlatform
}

func (f *failingConfigPlatform) HostAPICall(ctx context.Context, req plugingo.HostAPICallRequest) (plugingo.HostAPICallResponse, error) {
	if req.Path == "/api/plugin/v1/self/config" {
		return plugingo.HostAPICallResponse{}, context.DeadlineExceeded
	}
	return f.mockPlatform.HostAPICall(ctx, req)
}

func TestLoadConfigFailsClosedOnHostError(t *testing.T) {
	plat := &failingConfigPlatform{mockPlatform: newMockPlatform()}
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	cfg := p.loadConfig(context.Background())
	if cfg.IsUserBindingAllowed() {
		t.Fatal("config load failure must disable user binding (X-8133ce28b1)")
	}
	// And the binding routes must refuse.
	resp := p.HandleHTTP(context.Background(), plugingoHTTPRequest(t, "POST", "/oauth/start", "5", map[string]any{"provider": "gmail"}))
	if resp.Status != http.StatusForbidden {
		t.Fatalf("binding route with failed config: status = %d, want 403", resp.Status)
	}
}

func TestPKCEVerifierBoundToState(t *testing.T) {
	plat := newMockPlatform()
	plat.configJSON = `{"config":{"google_enabled":true,"google_client_id":"cid","google_client_secret":"sec","google_redirect_uri":"https://mail.example.com/api/v1/oauth/plugin/external-mail/callback"}}`
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.oauth.StartAuth(context.Background(), 5, p.loadConfig(context.Background()), OAuthStartRequest{Provider: "gmail", RedirectURI: "https://mail.example.com/api/v1/oauth/plugin/external-mail/callback"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.AuthURL, "code_challenge=") || !strings.Contains(res.AuthURL, "code_challenge_method=S256") {
		t.Fatalf("auth URL missing PKCE challenge (X-bbea6291ef): %s", res.AuthURL)
	}
	st, err := p.oauth.VerifyState(context.Background(), 5, res.State)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(st.CodeVerifier) == "" {
		t.Fatal("state payload must carry the PKCE verifier (X-bbea6291ef)")
	}
}
