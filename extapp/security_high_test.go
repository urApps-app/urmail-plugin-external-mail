package extapp

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

func seedPatchTestAccount(t *testing.T, p *WASMPlugin, mailboxID int64, id string) *LinkedAccount {
	t.Helper()
	acct := &LinkedAccount{
		ID:               id,
		MailboxID:        mailboxID,
		Provider:         ProviderGenericIMAPSMTP,
		Email:            "member@example.com",
		DisplayName:      "Old Name",
		Enabled:          true,
		IMAPHost:         "imap.old.example",
		IMAPPort:         993,
		IMAPTLSMode:      "tls",
		SMTPHost:         "smtp.old.example",
		SMTPPort:         465,
		SMTPTLSMode:      "tls",
		Username:         "old-user",
		Password:         "old-password",
		AccessToken:      "old-access-token",
		RefreshToken:     "old-refresh-token",
		TokenExpiresUnix: 1700003600,
		AuthStatus:       AuthStatusOK,
	}
	if err := p.sync.SaveAccount(context.Background(), acct); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	return acct
}

// X-c8231781be: PATCH modifies existing bindings and must not bypass the
// administrator's allow_user_binding=false policy. DELETE stays allowed so
// users can always disconnect/remove previously linked accounts.
func TestAccountPatchAndDeleteRequireUserBinding(t *testing.T) {
	plat := newMockPlatform()
	plat.configJSON = `{"plugin_id":"external-mail","config":{"allow_user_binding":false}}`
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	acct := seedPatchTestAccount(t, p, 1, "binding-guarded")

	status, out := callPluginHTTP(t, p, http.MethodPatch, "/v1/external/accounts/"+acct.ID, "", "1", map[string]any{
		"display_name": "Changed",
		"imap_host":    "imap.attacker.example",
		"password":     "attacker-password",
	})
	if status != http.StatusForbidden {
		t.Fatalf("PATCH with allow_user_binding=false: status = %d (%v), want 403", status, out)
	}
	if out["message_key"] != "plugin.external_mail.error.binding_disabled" {
		t.Fatalf("PATCH missing binding_disabled message_key: %v", out)
	}
	got, err := p.sync.GetAccount(ctx, acct.ID)
	if err != nil {
		t.Fatalf("account disappeared after rejected PATCH: %v", err)
	}
	if got.DisplayName != "Old Name" || got.IMAPHost != "imap.old.example" || got.Password != "old-password" {
		t.Fatalf("rejected PATCH mutated stored account: %+v", got)
	}

	// Listing existing accounts is not a binding-management action and stays available.
	status, out = callPluginHTTP(t, p, http.MethodGet, "/v1/external/accounts", "", "1", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /accounts with allow_user_binding=false: status = %d (%v)", status, out)
	}
	accounts, _ := out["accounts"].([]any)
	if len(accounts) != 1 {
		t.Fatalf("expected 1 surviving account, got %v", out["accounts"])
	}

	// DELETE remains allowed even when allow_user_binding=false so users can
	// disconnect previously linked accounts.
	status, out = callPluginHTTP(t, p, http.MethodDelete, "/v1/external/accounts/"+acct.ID, "", "1", nil)
	if status != http.StatusOK {
		t.Fatalf("DELETE with allow_user_binding=false: status = %d (%v), want 200", status, out)
	}
	if okVal, _ := out["ok"].(bool); !okVal {
		t.Fatalf("DELETE response missing ok=true: %v", out)
	}
	if _, err = p.sync.GetAccount(ctx, acct.ID); err == nil {
		t.Fatalf("account still exists after DELETE with allow_user_binding=false")
	}
}

// Changing the endpoint or login identity must not carry the old stored
// password/tokens to the new host or username.
func TestAccountPatchBindingChangeClearsStoredCredentials(t *testing.T) {
	cases := []struct {
		name  string
		patch map[string]any
	}{
		{"imap host", map[string]any{"imap_host": "imap.attacker.example"}},
		{"smtp host", map[string]any{"smtp_host": "smtp.attacker.example"}},
		{"username", map[string]any{"username": "attacker-user"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plat := newMockPlatform()
			p, err := NewWASMPlugin(plat)
			if err != nil {
				t.Fatal(err)
			}
			acct := seedPatchTestAccount(t, p, 7, "credential-cleared")
			status, out := callPluginHTTP(t, p, http.MethodPatch, "/v1/external/accounts/"+acct.ID, "", "7", tc.patch)
			if status != http.StatusOK {
				t.Fatalf("PATCH failed: status = %d (%v)", status, out)
			}
			acctJSON, _ := out["account"].(map[string]any)
			if acctJSON["has_credentials"] != false {
				t.Fatalf("PATCH response still reports has_credentials=true: %v", acctJSON)
			}
			got, err := p.sync.GetAccount(context.Background(), acct.ID)
			if err != nil {
				t.Fatalf("GetAccount: %v", err)
			}
			if got.Password != "" || got.AccessToken != "" || got.RefreshToken != "" || got.TokenExpiresUnix != 0 {
				t.Fatalf("old credentials survived binding change: %+v", got)
			}
			if got.AuthStatus != AuthStatusReauthRequired {
				t.Fatalf("auth_status = %q, want %q", got.AuthStatus, AuthStatusReauthRequired)
			}
		})
	}
}

func TestAccountPatchBindingChangeAcceptsNewCredentials(t *testing.T) {
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	acct := seedPatchTestAccount(t, p, 7, "credential-replaced")
	status, out := callPluginHTTP(t, p, http.MethodPatch, "/v1/external/accounts/"+acct.ID, "", "7", map[string]any{
		"imap_host": "imap.new.example",
		"password":  "new-password",
	})
	if status != http.StatusOK {
		t.Fatalf("PATCH failed: status = %d (%v)", status, out)
	}
	got, err := p.sync.GetAccount(context.Background(), acct.ID)
	if err != nil {
		t.Fatalf("GetAccount: %v", err)
	}
	if got.IMAPHost != "imap.new.example" || got.Password != "new-password" {
		t.Fatalf("new binding or password not stored: %+v", got)
	}
	if got.AccessToken != "" || got.RefreshToken != "" || got.TokenExpiresUnix != 0 {
		t.Fatalf("old tokens survived alongside new password: %+v", got)
	}
	if got.AuthStatus != AuthStatusOK {
		t.Fatalf("auth_status = %q, want %q after re-supplying credentials", got.AuthStatus, AuthStatusOK)
	}
}

func TestAccountPatchSameBindingPreservesCredentials(t *testing.T) {
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	acct := seedPatchTestAccount(t, p, 7, "credential-preserved")
	status, out := callPluginHTTP(t, p, http.MethodPatch, "/v1/external/accounts/"+acct.ID, "", "7", map[string]any{
		"display_name": "Renamed",
		"imap_host":    "imap.old.example",
		"smtp_host":    "smtp.old.example",
		"username":     "old-user",
	})
	if status != http.StatusOK {
		t.Fatalf("PATCH failed: status = %d (%v)", status, out)
	}
	got, err := p.sync.GetAccount(context.Background(), acct.ID)
	if err != nil {
		t.Fatalf("GetAccount: %v", err)
	}
	if got.DisplayName != "Renamed" {
		t.Fatalf("display_name not updated: %+v", got)
	}
	if got.Password != "old-password" || got.AccessToken != "old-access-token" || got.RefreshToken != "old-refresh-token" {
		t.Fatalf("unchanged binding cleared credentials: %+v", got)
	}
	if got.AuthStatus != AuthStatusOK {
		t.Fatalf("auth_status = %q, want %q", got.AuthStatus, AuthStatusOK)
	}
}

// End-to-end regression for the exfiltration path: after a host change the
// following sync must not send the previously stored password/token.
func TestAccountPatchHostChangeDoesNotForwardOldCredentials(t *testing.T) {
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	acct := seedPatchTestAccount(t, p, 7, "credential-exfil")
	var imapReqs []plugingo.IMAPOpRequest
	plat.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		imapReqs = append(imapReqs, req)
		return plugingo.IMAPOpResponse{OK: true}, nil
	}
	status, out := callPluginHTTP(t, p, http.MethodPatch, "/v1/external/accounts/"+acct.ID, "", "7", map[string]any{
		"imap_host": "imap.attacker.example",
	})
	if status != http.StatusOK {
		t.Fatalf("PATCH failed: status = %d (%v)", status, out)
	}
	imapReqs = nil
	status, out = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/"+acct.ID+"/sync", "", "7", nil)
	if status != http.StatusOK {
		t.Fatalf("sync after host change failed: status = %d (%v)", status, out)
	}
	if len(imapReqs) == 0 {
		t.Fatalf("expected a sync request so cleared credentials could be observed")
	}
	for _, req := range imapReqs {
		if req.Host == "imap.attacker.example" && (req.Password == "old-password" || req.AccessToken == "old-access-token") {
			t.Fatalf("old credentials forwarded to new host: %+v", req)
		}
	}
	// Even the password-less sync attempt must not keep the old credential in memory.
	if imapReqs[0].Password != "" || imapReqs[0].AccessToken != "" {
		t.Fatalf("first post-change request still carried credentials: %+v", imapReqs[0])
	}
}

// F-e6ab3e6dc0: an attacker-controlled cursor must never make the client send
// its Graph bearer token to a host other than graph.microsoft.com.
func TestMSGraphCursorOriginValidationBlocksTokenExfiltration(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	var requests []plugingo.OutboundHTTPRequest
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		requests = append(requests, req)
		return plugingo.OutboundHTTPResponse{Status: http.StatusOK, BodyB64: encodeB64([]byte(`{"value":[]}`))}, nil
	}
	mc := NewMSGraphClient(plat, "", "graph-bearer-token")

	attacks := []string{
		"https://graph.microsoft.com/v1.0@attacker.example/messages",
		"https://graph.microsoft.com@attacker.example/messages",
		"https://user:pass@graph.microsoft.com/v1.0/me/messages",
		"https://attacker.example/v1.0/me/messages",
		"https://graph.microsoft.com.attacker.example/v1.0/me/messages",
		"http://graph.microsoft.com/v1.0/me/messages",
		"https://graph.microsoft.com:8443/v1.0/me/messages",
		"//attacker.example/v1.0/me/messages",
	}
	for _, cursor := range attacks {
		requests = nil
		if _, _, err := mc.ListMessages(ctx, "Inbox", "", cursor, 10); err == nil {
			t.Errorf("malicious cursor %q was accepted", cursor)
		}
		if len(requests) != 0 {
			t.Errorf("malicious cursor %q dispatched %d request(s), first=%+v", cursor, len(requests), requests[0])
		}
	}

	allowed := []string{
		"https://graph.microsoft.com/v1.0/me/messages?$top=10&$skiptoken=abc",
		"https://GRAPH.MICROSOFT.COM/v1.0/me/messages?$top=10",
	}
	for _, cursor := range allowed {
		requests = nil
		if _, _, err := mc.ListMessages(ctx, "Inbox", "", cursor, 10); err != nil {
			t.Fatalf("legitimate Graph nextLink %q rejected: %v", cursor, err)
		}
		if len(requests) != 1 {
			t.Fatalf("cursor %q: dispatched %d requests, want 1", cursor, len(requests))
		}
		req := requests[0]
		if req.Headers["Authorization"] != "Bearer graph-bearer-token" {
			t.Fatalf("cursor %q: authorization header = %q", cursor, req.Headers["Authorization"])
		}
		u, err := url.Parse(req.URL)
		if err != nil || !strings.EqualFold(u.Host, "graph.microsoft.com") || u.User != nil {
			t.Fatalf("cursor %q dispatched to unexpected URL %q (err=%v)", cursor, req.URL, err)
		}
	}

	// Server-relative paths still resolve against the default Graph base URL.
	requests = nil
	if _, _, err := mc.ListMessages(ctx, "Inbox", "", "", 10); err != nil {
		t.Fatalf("relative request path failed: %v", err)
	}
	if len(requests) != 1 || !strings.HasPrefix(requests[0].URL, "https://graph.microsoft.com/v1.0/me/mailFolders/Inbox/messages?") {
		t.Fatalf("relative request dispatched to %+v", requests)
	}
}

func TestMSGraphSyncDeltaRejectsForeignCursorOrigin(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	var requests []plugingo.OutboundHTTPRequest
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		requests = append(requests, req)
		return plugingo.OutboundHTTPResponse{Status: http.StatusOK, BodyB64: encodeB64([]byte(`{"value":[]}`))}, nil
	}
	mc := NewMSGraphClient(plat, "", "graph-bearer-token")
	if _, _, _, err := mc.SyncDelta(ctx, "Inbox", "https://graph.microsoft.com/v1.0@attacker.example/delta", 50, 0); err == nil {
		t.Fatal("foreign stored delta cursor was accepted")
	}
	if len(requests) != 0 {
		t.Fatalf("foreign stored delta cursor dispatched %+v", requests)
	}
}
