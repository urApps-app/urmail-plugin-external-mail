package extapp

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

type mockPlatform struct {
	sourceAccess func() int
	kvGetErr     error
	kv           map[string][]byte
	nowUnix      int64
	configJSON   string
	httpHandler  func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error)
	imapHandler  func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error)
	smtpHandler  func(req plugingo.SMTPSendRequest) (plugingo.SMTPSendResponse, error)
}

func newMockPlatform() *mockPlatform {
	return &mockPlatform{
		kv:         make(map[string][]byte),
		nowUnix:    1700000000,
		configJSON: `{"plugin_id":"external-mail","config":{"sync_interval_seconds":300,"sync_window_days":90}}`,
	}
}

func (m *mockPlatform) HostAPICall(_ context.Context, req plugingo.HostAPICallRequest) (plugingo.HostAPICallResponse, error) {
	if strings.HasSuffix(req.Path, "/source-mail-access") {
		if m.sourceAccess != nil {
			return plugingo.HostAPICallResponse{Status: m.sourceAccess()}, nil
		}
		return plugingo.HostAPICallResponse{Status: 204}, nil
	}
	if req.Path == "/api/plugin/v1/self/config" {
		return plugingo.HostAPICallResponse{
			Status:  200,
			BodyB64: encodeB64([]byte(m.configJSON)),
		}, nil
	}
	return plugingo.HostAPICallResponse{Status: 404}, nil
}

func (m *mockPlatform) DoHTTPRequest(_ context.Context, req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
	if m.httpHandler != nil {
		return m.httpHandler(req)
	}
	return plugingo.OutboundHTTPResponse{Status: 404}, nil
}

func (m *mockPlatform) MailIMAPOp(_ context.Context, req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
	if m.imapHandler != nil {
		return m.imapHandler(req)
	}
	return plugingo.IMAPOpResponse{OK: true}, nil
}

func (m *mockPlatform) MailSMTPSend(_ context.Context, req plugingo.SMTPSendRequest) (plugingo.SMTPSendResponse, error) {
	if m.smtpHandler != nil {
		return m.smtpHandler(req)
	}
	return plugingo.SMTPSendResponse{OK: true}, nil
}

func (m *mockPlatform) KVGet(_ context.Context, key string) ([]byte, bool, error) {
	if m.kvGetErr != nil {
		return nil, false, m.kvGetErr
	}
	v, ok := m.kv[key]
	if !ok {
		return nil, false, nil
	}
	cp := make([]byte, len(v))
	copy(cp, v)
	return cp, true, nil
}

func (m *mockPlatform) KVPut(_ context.Context, key string, val []byte, _ int64) error {
	cp := make([]byte, len(val))
	copy(cp, val)
	m.kv[key] = cp
	return nil
}

func (m *mockPlatform) KVDelete(_ context.Context, key string) error {
	delete(m.kv, key)
	return nil
}

func (m *mockPlatform) KVList(_ context.Context, prefix string, limit int) ([]string, error) {
	var out []string
	for k := range m.kv {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (m *mockPlatform) Log(_, _ string, _ map[string]any) {}
func (m *mockPlatform) NowUnix() int64                    { return m.nowUnix }
func (m *mockPlatform) RandomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func callPluginHTTP(t *testing.T, p *WASMPlugin, method, path, query, mailboxID string, body any) (int, map[string]any) {
	t.Helper()
	var b64 string
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		b64 = encodeB64(raw)
	}
	hdrs := map[string]string{}
	if mailboxID != "" {
		hdrs["X-Urmail-Mailbox-ID"] = mailboxID
	}
	resp := p.HandleHTTP(context.Background(), plugingo.HTTPRequest{
		Method:  method,
		Path:    path,
		Query:   query,
		Headers: hdrs,
		BodyB64: b64,
	})
	raw, _ := decodeB64(resp.BodyB64)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.Status, out
}

func TestCredentialEncryptionAndBackwardCompat(t *testing.T) {
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	acct := &LinkedAccount{
		MailboxID:    1,
		Provider:     ProviderGenericIMAPSMTP,
		Email:        "alice@example.com",
		Enabled:      true,
		Password:     "super-secret-pw",
		AccessToken:  "tok-123",
		RefreshToken: "ref-456",
	}
	if err := p.sync.SaveAccount(ctx, acct); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	// In-memory struct must retain plaintext credentials.
	if acct.Password != "super-secret-pw" || acct.AccessToken != "tok-123" || acct.RefreshToken != "ref-456" {
		t.Fatalf("SaveAccount mutated in-memory credentials: %+v", acct)
	}

	// KV must store account under secret:acct:<id> and must NOT create sys:cred_key.
	if _, hasCredKey := plat.kv[kvCredKey]; hasCredKey {
		t.Fatalf("expected %s not to be created", kvCredKey)
	}
	if _, hasLegacy := plat.kv[accountKVKey(acct.ID)]; hasLegacy {
		t.Fatalf("expected legacy %s not to exist", accountKVKey(acct.ID))
	}
	rawStored, ok := plat.kv[secretAccountKVKey(acct.ID)]
	if !ok || len(rawStored) == 0 {
		t.Fatalf("expected account stored under %s", secretAccountKVKey(acct.ID))
	}

	// GetAccount and ListAccounts must read transparently.
	got, err := p.sync.GetAccount(ctx, acct.ID)
	if err != nil {
		t.Fatalf("GetAccount: %v", err)
	}
	if got.Password != "super-secret-pw" || got.AccessToken != "tok-123" || got.RefreshToken != "ref-456" {
		t.Fatalf("GetAccount mismatch: %+v", got)
	}
	list, err := p.sync.ListAccounts(ctx, 1)
	if err != nil || len(list) != 1 || list[0].Password != "super-secret-pw" {
		t.Fatalf("ListAccounts mismatch: err=%v list=%+v", err, list)
	}

	// Backward compatibility 1: legacy enc:v1: encrypted account with sys:cred_key.
	legacyKey := make([]byte, 32)
	_, _ = rand.Read(legacyKey)
	plat.kv[kvCredKey] = legacyKey
	blk, _ := aes.NewCipher(legacyKey)
	gcm, _ := cipher.NewGCM(blk)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	encPW := credEncPrefix + base64.StdEncoding.EncodeToString(gcm.Seal(append([]byte(nil), nonce...), nonce, []byte("legacy-enc-pw"), nil))
	legacyEncRaw, _ := json.Marshal(LinkedAccount{
		ID:        "legacy-enc",
		MailboxID: 1,
		Provider:  ProviderGenericIMAPSMTP,
		Email:     "legacy-enc@example.com",
		Enabled:   true,
		Password:  encPW,
	})
	plat.kv[accountKVKey("legacy-enc")] = legacyEncRaw
	gotLegacyEnc, err := p.sync.GetAccount(ctx, "legacy-enc")
	if err != nil || gotLegacyEnc.Password != "legacy-enc-pw" {
		t.Fatalf("legacy enc:v1: read failed: err=%v got=%+v", err, gotLegacyEnc)
	}

	// Backward compatibility 2: plaintext account in legacy KV key.
	legacy := LinkedAccount{
		ID:        "legacy1",
		MailboxID: 1,
		Provider:  ProviderGenericIMAPSMTP,
		Email:     "legacy@example.com",
		Enabled:   true,
		Password:  "plain-pw",
	}
	legacyRaw, _ := json.Marshal(legacy)
	plat.kv[accountKVKey("legacy1")] = legacyRaw
	gotLegacy, err := p.sync.GetAccount(ctx, "legacy1")
	if err != nil || gotLegacy.Password != "plain-pw" {
		t.Fatalf("legacy plaintext read failed: err=%v got=%+v", err, gotLegacy)
	}
}

func TestStatusTestPatchAndQuotas(t *testing.T) {
	plat := newMockPlatform()
	plat.configJSON = `{"plugin_id":"external-mail","config":{"allow_user_binding":true,"max_accounts_per_mailbox":2,"google_enabled":true,"google_client_id":"g-cid"}}`
	plat.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		switch req.Op {
		case "ping":
			if req.Password == "bad" {
				return plugingo.IMAPOpResponse{OK: false, Error: "AUTHENTICATIONFAILED"}, nil
			}
			return plugingo.IMAPOpResponse{OK: true}, nil
		case "list_folders":
			return plugingo.IMAPOpResponse{
				OK: true,
				Folders: []plugingo.IMAPFolder{
					{Name: "INBOX"},
					{Name: "Sent"},
				},
			}, nil
		default:
			return plugingo.IMAPOpResponse{OK: true}, nil
		}
	}
	p, _ := NewWASMPlugin(plat)

	// GET /v1/external/status
	st, body := callPluginHTTP(t, p, http.MethodGet, "/v1/external/status", "", "", nil)
	if st != 200 || body["enabled"] != true || body["allow_user_binding"] != true || body["max_accounts_per_mailbox"].(float64) != 2 {
		t.Fatalf("unexpected status response: %d %v", st, body)
	}
	provs := body["oauth_providers"].(map[string]any)
	if provs["gmail"] != true || provs["msgraph"] != false {
		t.Fatalf("unexpected oauth_providers: %v", provs)
	}

	// POST /v1/external/accounts/test (success & failure)
	st, testOK := callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/test", "", "1", map[string]any{
		"imap_host": "imap.example.com",
		"username":  "u",
		"password":  "good",
	})
	if st != 200 || testOK["ok"] != true || testOK["folder_count"].(float64) != 2 {
		t.Fatalf("test connection expected ok=true, got %d %v", st, testOK)
	}
	st, testFail := callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/test", "", "1", map[string]any{
		"imap_host": "imap.example.com",
		"username":  "u",
		"password":  "bad",
	})
	if st != 200 || testFail["ok"] != false || testFail["error"] == "" {
		t.Fatalf("test connection expected ok=false, got %d %v", st, testFail)
	}

	// Create 2 accounts, 3rd hits max_accounts_per_mailbox=2
	st, a1 := callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts", "", "1", map[string]any{
		"email": "one@example.com", "imap_host": "imap.example.com", "password": "p1",
	})
	if st != 201 {
		t.Fatalf("create account 1 failed: %d %v", st, a1)
	}
	acctID := a1["account"].(map[string]any)["id"].(string)

	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts", "", "1", map[string]any{
		"email": "two@example.com", "imap_host": "imap.example.com", "password": "p2",
	})
	if st != 201 {
		t.Fatalf("create account 2 failed: %d", st)
	}
	st, quotaErr := callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts", "", "1", map[string]any{
		"email": "three@example.com", "imap_host": "imap.example.com", "password": "p3",
	})
	if st != 403 {
		t.Fatalf("expected 403 quota error, got %d %v", st, quotaErr)
	}

	// Simulate auth failure state, then PATCH with new password resets auth_status & counters
	acctObj, _ := p.sync.GetAccount(context.Background(), acctID)
	acctObj.AuthStatus = AuthStatusReauthRequired
	acctObj.ConsecutiveFailures = 3
	acctObj.NextRetryUnix = 1700001000
	acctObj.LastError = "401"
	_ = p.sync.SaveAccount(context.Background(), acctObj)

	st, patched := callPluginHTTP(t, p, http.MethodPatch, "/v1/external/accounts/"+acctID, "", "1", map[string]any{
		"display_name": "Work Mail",
		"sync_folders": []string{"Sent", "Archive"},
		"password":     "new-pw",
	})
	if st != 200 {
		t.Fatalf("PATCH failed: %d %v", st, patched)
	}
	pa := patched["account"].(map[string]any)
	if pa["display_name"] != "Work Mail" || pa["auth_status"] != AuthStatusOK || pa["consecutive_failures"] != nil {
		t.Fatalf("unexpected patched account: %v", pa)
	}

	// allow_user_binding=false blocks POST /accounts and /oauth/callback
	plat.configJSON = `{"plugin_id":"external-mail","config":{"allow_user_binding":false}}`
	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts", "", "2", map[string]any{"email": "x@example.com"})
	if st != 403 {
		t.Fatalf("expected 403 when allow_user_binding=false, got %d", st)
	}
	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/oauth/callback", "", "2", map[string]any{"code": "c", "state": "s"})
	if st != 403 {
		t.Fatalf("expected 403 on oauth/callback when allow_user_binding=false, got %d", st)
	}
}

func TestSyncFoldersBackoffAndEmptyAction(t *testing.T) {
	plat := newMockPlatform()
	p, _ := NewWASMPlugin(plat)
	ctx := context.Background()

	// Empty KV: OnAction("sync_now") must succeed with synced=0, failed=0, skipped=0.
	actResp := p.OnAction(ctx, plugingo.ActionRequest{ActionID: "sync_now"})
	if !actResp.OK {
		t.Fatalf("sync_now on empty KV failed: %+v", actResp)
	}
	var actData map[string]int
	_ = json.Unmarshal(actResp.Data, &actData)
	if actData["synced"] != 0 || actData["failed"] != 0 || actData["skipped"] != 0 {
		t.Fatalf("unexpected sync_now empty data: %v", actData)
	}

	// Account with SyncFolders and transient error -> backoff
	failMode := "transient"
	plat.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		if req.Op == "sync_uids" {
			switch failMode {
			case "transient":
				return plugingo.IMAPOpResponse{OK: false, Error: "dial tcp: i/o timeout"}, nil
			case "auth":
				return plugingo.IMAPOpResponse{OK: false, Error: "LOGIN failed: AUTHENTICATIONFAILED"}, nil
			case "ok":
				return plugingo.IMAPOpResponse{
					OK:          true,
					UIDValidity: 1,
					Messages: []plugingo.IMAPMessage{
						{UID: 10, Subject: "Msg in " + req.Folder, From: "a@b.com"},
					},
				}, nil
			}
		}
		return plugingo.IMAPOpResponse{OK: true}, nil
	}

	acct := &LinkedAccount{
		MailboxID:   1,
		Provider:    ProviderGenericIMAPSMTP,
		Email:       "u@example.com",
		Enabled:     true,
		SyncFolders: []string{"Work"},
	}
	_ = p.sync.SaveAccount(ctx, acct)

	// 1st tick: transient error -> ConsecutiveFailures=1, NextRetryUnix = now + 300
	s1, f1, sk1 := p.sync.RunTickSync(ctx, PluginConfig{})
	if s1 != 0 || f1 != 1 || sk1 != 0 {
		t.Fatalf("expected 0/1/0, got %d/%d/%d", s1, f1, sk1)
	}
	updated, _ := p.sync.GetAccount(ctx, acct.ID)
	if updated.AuthStatus != AuthStatusError || updated.ConsecutiveFailures != 1 || updated.NextRetryUnix != plat.nowUnix+300 {
		t.Fatalf("unexpected transient failure state: %+v", updated)
	}

	// 2nd tick before backoff expires -> skipped=1
	plat.nowUnix += 100
	s2, f2, sk2 := p.sync.RunTickSync(ctx, PluginConfig{})
	if s2 != 0 || f2 != 0 || sk2 != 1 {
		t.Fatalf("expected 0/0/1 during backoff, got %d/%d/%d", s2, f2, sk2)
	}

	// Advance past backoff, switch to auth error -> reauth_required
	plat.nowUnix += 300
	failMode = "auth"
	_, f3, _ := p.sync.RunTickSync(ctx, PluginConfig{})
	if f3 != 1 {
		t.Fatalf("expected 1 failure on auth error, got %d", f3)
	}
	updated, _ = p.sync.GetAccount(ctx, acct.ID)
	if updated.AuthStatus != AuthStatusReauthRequired {
		t.Fatalf("expected reauth_required, got %s", updated.AuthStatus)
	}
	// Tick must skip reauth_required
	_, _, sk4 := p.sync.RunTickSync(ctx, PluginConfig{})
	if sk4 != 1 {
		t.Fatalf("expected skipped=1 for reauth_required, got %d", sk4)
	}

	// Reset auth_status and sync both INBOX and Work
	failMode = "ok"
	updated.AuthStatus = AuthStatusOK
	_ = p.sync.SaveAccount(ctx, updated)
	syncedCount, err := p.sync.SyncAccount(ctx, PluginConfig{}, updated)
	if err != nil || syncedCount != 2 {
		t.Fatalf("expected 2 messages synced across INBOX+Work, got count=%d err=%v", syncedCount, err)
	}
}

func TestStarIndexSyncAttachmentsAndUnifiedFilters(t *testing.T) {
	plat := newMockPlatform()
	rawMIME := "From: sender@example.com\r\nTo: alice@example.com\r\nSubject: With Attachment\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"b1\"\r\n\r\n--b1\r\nContent-Type: text/plain\r\n\r\nHello\r\n--b1\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=\"note.txt\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString([]byte("hello attachment")) + "\r\n--b1--\r\n"

	var starOpSeen bool
	var smtpReqSeen plugingo.SMTPSendRequest
	plat.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		switch req.Op {
		case "set_starred":
			starOpSeen = req.Starred && len(req.UIDs) == 1 && req.UIDs[0] == 42
			return plugingo.IMAPOpResponse{OK: true}, nil
		case "fetch_body":
			return plugingo.IMAPOpResponse{
				OK:      true,
				BodyB64: encodeB64([]byte(rawMIME)),
				Messages: []plugingo.IMAPMessage{
					{UID: 42, Subject: "With Attachment", From: "sender@example.com", HasAttachments: true},
				},
			}, nil
		case "sync_uids":
			return plugingo.IMAPOpResponse{
				OK:          true,
				UIDValidity: 10,
				Messages: []plugingo.IMAPMessage{
					{UID: 42, Subject: "With Attachment", From: "sender@example.com", Read: false, Starred: false},
					{UID: 43, Subject: "Read Msg", From: "other@example.com", Read: true, Starred: false},
				},
			}, nil
		default:
			return plugingo.IMAPOpResponse{OK: true}, nil
		}
	}
	plat.smtpHandler = func(req plugingo.SMTPSendRequest) (plugingo.SMTPSendResponse, error) {
		smtpReqSeen = req
		return plugingo.SMTPSendResponse{OK: true}, nil
	}

	p, _ := NewWASMPlugin(plat)
	st, created := callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts", "", "1", map[string]any{
		"email": "alice@example.com", "imap_host": "imap.example.com", "smtp_host": "smtp.example.com", "password": "pw",
	})
	if st != 201 {
		t.Fatalf("create account failed: %d", st)
	}
	acctID := created["account"].(map[string]any)["id"].(string)

	// Sync to populate idx:<acctID>:INBOX
	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/"+acctID+"/sync", "", "1", nil)
	if st != 200 {
		t.Fatalf("sync failed: %d", st)
	}

	// Star message INBOX:42 -> updates IMAP and local KV index immediately
	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/"+acctID+"/messages/star", "", "1", map[string]any{
		"ids":     []string{"INBOX:42"},
		"starred": true,
	})
	if st != 200 || !starOpSeen {
		t.Fatalf("star failed: st=%d starOpSeen=%v", st, starOpSeen)
	}

	// UnifiedInbox with starred_only=true & unread_only=true
	st, uni := callPluginHTTP(t, p, http.MethodGet, "/v1/external/unified-inbox", fmt.Sprintf("account_id=%s&starred_only=true&unread_only=true", acctID), "1", nil)
	if st != 200 || uni["total"].(float64) != 1 {
		t.Fatalf("expected 1 starred+unread message, got %d %v", st, uni)
	}

	// MarkRead -> unread_only=true now returns 0
	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/"+acctID+"/messages/read", "", "1", map[string]any{
		"ids":  []string{"INBOX:42"},
		"read": true,
	})
	if st != 200 {
		t.Fatalf("mark read failed: %d", st)
	}
	st, uniAfterRead := callPluginHTTP(t, p, http.MethodGet, "/v1/external/unified-inbox", "unread_only=true", "1", nil)
	if st != 200 || uniAfterRead["total"].(float64) != 0 {
		t.Fatalf("expected 0 unread messages after MarkRead, got %d %v", st, uniAfterRead)
	}

	// Download attachment att-1 from IMAP message INBOX:42
	st, attResp := callPluginHTTP(t, p, http.MethodGet, "/v1/external/accounts/"+acctID+"/messages/INBOX%3A42/attachments/att-1", "", "1", nil)
	if st != 200 || attResp["filename"] != "note.txt" {
		t.Fatalf("attachment download failed: %d %v", st, attResp)
	}
	attBytes, _ := base64.StdEncoding.DecodeString(attResp["content_b64"].(string))
	if string(attBytes) != "hello attachment" {
		t.Fatalf("unexpected attachment content: %q", string(attBytes))
	}

	// Send with attachment over SMTP
	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/"+acctID+"/send", "", "1", map[string]any{
		"to":        []string{"bob@example.com"},
		"subject":   "With File",
		"text_body": "See attached",
		"attachments": []map[string]any{
			{
				"filename":     "hello.txt",
				"content_type": "text/plain",
				"content_b64":  base64.StdEncoding.EncodeToString([]byte("hi")),
			},
		},
	})
	if st != 200 || smtpReqSeen.Subject != "With File" || len(smtpReqSeen.Attachments) != 1 {
		t.Fatalf("send with attachment failed: st=%d req=%+v", st, smtpReqSeen)
	}

	// Delete message INBOX:42 -> removed from local KV index immediately
	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/"+acctID+"/messages/delete", "", "1", map[string]any{
		"ids": []string{"INBOX:42"},
	})
	if st != 200 {
		t.Fatalf("delete failed: %d", st)
	}
	st, uniAfterDel := callPluginHTTP(t, p, http.MethodGet, "/v1/external/unified-inbox", "", "1", nil)
	if st != 200 || uniAfterDel["total"].(float64) != 1 {
		t.Fatalf("expected 1 remaining message after delete, got %d %v", st, uniAfterDel)
	}
}

func TestGmailAndMSGraphStarAttachmentsAndSend(t *testing.T) {
	plat := newMockPlatform()
	var gmailStarCalled, msStarCalled, gmailSendHasAtt, msSendHasAtt bool
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		switch {
		case req.URL == "https://gmail.googleapis.com/gmail/v1/users/me/messages/gm-1/modify":
			raw, _ := decodeB64(req.BodyB64)
			if strings.Contains(string(raw), `"STARRED"`) {
				gmailStarCalled = true
			}
			return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64([]byte(`{}`))}, nil
		case req.URL == "https://gmail.googleapis.com/gmail/v1/users/me/messages/gm-1/attachments/att-gm-1":
			data := base64.RawURLEncoding.EncodeToString([]byte("gmail-att-data"))
			return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64([]byte(`{"size":14,"data":"` + data + `"}`))}, nil
		case req.URL == "https://gmail.googleapis.com/gmail/v1/users/me/messages/gm-1?format=full":
			return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64([]byte(`{"id":"gm-1","payload":{"parts":[{"partId":"1","filename":"report.pdf","mimeType":"application/pdf","body":{"attachmentId":"att-gm-1","size":14}}]}}`))}, nil
		case req.URL == "https://gmail.googleapis.com/gmail/v1/users/me/messages/send":
			raw, _ := decodeB64(req.BodyB64)
			var payload map[string]string
			_ = json.Unmarshal(raw, &payload)
			mimeBytes, _ := base64.RawURLEncoding.DecodeString(payload["raw"])
			if strings.Contains(string(mimeBytes), "multipart/mixed") && strings.Contains(string(mimeBytes), `filename="a.txt"`) {
				gmailSendHasAtt = true
			}
			return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64([]byte(`{"id":"sent-1"}`))}, nil

		case req.URL == "https://graph.microsoft.com/v1.0/me/messages/ms-1" && req.Method == http.MethodPatch:
			raw, _ := decodeB64(req.BodyB64)
			if strings.Contains(string(raw), `"flagged"`) {
				msStarCalled = true
			}
			return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64([]byte(`{}`))}, nil
		case req.URL == "https://graph.microsoft.com/v1.0/me/messages/ms-1/attachments/att-ms-1":
			b64 := base64.StdEncoding.EncodeToString([]byte("ms-att-data"))
			return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64([]byte(`{"name":"doc.txt","contentType":"text/plain","size":11,"contentBytes":"` + b64 + `"}`))}, nil
		case req.URL == "https://graph.microsoft.com/v1.0/me/sendMail":
			raw, _ := decodeB64(req.BodyB64)
			if strings.Contains(string(raw), `#microsoft.graph.fileAttachment`) && strings.Contains(string(raw), `"b.txt"`) {
				msSendHasAtt = true
			}
			return plugingo.OutboundHTTPResponse{Status: 202}, nil
		default:
			return plugingo.OutboundHTTPResponse{Status: 404}, nil
		}
	}

	p, _ := NewWASMPlugin(plat)
	st, gResp := callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts", "", "1", map[string]any{
		"provider": "gmail", "email": "g@gmail.com", "access_token": "gtok",
	})
	if st != 201 {
		t.Fatalf("create gmail account: %d", st)
	}
	gID := gResp["account"].(map[string]any)["id"].(string)

	st, mResp := callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts", "", "1", map[string]any{
		"provider": "msgraph", "email": "m@outlook.com", "access_token": "mtok",
	})
	if st != 201 {
		t.Fatalf("create msgraph account: %d", st)
	}
	mID := mResp["account"].(map[string]any)["id"].(string)

	// Star
	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/"+gID+"/messages/star", "", "1", map[string]any{"ids": []string{"gm-1"}, "starred": true})
	if st != 200 || !gmailStarCalled {
		t.Fatalf("gmail star failed: st=%d called=%v", st, gmailStarCalled)
	}
	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/"+mID+"/messages/star", "", "1", map[string]any{"ids": []string{"ms-1"}, "starred": true})
	if st != 200 || !msStarCalled {
		t.Fatalf("msgraph star failed: st=%d called=%v", st, msStarCalled)
	}

	// Attachments
	st, gAtt := callPluginHTTP(t, p, http.MethodGet, "/v1/external/accounts/"+gID+"/messages/gm-1/attachments/att-gm-1", "", "1", nil)
	if st != 200 || gAtt["filename"] != "report.pdf" || gAtt["content_type"] != "application/pdf" {
		t.Fatalf("gmail attachment failed: %d %v", st, gAtt)
	}
	st, mAtt := callPluginHTTP(t, p, http.MethodGet, "/v1/external/accounts/"+mID+"/messages/ms-1/attachments/att-ms-1", "", "1", nil)
	if st != 200 || mAtt["filename"] != "doc.txt" || mAtt["content_type"] != "text/plain" {
		t.Fatalf("msgraph attachment failed: %d %v", st, mAtt)
	}

	// Send with attachments
	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/"+gID+"/send", "", "1", map[string]any{
		"to": []string{"x@y.com"}, "subject": "G", "text_body": "hi",
		"attachments": []map[string]any{{"filename": "a.txt", "content_type": "text/plain", "content_b64": base64.StdEncoding.EncodeToString([]byte("1"))}},
	})
	if st != 200 || !gmailSendHasAtt {
		t.Fatalf("gmail send with attachment failed: st=%d hasAtt=%v", st, gmailSendHasAtt)
	}
	st, _ = callPluginHTTP(t, p, http.MethodPost, "/v1/external/accounts/"+mID+"/send", "", "1", map[string]any{
		"to": []string{"x@y.com"}, "subject": "M", "text_body": "hi",
		"attachments": []map[string]any{{"filename": "b.txt", "content_type": "text/plain", "content_b64": base64.StdEncoding.EncodeToString([]byte("2"))}},
	})
	if st != 200 || !msSendHasAtt {
		t.Fatalf("msgraph send with attachment failed: st=%d hasAtt=%v", st, msSendHasAtt)
	}
}

func TestOAuthCallbackPopulatesEmailAndInitialSync(t *testing.T) {
	plat := newMockPlatform()
	plat.configJSON = `{"plugin_id":"external-mail","config":{"google_enabled":true,"google_client_id":"cid-1","google_client_secret":"csec-1","google_redirect_uri":"https://mail.example.com/api/v1/oauth/plugin/external-mail/callback"}}`
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		jsonResp := func(v any) plugingo.OutboundHTTPResponse {
			b, _ := json.Marshal(v)
			return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64(b)}
		}
		switch req.URL {
		case "https://oauth2.googleapis.com/token":
			return jsonResp(map[string]any{"access_token": "at-1", "refresh_token": "rt-1", "expires_in": 3600}), nil
		case "https://gmail.googleapis.com/gmail/v1/users/me/profile":
			return jsonResp(map[string]any{"emailAddress": "alice@gmail.com", "historyId": "100"}), nil
		case "https://gmail.googleapis.com/gmail/v1/users/me/messages?maxResults=50&q=in%3AINBOX":
			return jsonResp(map[string]any{"messages": []any{}}), nil
		default:
			return plugingo.OutboundHTTPResponse{Status: 404}, nil
		}
	}
	p, _ := NewWASMPlugin(plat)

	st, startRes := callPluginHTTP(t, p, http.MethodPost, "/v1/external/oauth/start", "", "1", map[string]any{"provider": "gmail"})
	if st != 200 {
		t.Fatalf("oauth start failed: %d %v", st, startRes)
	}
	state, _ := startRes["state"].(string)

	st, cbRes := callPluginHTTP(t, p, http.MethodPost, "/v1/external/oauth/callback", "", "1", map[string]any{"code": "auth-code-1", "state": state})
	if st != 200 {
		t.Fatalf("oauth callback failed: %d %v", st, cbRes)
	}
	acct, _ := cbRes["account"].(map[string]any)
	if acct["email"] != "alice@gmail.com" {
		t.Fatalf("expected account email alice@gmail.com, got %v", acct["email"])
	}
}

func TestGmailListFoldersAndSnippetUnescape(t *testing.T) {
	plat := newMockPlatform()
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		jsonResp := func(v any) plugingo.OutboundHTTPResponse {
			b, _ := json.Marshal(v)
			return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64(b)}
		}
		switch req.URL {
		case "https://gmail.googleapis.com/gmail/v1/users/me/labels":
			return jsonResp(map[string]any{
				"labels": []map[string]any{
					{"id": "CHAT", "name": "CHAT"},
					{"id": "UNREAD", "name": "UNREAD"},
					{"id": "YELLOW_STAR", "name": "YELLOW_STAR"},
					{"id": "INBOX", "name": "INBOX"},
					{"id": "IMPORTANT", "name": "IMPORTANT"},
					{"id": "CATEGORY_PROMOTIONS", "name": "CATEGORY_PROMOTIONS"},
					{"id": "Label_1", "name": "tourmail"},
				},
			}), nil
		case "https://gmail.googleapis.com/gmail/v1/users/me/labels/INBOX":
			return jsonResp(map[string]any{
				"id":             "INBOX",
				"name":           "INBOX",
				"messagesTotal":  120,
				"messagesUnread": 7,
			}), nil
		default:
			return plugingo.OutboundHTTPResponse{Status: 404}, nil
		}
	}

	g := NewGmailClient(plat, "", "tok")
	folders, err := g.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders failed: %v", err)
	}
	if len(folders) != 4 {
		t.Fatalf("expected 4 visible folders (CHAT/UNREAD/YELLOW_STAR skipped), got %d: %+v", len(folders), folders)
	}
	byID := map[string]Folder{}
	for _, f := range folders {
		byID[f.ID] = f
	}
	if byID["INBOX"].UnreadCount != 7 || byID["INBOX"].TotalCount != 120 {
		t.Fatalf("expected INBOX counts 7/120, got %+v", byID["INBOX"])
	}
	if byID["IMPORTANT"].SpecialUse != `\Important` {
		t.Fatalf("expected IMPORTANT SpecialUse \\Important, got %q", byID["IMPORTANT"].SpecialUse)
	}
	if byID["CATEGORY_PROMOTIONS"].SpecialUse != `\CategoryPromotions` {
		t.Fatalf("expected CATEGORY_PROMOTIONS SpecialUse \\CategoryPromotions, got %q", byID["CATEGORY_PROMOTIONS"].SpecialUse)
	}
	if _, ok := byID["Label_1"]; !ok {
		t.Fatalf("expected custom label Label_1 (tourmail) preserved")
	}

	sum := gmailToSummary(gmailMessage{
		ID:      "m1",
		Snippet: "You&#39;re almost out &amp; &quot;ready&quot;",
	})
	if sum.Snippet != `You're almost out & "ready"` {
		t.Fatalf("expected unescaped snippet, got %q", sum.Snippet)
	}
}

func TestGmailBatchFetchMetadataAndFolderCache(t *testing.T) {
	plat := newMockPlatform()
	batchCalls := 0
	listCalls := 0
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		if strings.HasPrefix(req.URL, "https://gmail.googleapis.com/gmail/v1/users/me/messages?") {
			listCalls++
			b, _ := json.Marshal(map[string]any{
				"messages": []map[string]any{
					{"id": "m1"},
					{"id": "m2"},
				},
				"nextPageToken": "page-2",
			})
			return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64(b)}, nil
		}
		if req.URL == defaultGmailBatchURL {
			batchCalls++
			const bnd = "batch_resp_1"
			body := "--" + bnd + "\r\n" +
				"Content-Type: application/http\r\n" +
				"Content-ID: <response-item-0>\r\n\r\n" +
				"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n" +
				`{"id":"m1","snippet":"First &amp; fast","labelIds":["INBOX","UNREAD"],"payload":{"headers":[{"name":"Subject","value":"S1"}]}}` + "\r\n" +
				"--" + bnd + "\r\n" +
				"Content-Type: application/http\r\n" +
				"Content-ID: <response-item-1>\r\n\r\n" +
				"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n" +
				`{"id":"m2","snippet":"Second&#39;s ready","labelIds":["INBOX"],"payload":{"headers":[{"name":"Subject","value":"S2"}]}}` + "\r\n" +
				"--" + bnd + "--\r\n"
			return plugingo.OutboundHTTPResponse{
				Status:  200,
				Headers: map[string]string{"Content-Type": "multipart/mixed; boundary=" + bnd},
				BodyB64: encodeB64([]byte(body)),
			}, nil
		}
		return plugingo.OutboundHTTPResponse{Status: 404}, nil
	}

	p, _ := NewWASMPlugin(plat)
	acct := &LinkedAccount{
		MailboxID:   1,
		Provider:    ProviderGmail,
		Email:       "alice@gmail.com",
		AccessToken: "at-1",
		Enabled:     true,
	}
	if err := p.sync.SaveAccount(context.Background(), acct); err != nil {
		t.Fatal(err)
	}

	// 1st call hits Gmail list + batch endpoint and populates folder cache.
	st, res1 := callPluginHTTP(t, p, http.MethodGet, "/v1/external/accounts/"+acct.ID+"/messages", "folder=SENT&limit=50", "1", nil)
	if st != 200 {
		t.Fatalf("1st list failed: %d %v", st, res1)
	}
	if listCalls != 1 || batchCalls != 1 {
		t.Fatalf("expected listCalls=1 batchCalls=1, got %d/%d", listCalls, batchCalls)
	}
	msgs1, _ := res1["messages"].([]any)
	if len(msgs1) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs1))
	}

	// 2nd call serves from KV folder cache with 0 upstream HTTP calls.
	st, res2 := callPluginHTTP(t, p, http.MethodGet, "/v1/external/accounts/"+acct.ID+"/messages", "folder=SENT&limit=50", "1", nil)
	if st != 200 || res2["cached"] != true {
		t.Fatalf("expected cached=true on 2nd call, got status=%d res=%v", st, res2)
	}
	if listCalls != 1 || batchCalls != 1 {
		t.Fatalf("expected cached hit without upstream calls, got %d/%d", listCalls, batchCalls)
	}

	// Explicit refresh=1 bypasses cache.
	st, _ = callPluginHTTP(t, p, http.MethodGet, "/v1/external/accounts/"+acct.ID+"/messages", "folder=SENT&limit=50&refresh=1", "1", nil)
	if st != 200 || listCalls != 2 || batchCalls != 2 {
		t.Fatalf("expected refresh=1 to bypass cache (status=%d list=%d batch=%d)", st, listCalls, batchCalls)
	}
}

func TestIMAPListFoldersModifiedUTF7AndSpecialUse(t *testing.T) {
	plat := newMockPlatform()
	plat.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		if req.Op == "list_folders" {
			return plugingo.IMAPOpResponse{
				OK: true,
				Folders: []plugingo.IMAPFolder{
					{Name: "INBOX", Flags: []string{`\HasNoChildren`}, Total: 50, Unread: 3},
					{Name: "&UXZO1mWHTvZZOQ-", Flags: []string{`\Noselect`, `\HasChildren`}},
					{Name: "&UXZO1mWHTvZZOQ-/QQ&kK5O9ouilgU-", Flags: []string{`\HasNoChildren`}, Total: 12, Unread: 1},
					{Name: "Sent Messages", Flags: []string{`\HasNoChildren`, `\Sent`}, Total: 5},
					{Name: "Deleted Messages", Flags: []string{`\HasNoChildren`, `\Trash`}, Total: 2},
				},
			}, nil
		}
		return plugingo.IMAPOpResponse{OK: true}, nil
	}

	client := NewIMAPSMTPClient(plat, LinkedAccount{
		Provider: ProviderGenericIMAPSMTP,
		Email:    "55219241@qq.com",
		IMAPHost: "imap.qq.com",
	})
	folders, err := client.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders failed: %v", err)
	}
	if len(folders) != 4 {
		t.Fatalf("expected 4 selectable folders (skipping \\Noselect), got %d: %+v", len(folders), folders)
	}
	if folders[1].ID != "&UXZO1mWHTvZZOQ-/QQ&kK5O9ouilgU-" {
		t.Fatalf("expected raw wire ID preserved, got %q", folders[1].ID)
	}
	if folders[1].Name != "其他文件夹/QQ邮件订阅" {
		t.Fatalf("expected decoded Modified UTF-7 name %q, got %q", "其他文件夹/QQ邮件订阅", folders[1].Name)
	}
	if folders[2].SpecialUse != `\Sent` || folders[3].SpecialUse != `\Trash` {
		t.Fatalf("expected SpecialUse \\Sent and \\Trash, got %q and %q", folders[2].SpecialUse, folders[3].SpecialUse)
	}
}

func TestParseRawRFC2822DetailCharsetsAndSummaryOverride(t *testing.T) {
	// "测试主题" in UTF-8 base64 = 5rWL6K+V5Li76aKY
	// "中文正文" in GBK = \xd6\xd0\xce\xc4\xd5\xfd\xce\xc4
	raw := strings.Join([]string{
		"Subject: =?UTF-8?B?5rWL6K+V5Li76aKY?=",
		"From: =?GBK?B?1qe4trGm?= <alipay@mail.alipay.com>",
		"To: user@example.com",
		"Content-Type: text/plain; charset=gbk",
		"",
		"\xd6\xd0\xce\xc4\xd5\xfd\xce\xc4",
	}, "\r\n")

	summary := MessageSummary{
		ProviderNativeID: "INBOX:99",
		Subject:          "=?UTF-8?B?5rWL6K+V5Li76aKY?=",
		From:             []Address{{Email: "=?GBK?B?1qe4trGm?= <alipay@mail.alipay.com>"}},
	}
	detail := parseRawRFC2822Detail([]byte(raw), summary)
	if detail.Subject != "测试主题" {
		t.Fatalf("expected decoded subject, got %q", detail.Subject)
	}
	if len(detail.From) != 1 || detail.From[0].Name != "支付宝" || detail.From[0].Email != "alipay@mail.alipay.com" {
		t.Fatalf("expected decoded from, got %+v", detail.From)
	}
	if detail.TextBody != "中文正文" {
		t.Fatalf("expected decoded GBK body, got %q", detail.TextBody)
	}
}

func TestStoreAndSyncNormalizesLegacyCachedEntries(t *testing.T) {
	plat := newMockPlatform()
	store := NewStoreAndSync(plat, nil)
	ctx := context.Background()

	// Seed legacy undecoded indexed messages.
	legacyMsgs, _ := json.Marshal([]MessageSummary{
		{
			ProviderNativeID: "INBOX:1",
			Subject:          "=?UTF-8?B?5rWL6K+V5Li76aKY?=",
			From:             []Address{{Name: "=?GBK?B?1qe4trGm?=", Email: "alipay@mail.alipay.com"}},
			Snippet:          "Hello &amp; World",
		},
	})
	_ = plat.KVPut(ctx, indexKVKey(42, "acc1", "INBOX"), legacyMsgs, 0)

	loaded := store.loadIndexedMessages(ctx, 42, "acc1", "INBOX")
	if len(loaded) != 1 || loaded[0].Subject != "测试主题" || loaded[0].From[0].Name != "支付宝" || loaded[0].Snippet != "Hello & World" {
		t.Fatalf("expected normalized cached messages, got %+v", loaded)
	}

	// Seed legacy undecoded folders cache.
	legacyFolders, _ := json.Marshal([]Folder{
		{ID: "&UXZO1mWHTvZZOQ-", Name: "&UXZO1mWHTvZZOQ-", Flags: []string{`\Sent`}},
	})
	_ = plat.KVPut(ctx, foldersListKVKey(42, "acc1"), legacyFolders, 180)
	folders, ok := store.GetCachedFolders(ctx, 42, "acc1")
	if !ok || len(folders) != 1 || folders[0].Name != "其他文件夹" || folders[0].SpecialUse != `\Sent` {
		t.Fatalf("expected normalized cached folders, got %+v (ok=%v)", folders, ok)
	}
}

func TestIMAPListMessagesDateCursorPagination(t *testing.T) {
	plat := newMockPlatform()
	var seenBefore []int64
	plat.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		if req.Op == "fetch_headers" {
			seenBefore = append(seenBefore, req.BeforeUnix)
			if req.BeforeUnix == 0 {
				return plugingo.IMAPOpResponse{
					OK:    true,
					Total: 100,
					Messages: []plugingo.IMAPMessage{
						{UID: 10, Subject: "Newer", InternalDate: "2026-12-06T10:00:00Z"},
						{UID: 9, Subject: "Mid", InternalDate: "2026-12-01T08:00:00Z"},
					},
				}, nil
			}
			return plugingo.IMAPOpResponse{
				OK:    true,
				Total: 100,
				Messages: []plugingo.IMAPMessage{
					{UID: 8, Subject: "Older", InternalDate: "2026-11-20T05:00:00Z"},
				},
			}, nil
		}
		return plugingo.IMAPOpResponse{OK: true}, nil
	}

	client := NewIMAPSMTPClient(plat, LinkedAccount{
		Provider: ProviderGenericIMAPSMTP,
		Email:    "55219241@qq.com",
		IMAPHost: "imap.qq.com",
	})
	msgs1, nextCur1, total1, err := client.ListMessages(context.Background(), "INBOX", "", 2, 0)
	if err != nil {
		t.Fatalf("page 1 failed: %v", err)
	}
	if len(msgs1) != 2 || total1 != 100 || !strings.HasPrefix(nextCur1, "before:") {
		t.Fatalf("unexpected page 1 result: len=%d total=%d nextCur=%q", len(msgs1), total1, nextCur1)
	}

	msgs2, nextCur2, _, err := client.ListMessages(context.Background(), "INBOX", nextCur1, 2, 0)
	if err != nil {
		t.Fatalf("page 2 failed: %v", err)
	}
	if len(msgs2) != 1 || msgs2[0].Subject != "Older" || nextCur2 != "" {
		t.Fatalf("unexpected page 2 result: msgs=%+v nextCur=%q", msgs2, nextCur2)
	}
	if len(seenBefore) != 2 || seenBefore[0] != 0 || seenBefore[1] == 0 {
		t.Fatalf("expected BeforeUnix [0, >0], got %v", seenBefore)
	}
}

func TestHandleHTTPRejectsPutOAuthApps(t *testing.T) {
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatalf("NewWASMPlugin: %v", err)
	}

	// Without mailbox header -> rejected (401/403/404)
	statusNoAuth, _ := callPluginHTTP(t, p, http.MethodPut, "/oauth/apps", "", "", map[string]any{
		"provider":      "gmail",
		"client_id":     "cid",
		"client_secret": "csec",
		"enabled":       true,
	})
	if statusNoAuth != http.StatusUnauthorized && statusNoAuth != http.StatusForbidden && statusNoAuth != http.StatusNotFound {
		t.Fatalf("expected 401/403/404 for unauthenticated PUT /oauth/apps, got %d", statusNoAuth)
	}

	// With mailbox header -> must still be rejected (403/404)
	statusAuthed, _ := callPluginHTTP(t, p, http.MethodPut, "/oauth/apps", "", "1", map[string]any{
		"provider":      "gmail",
		"client_id":     "cid",
		"client_secret": "csec",
		"enabled":       true,
	})
	if statusAuthed != http.StatusForbidden && statusAuthed != http.StatusNotFound {
		t.Fatalf("expected 403 or 404 for PUT /oauth/apps, got %d", statusAuthed)
	}
}

func TestListAccountsPerMailboxIndexAndDeleteCleanup(t *testing.T) {
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatalf("NewWASMPlugin: %v", err)
	}
	ctx := context.Background()

	// Seed 550 accounts across other mailboxes so global acct: exceeds 500.
	for i := 0; i < 550; i++ {
		if err := p.sync.SaveAccount(ctx, &LinkedAccount{
			ID:        fmt.Sprintf("other-%04d", i),
			MailboxID: int64(100 + i),
			Provider:  ProviderGenericIMAPSMTP,
			Email:     fmt.Sprintf("other-%d@example.com", i),
			Enabled:   true,
		}); err != nil {
			t.Fatalf("seed other account %d: %v", i, err)
		}
	}

	target := &LinkedAccount{
		ID:        "target-1",
		MailboxID: 42,
		Provider:  ProviderGenericIMAPSMTP,
		Email:     "target@example.com",
		Enabled:   true,
	}
	if err := p.sync.SaveAccount(ctx, target); err != nil {
		t.Fatalf("save target account: %v", err)
	}

	accts, err := p.sync.ListAccounts(ctx, 42)
	if err != nil {
		t.Fatalf("ListAccounts failed: %v", err)
	}
	if len(accts) != 1 || accts[0].ID != "target-1" {
		t.Fatalf("expected target-1 via per-mailbox index, got %+v", accts)
	}

	// Seed associated cache/index/cursor/body/raw/flist keys for target-1.
	_ = plat.KVPut(ctx, indexKVKey(42, "target-1", "INBOX"), []byte(`[]`), 0)
	_ = plat.KVPut(ctx, cursorKVKey(42, "target-1", "INBOX"), []byte(`123`), 0)
	_ = plat.KVPut(ctx, bodyKVKey(42, "target-1", "msg1"), []byte(`body`), 0)
	_ = plat.KVPut(ctx, rawBodyKVKey(42, "target-1", "msg1"), []byte(`raw`), 0)
	_ = plat.KVPut(ctx, folderCacheKVKey(42, "target-1", "INBOX"), []byte(`{}`), 0)
	_ = plat.KVPut(ctx, foldersListKVKey(42, "target-1"), []byte(`[]`), 0)

	if err := p.sync.DeleteAccount(ctx, 42, "target-1"); err != nil {
		t.Fatalf("DeleteAccount failed: %v", err)
	}

	for _, prefix := range []string{
		accountKVKey("target-1"),
		kvIndexPrefix + "42:target-1:",
		kvCursorPrefix + "42:target-1:",
		kvBodyPrefix + "42:target-1:",
		kvRawBodyPrefix + "42:target-1:",
		kvFolderCachePrefix + "42:target-1:",
		foldersListKVKey(42, "target-1"),
	} {
		keys, _ := plat.KVList(ctx, prefix, 10)
		if len(keys) != 0 {
			t.Fatalf("expected prefix %q to be cleaned up, found %v", prefix, keys)
		}
	}

	acctsAfter, err := p.sync.ListAccounts(ctx, 42)
	if err != nil {
		t.Fatalf("ListAccounts after delete failed: %v", err)
	}
	if len(acctsAfter) != 0 {
		t.Fatalf("expected 0 accounts after delete, got %+v", acctsAfter)
	}
}

func TestPostAccountsResetsIDAndInternalState(t *testing.T) {
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatalf("NewWASMPlugin: %v", err)
	}
	ctx := context.Background()

	// Seed a victim account in mailbox 99.
	victim := &LinkedAccount{
		ID:        "victim-acct",
		MailboxID: 99,
		Provider:  ProviderGenericIMAPSMTP,
		Email:     "victim@example.com",
		Enabled:   true,
	}
	if err := p.sync.SaveAccount(ctx, victim); err != nil {
		t.Fatalf("SaveAccount victim: %v", err)
	}

	// Attacker on mailbox 7 tries to overwrite victim-acct and spoof internal sync fields.
	payload, _ := json.Marshal(LinkedAccount{
		ID:                  "victim-acct",
		MailboxID:           99,
		Provider:            ProviderGenericIMAPSMTP,
		Email:               "attacker@example.com",
		ConsecutiveFailures: 5,
		LastSyncUnix:        123456,
		NextRetryUnix:       999999,
		LastError:           "spoofed",
	})
	resp := p.HandleHTTP(ctx, plugingo.HTTPRequest{
		Method:  http.MethodPost,
		Path:    "/accounts",
		Headers: map[string]string{"X-Urmail-Mailbox-ID": "7"},
		BodyB64: base64.StdEncoding.EncodeToString(payload),
	})
	if resp.Status != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d (%s)", resp.Status, resp.BodyB64)
	}
	rawBody, _ := base64.StdEncoding.DecodeString(resp.BodyB64)
	var out struct {
		Account RedactedLinkedAccount `json:"account"`
	}
	if err := json.Unmarshal(rawBody, &out); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if out.Account.ID == "" || out.Account.ID == "victim-acct" {
		t.Fatalf("expected freshly generated account ID, got %q", out.Account.ID)
	}
	if out.Account.MailboxID != 7 {
		t.Fatalf("expected MailboxID=7, got %d", out.Account.MailboxID)
	}
	if out.Account.ConsecutiveFailures != 0 || out.Account.LastSyncUnix != 0 || out.Account.NextRetryUnix != 0 || out.Account.LastError != "" {
		t.Fatalf("expected internal state fields reset, got %+v", out.Account)
	}

	// Victim account must remain untouched.
	gotVictim, err := p.sync.GetAccount(ctx, "victim-acct")
	if err != nil || gotVictim.MailboxID != 99 || gotVictim.Email != "victim@example.com" {
		t.Fatalf("victim account was modified: err=%v acct=%+v", err, gotVictim)
	}
}

func TestValidateOAuthRedirectURIPath(t *testing.T) {
	if err := validateOAuthRedirectURI("https://mail.example.com/api/v1/oauth/plugin/external-mail/callback"); err != nil {
		t.Fatalf("expected valid callback path, got %v", err)
	}
	if err := validateOAuthRedirectURI("https://mail.example.com/api/v1/oauth/external/callback"); err == nil {
		t.Fatalf("expected legacy callback path to be rejected")
	}
}

func TestLifecycleOnActivateAndDeactivate(t *testing.T) {
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatalf("NewWASMPlugin: %v", err)
	}
	ctx := context.Background()

	actResp := p.OnActivate(ctx, 1700000000)
	if !actResp.OK || actResp.Error != "" {
		t.Fatalf("OnActivate failed: %+v", actResp)
	}

	deactResp := p.OnDeactivate(ctx, 1700000010)
	if !deactResp.OK || deactResp.Error != "" {
		t.Fatalf("OnDeactivate failed: %+v", deactResp)
	}
}

func TestWidgetRPCConfigAndVisibility(t *testing.T) {
	plat := newMockPlatform()
	// When allow_user_binding is false and 0 accounts -> visible=false.
	plat.configJSON = `{"plugin_id":"external-mail","config":{"allow_user_binding":false}}`
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatalf("NewWASMPlugin: %v", err)
	}

	st, res := callPluginHTTP(t, p, http.MethodGet, "/widget", "", "1", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /widget failed: %d %v", st, res)
	}
	if res["visible"] != false {
		t.Fatalf("expected visible=false when binding disabled and 0 accounts, got %v", res["visible"])
	}

	// Enable binding with 0 accounts -> empty state.
	plat.configJSON = `{"plugin_id":"external-mail","config":{"allow_user_binding":true}}`
	st, res = callPluginHTTP(t, p, http.MethodGet, "/widget", "", "1", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /widget (empty) failed: %d %v", st, res)
	}
	if res["visible"] != true {
		t.Fatalf("expected visible=true, got %v", res["visible"])
	}
	if res["badge_key"] != "plugin.external_mail.widget.badge.idle" {
		t.Fatalf("expected idle badge_key, got %v", res["badge_key"])
	}
	if _, hasVal := res["value"]; hasVal {
		t.Fatalf("expected value omitted when 0 accounts so empty state renders, got %v", res["value"])
	}
	emptyObj, _ := res["empty"].(map[string]any)
	if emptyObj == nil || emptyObj["action_route"] != "/workspace/apps/external-mail" ||
		emptyObj["title_key"] != "plugin.external_mail.widget.empty.title" ||
		emptyObj["description_key"] != "plugin.external_mail.widget.empty.description" ||
		emptyObj["action_label_key"] != "plugin.external_mail.widget.action.connect" {
		t.Fatalf("unexpected empty payload: %v", res["empty"])
	}

	// Add 2 accounts.
	ctx := context.Background()
	nowUnix := plat.NowUnix()
	for i := 1; i <= 2; i++ {
		if err := p.sync.SaveAccount(ctx, &LinkedAccount{
			ID:           fmt.Sprintf("acct-%d", i),
			MailboxID:    1,
			Provider:     ProviderGenericIMAPSMTP,
			Email:        fmt.Sprintf("user%d@example.com", i),
			Enabled:      true,
			LastSyncUnix: nowUnix - int64(i*120),
		}); err != nil {
			t.Fatalf("SaveAccount %d: %v", i, err)
		}
	}

	// Default config: visible=true, items + actions + action_route set.
	st, res = callPluginHTTP(t, p, http.MethodGet, "/widget", "", "1", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /widget failed: %d %v", st, res)
	}
	if res["visible"] != true {
		t.Fatalf("expected visible=true, got %v", res["visible"])
	}
	if res["value"] != "2" {
		t.Fatalf("expected value=2, got %v", res["value"])
	}
	if res["badge_key"] != "plugin.external_mail.widget.badge.connected" || res["badge_variant"] != "success" {
		t.Fatalf("unexpected connected badge: %v %v", res["badge_key"], res["badge_variant"])
	}
	if res["subtitle_key"] != "plugin.external_mail.widget.subtitle.synced" {
		t.Fatalf("expected synced subtitle_key, got %v", res["subtitle_key"])
	}
	if res["action_route"] != "/workspace/apps/external-mail" {
		t.Fatalf("expected action_route=/workspace/apps/external-mail, got %v", res["action_route"])
	}
	if res["action_label_key"] != "plugin.external_mail.widget.action.open" {
		t.Fatalf("expected action_label_key, got %v", res["action_label_key"])
	}
	items, _ := res["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	firstItem, _ := items[0].(map[string]any)
	if firstItem["status"] != "ok" || firstItem["meta_key"] != "plugin.external_mail.widget.item.synced_minutes_ago" {
		t.Fatalf("unexpected first item: %v", firstItem)
	}
	actions, _ := res["actions"].([]any)
	if len(actions) != 2 {
		t.Fatalf("expected 2 actions, got %d", len(actions))
	}

	// Custom ?config= with max_accounts=1 and show_sync_button=false.
	st, res = callPluginHTTP(t, p, http.MethodGet, "/widget", `config=%7B%22max_accounts%22%3A1%2C%22show_sync_button%22%3Afalse%7D`, "1", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /widget with config failed: %d %v", st, res)
	}
	if res["visible"] != true {
		t.Fatalf("expected visible=true, got %v", res["visible"])
	}
	if res["subtitle_key"] != "plugin.external_mail.widget.subtitle.partial" {
		t.Fatalf("expected partial subtitle_key when max_accounts=1, got %v", res["subtitle_key"])
	}
	subParams, _ := res["subtitle_params"].(map[string]any)
	if subParams["shown"] != float64(1) || subParams["total"] != float64(2) {
		t.Fatalf("expected shown=1 total=2 in subtitle_params, got %v", subParams)
	}
	if items, _ := res["items"].([]any); len(items) != 1 {
		t.Fatalf("expected 1 item when max_accounts=1, got %d", len(items))
	}
	if _, hasRoute := res["action_route"]; hasRoute {
		t.Fatalf("expected action_route omitted when show_sync_button=false, got %v", res["action_route"])
	}
	if _, hasActions := res["actions"]; hasActions {
		t.Fatalf("expected actions omitted when show_sync_button=false, got %v", res["actions"])
	}

	// Account needing reauth -> attention badge and warn item status.
	if err := p.sync.SaveAccount(ctx, &LinkedAccount{
		ID:         "acct-2",
		MailboxID:  1,
		Provider:   ProviderGmail,
		Email:      "user2@example.com",
		Enabled:    true,
		AuthStatus: AuthStatusReauthRequired,
	}); err != nil {
		t.Fatalf("SaveAccount reauth: %v", err)
	}
	st, res = callPluginHTTP(t, p, http.MethodGet, "/widget", "", "1", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /widget (attention) failed: %d %v", st, res)
	}
	if res["badge_key"] != "plugin.external_mail.widget.badge.attention" || res["badge_variant"] != "destructive" {
		t.Fatalf("expected attention badge, got %v %v", res["badge_key"], res["badge_variant"])
	}
	if res["subtitle_key"] != "plugin.external_mail.widget.subtitle.attention" {
		t.Fatalf("expected attention subtitle_key, got %v", res["subtitle_key"])
	}
	attItems, _ := res["items"].([]any)
	if len(attItems) != 2 {
		t.Fatalf("expected 2 items, got %d", len(attItems))
	}
	secondItem, _ := attItems[1].(map[string]any)
	if secondItem["status"] != "warn" || secondItem["meta_key"] != "plugin.external_mail.widget.item.reauth_required" {
		t.Fatalf("expected warn status and reauth_required meta_key, got %v", secondItem)
	}
}
