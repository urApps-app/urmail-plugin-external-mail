package extapp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

// panicPlatform makes every KV read panic so recover paths can be exercised.
type panicPlatform struct{ *mockPlatform }

func (panicPlatform) KVGet(context.Context, string) ([]byte, bool, error) {
	panic("boom: secret-token-value")
}

func (panicPlatform) KVList(context.Context, string, int) ([]string, error) {
	panic("boom")
}

func TestHandleHTTPRecoversFromPanic(t *testing.T) {
	p, err := NewWASMPlugin(panicPlatform{newMockPlatform()})
	if err != nil {
		t.Fatal(err)
	}
	// loadConfig -> HostAPICall is fine; GET /accounts touches KVList which
	// panics. (/status now fails closed on a disabled provider before ever
	// reaching KV, so it no longer exercises the recovery path.)
	resp := p.HandleHTTP(context.Background(), plugingo.HTTPRequest{Method: "GET", Path: "/accounts", Headers: map[string]string{"X-Urmail-Mailbox-ID": "5"}})
	if resp.Status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.Status)
	}
	raw, _ := decodeB64(resp.BodyB64)
	if strings.Contains(string(raw), "secret-token-value") || strings.Contains(string(raw), "boom") {
		t.Fatalf("panic text leaked to caller: %s", raw)
	}
}

func TestOnTickAndOnActionRecoverFromPanic(t *testing.T) {
	p, err := NewWASMPlugin(panicPlatform{newMockPlatform()})
	if err != nil {
		t.Fatal(err)
	}
	if res := p.OnTick(context.Background(), plugingo.TickRequest{TickName: "sync_external_mail"}); res.OK {
		t.Fatalf("OnTick should report failure after a panic: %+v", res)
	}
	if res := p.OnAction(context.Background(), plugingo.ActionRequest{ActionID: "sync_now"}); res.OK {
		t.Fatalf("OnAction should report failure after a panic: %+v", res)
	}
	if res := p.OnAction(context.Background(), plugingo.ActionRequest{ActionID: strings.Repeat("x", 100)}); res.OK || len(res.Error) > 40 {
		t.Fatalf("unknown action must not echo the caller input: %+v", res)
	}
}

func TestHandleHTTPRejectsOversizedInputs(t *testing.T) {
	p, _ := NewWASMPlugin(newMockPlatform())
	big := strings.Repeat("A", maxRequestBodyB64+4)
	resp := p.HandleHTTP(context.Background(), plugingo.HTTPRequest{
		Method:  "POST",
		Path:    "/accounts",
		Headers: map[string]string{"X-Urmail-Mailbox-ID": "1"},
		BodyB64: big,
	})
	if resp.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", resp.Status)
	}
	resp = p.HandleHTTP(context.Background(), plugingo.HTTPRequest{
		Method:  "GET",
		Path:    "/" + strings.Repeat("a", maxRequestPath+1),
		Headers: map[string]string{"X-Urmail-Mailbox-ID": "1"},
	})
	if resp.Status != http.StatusRequestURITooLong {
		t.Fatalf("long path status = %d, want 414", resp.Status)
	}
	resp = p.HandleHTTP(context.Background(), plugingo.HTTPRequest{
		Method:  "GET",
		Path:    "/unified-inbox",
		Query:   "q=" + strings.Repeat("a", maxRequestQuery+1),
		Headers: map[string]string{"X-Urmail-Mailbox-ID": "1"},
	})
	if resp.Status != http.StatusRequestURITooLong {
		t.Fatalf("long query status = %d, want 414", resp.Status)
	}
}

func TestParseMailboxIDHeaderHardening(t *testing.T) {
	cases := map[string]int64{
		"42":                      42,
		" 7 ":                     7,
		"-3":                      0,
		"abc":                     0,
		"":                        0,
		"99999999999999999999999": 0,
	}
	for in, want := range cases {
		if got := parseMailboxIDHeader(map[string]string{"x-urmail-mailbox-id": in}); got != want {
			t.Errorf("parseMailboxIDHeader(%q) = %d, want %d", in, got, want)
		}
	}
	if got := parseMailboxIDHeader(nil); got != 0 {
		t.Errorf("nil headers = %d, want 0", got)
	}
}

func TestPostAccountsValidatesInput(t *testing.T) {
	p, _ := NewWASMPlugin(newMockPlatform())
	good := map[string]any{
		"provider": "generic_imap_smtp", "email": "a@example.com",
		"imap_host": "imap.example.com", "imap_port": 993, "imap_tls_mode": "tls",
		"smtp_host": "smtp.example.com", "smtp_port": 465, "smtp_tls_mode": "tls",
		"username": "a@example.com", "password": "pw",
	}
	bad := []map[string]any{
		{"provider": "evil"},
		{"imap_host": "imap.example.com/../x"},
		{"imap_host": "user@imap.example.com"},
		{"imap_host": "imap.example.com:993"},
		{"imap_port": 70000},
		{"imap_port": -1},
		{"imap_tls_mode": "plain"},
		{"smtp_tls_mode": "ssl"},
		{"email": strings.Repeat("a", maxEmailLen+1)},
		{"password": strings.Repeat("p", maxPasswordLen+1)},
		{"username": "a\r\nbcc: x"},
		{"access_token": strings.Repeat("t", maxTokenLen+1)},
		{"sync_folders": []string{""}},
	}
	for i, patch := range bad {
		body := map[string]any{}
		for k, v := range good {
			body[k] = v
		}
		for k, v := range patch {
			body[k] = v
		}
		status, out := callPluginHTTP(t, p, "POST", "/accounts", "", "5", body)
		if status != http.StatusBadRequest {
			t.Errorf("case %d (%v): status = %d (%v), want 400", i, patch, status, out)
		}
	}
	status, out := callPluginHTTP(t, p, "POST", "/accounts", "", "5", good)
	if status != http.StatusCreated {
		t.Fatalf("valid account rejected: %d %v", status, out)
	}
}

func TestPatchAccountValidatesInput(t *testing.T) {
	p, _ := NewWASMPlugin(newMockPlatform())
	_, created := callPluginHTTP(t, p, "POST", "/accounts", "", "5", map[string]any{
		"email": "a@example.com", "imap_host": "imap.example.com", "imap_port": 993,
		"username": "a", "password": "pw",
	})
	acct, _ := created["account"].(map[string]any)
	id, _ := acct["id"].(string)
	if id == "" {
		t.Fatalf("no account id: %v", created)
	}
	for _, patch := range []map[string]any{
		{"imap_port": 99999},
		{"imap_host": "bad host"},
		{"smtp_tls_mode": "none"},
		{"display_name": strings.Repeat("n", maxDisplayName+1)},
	} {
		if status, out := callPluginHTTP(t, p, "PATCH", "/accounts/"+id, "", "5", patch); status != http.StatusBadRequest {
			t.Errorf("patch %v: status = %d (%v), want 400", patch, status, out)
		}
	}
	if status, out := callPluginHTTP(t, p, "PATCH", "/accounts/"+id, "", "5", map[string]any{"display_name": "Work"}); status != http.StatusOK {
		t.Fatalf("valid patch rejected: %d %v", status, out)
	}
}

func TestAccountSubrouteRejectsMalformedIDsAndLists(t *testing.T) {
	p, _ := NewWASMPlugin(newMockPlatform())
	if status, _ := callPluginHTTP(t, p, "GET", "/accounts/..%2Fsecret/folders", "", "5", nil); status != http.StatusNotFound {
		t.Errorf("malformed account id status = %d, want 404", status)
	}
	_, created := callPluginHTTP(t, p, "POST", "/accounts", "", "5", map[string]any{
		"email": "a@example.com", "imap_host": "imap.example.com", "imap_port": 993, "username": "a", "password": "pw",
	})
	id, _ := created["account"].(map[string]any)["id"].(string)
	tooMany := make([]string, maxBatchIDs+1)
	for i := range tooMany {
		tooMany[i] = "1"
	}
	for _, path := range []string{"read", "star", "delete"} {
		for _, ids := range [][]string{nil, tooMany, {""}} {
			status, _ := callPluginHTTP(t, p, "POST", "/accounts/"+id+"/messages/"+path, "", "5", map[string]any{"ids": ids})
			if status != http.StatusBadRequest {
				t.Errorf("%s with %d ids: status = %d, want 400", path, len(ids), status)
			}
		}
	}
	if status, _ := callPluginHTTP(t, p, "GET", "/accounts/"+id+"/messages", "q="+strings.Repeat("a", maxSearchQueryLen+1), "5", nil); status != http.StatusBadRequest {
		t.Errorf("oversized q status = %d, want 400", status)
	}
	if status, _ := callPluginHTTP(t, p, "POST", "/accounts/"+id+"/send", "", "5", map[string]any{"subject": "x"}); status != http.StatusBadRequest {
		t.Errorf("send without recipients status = %d, want 400", status)
	}
	if status, _ := callPluginHTTP(t, p, "POST", "/accounts/"+id+"/send", "", "5", map[string]any{
		"to": []string{"b@example.com"}, "subject": strings.Repeat("s", maxSubjectLen+1),
	}); status != http.StatusBadRequest {
		t.Errorf("oversized subject status = %d, want 400", status)
	}
}

func TestErrorTextIsRedactedAndBounded(t *testing.T) {
	raw := `gmail api status 403: {"access_token":"ya29.SECRET","refresh_token":"r-SECRET"} Authorization: Bearer abcdefghijklmnop ?client_secret=topsecret&x=1 ` + strings.Repeat("z", 1000)
	got := safeErrText(raw)
	for _, leak := range []string{"ya29.SECRET", "r-SECRET", "abcdefghijklmnop", "topsecret"} {
		if strings.Contains(got, leak) {
			t.Fatalf("safeErrText leaked %q: %s", leak, got)
		}
	}
	if len([]rune(got)) > maxErrorTextRunes+1 {
		t.Fatalf("safeErrText not bounded: %d runes", len([]rune(got)))
	}
	if !strings.Contains(got, "status 403") {
		t.Fatalf("status marker lost (auth detection relies on the raw error, not this text): %s", got)
	}
	if safeErr(nil) != "" {
		t.Fatal("safeErr(nil) must be empty")
	}
}

func TestRecordSyncFailureStoresRedactedError(t *testing.T) {
	plat := newMockPlatform()
	p, _ := NewWASMPlugin(plat)
	acct := &LinkedAccount{ID: "a1", MailboxID: 1, Provider: ProviderGmail, Enabled: true}
	p.sync.recordSyncFailure(context.Background(), acct, errString(`gmail api status 401: {"access_token":"LEAKED"}`))
	if strings.Contains(acct.LastError, "LEAKED") || acct.AuthStatus != AuthStatusReauthRequired {
		t.Fatalf("unexpected failure record: %+v", acct)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestOAuthStateIsSingleUseAndRedirectPinned(t *testing.T) {
	plat := newMockPlatform()
	plat.configJSON = `{"plugin_id":"external-mail","config":{"google_enabled":true,"google_client_id":"cid","google_client_secret":"sec","google_redirect_uri":"https://mail.example.com` + ExternalOAuthCallbackPath + `"}}`
	p, _ := NewWASMPlugin(plat)
	cfg := p.loadConfig(context.Background())

	res, err := p.oauth.StartAuth(context.Background(), 9, cfg, OAuthStartRequest{Provider: "gmail"})
	if err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	if _, err := p.oauth.VerifyState(context.Background(), 9, res.State); err != nil {
		t.Fatalf("first VerifyState: %v", err)
	}
	if _, err := p.oauth.VerifyState(context.Background(), 9, res.State); err == nil {
		t.Fatal("a signed oauth state must only be accepted once")
	}
	if _, err := p.oauth.VerifyState(context.Background(), 10, res.State); err == nil {
		t.Fatal("state must stay bound to its mailbox")
	}

	if _, err := p.oauth.StartAuth(context.Background(), 9, cfg, OAuthStartRequest{
		Provider: "gmail", RedirectURI: "https://evil.example.net" + ExternalOAuthCallbackPath,
	}); err == nil {
		t.Fatal("redirect_uri pointing at another host than the configured app must be refused")
	}
}

func TestSyncIntervalThrottlesAutomaticTicks(t *testing.T) {
	plat := newMockPlatform()
	plat.imapHandler = func(plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		return plugingo.IMAPOpResponse{OK: true}, nil
	}
	p, _ := NewWASMPlugin(plat)
	ctx := context.Background()
	acct := &LinkedAccount{
		MailboxID: 1, Provider: ProviderGenericIMAPSMTP, Enabled: true, AuthStatus: AuthStatusOK,
		Email: "a@example.com", IMAPHost: "imap.example.com", IMAPPort: 993, Username: "a", Password: "pw",
		LastSyncUnix: plat.nowUnix - 600, // synced 10 minutes ago
	}
	if err := p.sync.SaveAccount(ctx, acct); err != nil {
		t.Fatal(err)
	}
	// Account synced 10m ago but admin asked for 1h: skipped.
	_, _, skipped := p.sync.RunTickSync(ctx, PluginConfig{SyncIntervalSeconds: 3600})
	if skipped != 1 {
		t.Fatalf("hourly interval should skip a 10m-old account, skipped=%d", skipped)
	}
	// Default / 5m interval: due. Manual run (0) is never throttled.
	for _, secs := range []int{0, 300, 60} {
		synced, failed, _ := p.sync.RunTickSync(ctx, PluginConfig{SyncIntervalSeconds: secs})
		if synced+failed != 1 {
			t.Fatalf("interval %d should not throttle, synced=%d failed=%d", secs, synced, failed)
		}
	}
}

func TestValidMailHost(t *testing.T) {
	// With allow_private_endpoints enabled, private/loopback hosts stay valid
	// (legacy admin escape hatch).
	for _, h := range []string{"", "imap.example.com", "mail-1.example.co.uk", "127.0.0.1", "[::1]", "::1", "localhost", "imap.example.com."} {
		if !validMailHost(h, true) {
			t.Errorf("validMailHost(%q, allowPrivate) = false, want true", h)
		}
	}
	// SSRF guard (X-818ae3785c): private/loopback destinations are rejected
	// by default.
	for _, h := range []string{"127.0.0.1", "[::1]", "::1", "localhost", "10.0.0.5", "192.168.1.10", "172.16.0.9", "169.254.169.254", "0.0.0.0", "mail.localhost"} {
		if validMailHost(h, false) {
			t.Errorf("validMailHost(%q, false) = true, want false", h)
		}
	}
	// Public hosts remain valid without the private flag.
	for _, h := range []string{"imap.example.com", "imap.example.com."} {
		if !validMailHost(h, false) {
			t.Errorf("validMailHost(%q, false) = false, want true", h)
		}
	}
	for _, h := range []string{"a b", "http://x.com", "x.com/path", "x.com:993", "user@x.com", "-bad.com", strings.Repeat("a", 300), "x..com", "x\r\ny"} {
		if validMailHost(h, false) {
			t.Errorf("validMailHost(%q, false) = true, want false", h)
		}
	}
}

func TestValidateSendRequestBounds(t *testing.T) {
	ok := SendMessageRequest{To: []string{"a@example.com"}, Subject: "hi"}
	if msg := validateSendRequest(ok); msg != "" {
		t.Fatalf("valid send rejected: %s", msg)
	}
	many := ok
	many.To = make([]string, maxRecipients+1)
	for i := range many.To {
		many.To[i] = "a@example.com"
	}
	if validateSendRequest(many) == "" {
		t.Fatal("too many recipients must be rejected")
	}
	atts := ok
	atts.Attachments = make([]AttachmentPayload, maxAttachments+1)
	if validateSendRequest(atts) == "" {
		t.Fatal("too many attachments must be rejected")
	}
	crlf := ok
	crlf.To = []string{"a@example.com\r\nBcc: x@example.com"}
	if validateSendRequest(crlf) == "" {
		t.Fatal("control characters in recipients must be rejected")
	}
	body, _ := json.Marshal(ok)
	if len(body) == 0 {
		t.Fatal("unreachable")
	}
}

func TestValidOAuthRedirectMatchRequiresConfiguredURI(t *testing.T) {
	got := "https://mail.example.com" + ExternalOAuthCallbackPath
	if validOAuthRedirectMatch("", got) {
		t.Fatal("empty admin RedirectURI must reject every caller-supplied URI")
	}
	configured := "https://mail.example.com" + ExternalOAuthCallbackPath
	if !validOAuthRedirectMatch(configured, got) {
		t.Fatal("matching redirect must be accepted")
	}
	if validOAuthRedirectMatch(configured, "https://evil.example.net"+ExternalOAuthCallbackPath) {
		t.Fatal("host mismatch must be rejected")
	}
}

func TestVerifyStateRejectsKVErrors(t *testing.T) {
	plat := newMockPlatform()
	plat.configJSON = `{"plugin_id":"external-mail","config":{"google_enabled":true,"google_client_id":"cid","google_client_secret":"sec","google_redirect_uri":"https://mail.example.com` + ExternalOAuthCallbackPath + `"}}`
	p, _ := NewWASMPlugin(plat)
	cfg := p.loadConfig(context.Background())
	res, err := p.oauth.StartAuth(context.Background(), 9, cfg, OAuthStartRequest{Provider: "gmail"})
	if err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	plat.kvGetErr = errors.New("kv down")
	if _, err := p.oauth.VerifyState(context.Background(), 9, res.State); err == nil {
		t.Fatal("KV read errors must reject the state")
	}
}
