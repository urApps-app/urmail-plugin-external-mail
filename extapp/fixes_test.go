package extapp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

func TestBuildRFC2822BccRandomBoundaryAndWrappedBase64(t *testing.T) {
	longText := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 10)
	req := SendMessageRequest{
		To:       []string{"to@example.com"},
		Cc:       []string{"cc@example.com"},
		Bcc:      []string{"bcc@example.com"},
		Subject:  "Test",
		TextBody: longText,
		HTMLBody: "<p>" + longText + "</p>",
	}

	gmailRaw := string(buildRFC2822Message("me@example.com", req, true))
	if !strings.Contains(gmailRaw, "Bcc: bcc@example.com\r\n") {
		t.Fatalf("expected Bcc header for Gmail raw RFC2822")
	}
	smtpRaw := string(buildRFC2822Message("me@example.com", req, false))
	if strings.Contains(smtpRaw, "Bcc:") {
		t.Fatalf("SMTP raw RFC2822 must not leak Bcc header")
	}

	// Boundaries must be randomized across builds.
	raw2 := string(buildRFC2822Message("me@example.com", req, true))
	if gmailRaw == raw2 {
		t.Fatalf("expected unique MIME boundary per message")
	}

	// Base64 body lines must be wrapped to <=76 chars.
	for _, line := range strings.Split(gmailRaw, "\r\n") {
		if strings.HasPrefix(line, "Content-") || strings.HasPrefix(line, "Subject:") || strings.HasPrefix(line, "--") || strings.Contains(line, ":") {
			continue
		}
		if len(line) > 76 {
			t.Fatalf("base64 line exceeds 76 chars (%d): %q", len(line), line)
		}
	}
}

func TestMSGraphSendBccInReplyToAndSearchOmitsOrderBy(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	var capturedSearchURL string
	var capturedSendBody map[string]any
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		if strings.Contains(req.URL, "/messages?") {
			capturedSearchURL = req.URL
			return plugingo.OutboundHTTPResponse{
				Status:  200,
				BodyB64: encodeB64([]byte(`{"value":[]}`)),
			}, nil
		}
		if strings.HasSuffix(req.URL, "/me/sendMail") {
			raw, _ := decodeB64(req.BodyB64)
			_ = json.Unmarshal(raw, &capturedSendBody)
			return plugingo.OutboundHTTPResponse{Status: 202}, nil
		}
		return plugingo.OutboundHTTPResponse{Status: 404}, nil
	}

	mc := NewMSGraphClient(plat, "", "tok")
	if _, _, err := mc.ListMessages(ctx, "Inbox", "invoice", "", 10); err != nil {
		t.Fatalf("ListMessages search: %v", err)
	}
	if strings.Contains(capturedSearchURL, "orderby") {
		t.Fatalf("MSGraph search must omit $orderby, got %s", capturedSearchURL)
	}
	if !strings.Contains(capturedSearchURL, "%24search=") && !strings.Contains(capturedSearchURL, "$search=") {
		t.Fatalf("MSGraph search missing $search param: %s", capturedSearchURL)
	}

	err := mc.SendMessage(ctx, SendMessageRequest{
		To:        []string{"a@example.com"},
		Bcc:       []string{"secret@example.com"},
		Subject:   "Re: Hi",
		TextBody:  "Reply",
		InReplyTo: "<orig@example.com>",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	msgObj := capturedSendBody["message"].(map[string]any)
	bccList, _ := msgObj["bccRecipients"].([]any)
	if len(bccList) != 1 {
		t.Fatalf("expected 1 bccRecipient, got %v", msgObj["bccRecipients"])
	}
	hdrs, _ := msgObj["internetMessageHeaders"].([]any)
	if len(hdrs) != 1 {
		t.Fatalf("expected In-Reply-To internetMessageHeaders, got %v", msgObj["internetMessageHeaders"])
	}
}

func TestGmailSyncDeltaLabelIDPaginationLabelsAnd404Fallback(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	var seenHistoryURLs []string
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, "/users/me/history?"):
			seenHistoryURLs = append(seenHistoryURLs, req.URL)
			if strings.Contains(req.URL, "startHistoryId=expired") {
				return plugingo.OutboundHTTPResponse{Status: 404, BodyB64: encodeB64([]byte(`{"error":{"code":404}}`))}, nil
			}
			if !strings.Contains(req.URL, "pageToken=p2") {
				return plugingo.OutboundHTTPResponse{
					Status: 200,
					BodyB64: encodeB64([]byte(`{
						"history": [
							{"labelsAdded": [{"message": {"id": "m-star"}, "labelIds": ["STARRED"]}]},
							{"labelsRemoved": [{"message": {"id": "m-archived"}, "labelIds": ["INBOX"]}]}
						],
						"historyId": "200",
						"nextPageToken": "p2"
					}`)),
				}, nil
			}
			return plugingo.OutboundHTTPResponse{
				Status: 200,
				BodyB64: encodeB64([]byte(`{
					"history": [
						{"messagesAdded": [{"message": {"id": "m-new"}}]}
					],
					"historyId": "205"
				}`)),
			}, nil
		case strings.Contains(req.URL, "/users/me/messages?"):
			if !strings.Contains(req.URL, "after%3A") {
				t.Errorf("expected after: sync_window_days query on initial sync, got %s", req.URL)
			}
			return plugingo.OutboundHTTPResponse{
				Status:  200,
				BodyB64: encodeB64([]byte(`{"messages":[{"id":"m-fresh"}]}`)),
			}, nil
		case strings.Contains(req.URL, "/users/me/messages/"):
			id := "m-new"
			if strings.Contains(req.URL, "m-star") {
				id = "m-star"
			} else if strings.Contains(req.URL, "m-fresh") {
				id = "m-fresh"
			}
			return plugingo.OutboundHTTPResponse{
				Status:  200,
				BodyB64: encodeB64([]byte(`{"id":"` + id + `","labelIds":["INBOX"],"snippet":"ok"}`)),
			}, nil
		case strings.Contains(req.URL, "/users/me/profile"):
			return plugingo.OutboundHTTPResponse{
				Status:  200,
				BodyB64: encodeB64([]byte(`{"historyId":"999"}`)),
			}, nil
		default:
			return plugingo.OutboundHTTPResponse{Status: 404}, nil
		}
	}

	gc := NewGmailClient(plat, "", "tok")
	msgs, deleted, nextHist, fullResync, err := gc.SyncDelta(ctx, "INBOX", "100", 50, 1690000000)
	if err != nil {
		t.Fatalf("SyncDelta incremental: %v", err)
	}
	if fullResync || nextHist != "205" || len(msgs) != 2 || len(deleted) != 1 || deleted[0] != "m-archived" {
		t.Fatalf("unexpected delta result: msgs=%d deleted=%v nextHist=%s full=%v", len(msgs), deleted, nextHist, fullResync)
	}
	if len(seenHistoryURLs) != 2 || !strings.Contains(seenHistoryURLs[0], "labelId=INBOX") {
		t.Fatalf("expected 2 paginated history calls with labelId=INBOX, got %v", seenHistoryURLs)
	}

	// Expired startHistoryId (404) falls back to initial full resync.
	msgs, _, nextHist, fullResync, err = gc.SyncDelta(ctx, "INBOX", "expired", 50, 1690000000)
	if err != nil || !fullResync || nextHist != "999" || len(msgs) != 1 || msgs[0].ProviderNativeID != "m-fresh" {
		t.Fatalf("expected 404 full resync fallback, got msgs=%+v nextHist=%s full=%v err=%v", msgs, nextHist, fullResync, err)
	}
}

func TestOAuthReauthInPlaceStartBindingCheckTokenRefreshAndConfigPrecedence(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	plat.configJSON = `{"plugin_id":"external-mail","config":{"allow_user_binding":false,"max_accounts_per_mailbox":1,"google_enabled":true,"google_client_id":"cfg-cid","google_client_secret":"cfg-sec","google_redirect_uri":"https://mail.example.com/api/v1/oauth/plugin/external-mail/callback"}}`
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Admin config_schema takes precedence over legacy KV secret:oauth:app:gmail.
	legacyRaw, _ := json.Marshal(OAuthAppConfig{
		Provider:    ProviderGmail,
		ClientID:    "stale-kv-cid",
		RedirectURI: "https://old.example.com/api/v1/oauth/plugin/external-mail/callback",
		Enabled:     true,
	})
	_ = plat.KVPut(ctx, kvOAuthAppPrefix+ProviderGmail, legacyRaw, 0)
	appCfg, err := p.oauth.GetApp(ctx, ProviderGmail, p.loadConfig(ctx))
	if err != nil || appCfg.ClientID != "cfg-cid" {
		t.Fatalf("expected admin config_schema to override legacy KV, got %+v err=%v", appCfg, err)
	}

	// 2. POST /oauth/start enforces allow_user_binding.
	st, body := callPluginHTTP(t, p, http.MethodPost, "/oauth/start", "", "1", map[string]any{"provider": "gmail"})
	if st != http.StatusForbidden || body["message_key"] != "plugin.external_mail.error.binding_disabled" {
		t.Fatalf("expected 403 binding_disabled on /oauth/start, got %d %v", st, body)
	}

	// 3. Re-auth updates existing account in place even when max_accounts_per_mailbox=1 is full.
	plat.configJSON = `{"plugin_id":"external-mail","config":{"allow_user_binding":true,"max_accounts_per_mailbox":1,"google_enabled":true,"google_client_id":"cfg-cid","google_client_secret":"cfg-sec","google_redirect_uri":"https://mail.example.com/api/v1/oauth/plugin/external-mail/callback"}}`
	existing := LinkedAccount{
		ID:               "existing-gmail-1",
		MailboxID:        1,
		Provider:         ProviderGmail,
		Email:            "alice@gmail.com",
		Enabled:          true,
		AuthStatus:       AuthStatusReauthRequired,
		LastError:        "invalid_grant",
		AccessToken:      "old-tok",
		RefreshToken:     "old-ref",
		TokenExpiresUnix: plat.NowUnix() - 10,
	}
	if err := p.sync.SaveAccount(ctx, &existing); err != nil {
		t.Fatal(err)
	}

	// Start OAuth and complete callback for alice@gmail.com.
	st, startRes := callPluginHTTP(t, p, http.MethodPost, "/oauth/start", "", "1", map[string]any{"provider": "gmail"})
	if st != http.StatusOK {
		t.Fatalf("oauth/start failed: %d %v", st, startRes)
	}
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, "oauth2.googleapis.com/token"):
			return plugingo.OutboundHTTPResponse{
				Status:  200,
				BodyB64: encodeB64([]byte(`{"access_token":"new-tok","refresh_token":"new-ref","expires_in":3600}`)),
			}, nil
		case strings.Contains(req.URL, "/users/me/profile"):
			return plugingo.OutboundHTTPResponse{
				Status:  200,
				BodyB64: encodeB64([]byte(`{"emailAddress":"alice@gmail.com","historyId":"500"}`)),
			}, nil
		case strings.Contains(req.URL, "/users/me/history?"):
			return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64([]byte(`{"history":[],"historyId":"501"}`))}, nil
		case strings.Contains(req.URL, "/users/me/messages"):
			return plugingo.OutboundHTTPResponse{
				Status:  200,
				BodyB64: encodeB64([]byte(`{"messages":[]}`)),
			}, nil
		default:
			return plugingo.OutboundHTTPResponse{Status: 404}, nil
		}
	}
	st, cbRes := callPluginHTTP(t, p, http.MethodPost, "/oauth/callback", "", "1", map[string]any{
		"code":  "auth-code",
		"state": startRes["state"],
	})
	if st != http.StatusOK {
		t.Fatalf("oauth/callback re-auth failed: %d %v", st, cbRes)
	}
	acctObj := cbRes["account"].(map[string]any)
	if acctObj["id"] != "existing-gmail-1" || acctObj["auth_status"] != AuthStatusOK {
		t.Fatalf("expected in-place re-auth on existing-gmail-1, got %v", acctObj)
	}
	accts, _ := p.sync.ListAccounts(ctx, 1)
	if len(accts) != 1 || accts[0].AccessToken != "new-tok" {
		t.Fatalf("expected 1 updated account, got %+v", accts)
	}

	// 4. Token refresh failure on live read marks AuthStatus=reauth_required and returns 401.
	accts[0].TokenExpiresUnix = plat.NowUnix() - 10
	_ = p.sync.SaveAccount(ctx, &accts[0])
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		return plugingo.OutboundHTTPResponse{
			Status:  400,
			BodyB64: encodeB64([]byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)),
		}, nil
	}
	st, errBody := callPluginHTTP(t, p, http.MethodGet, "/accounts/existing-gmail-1/folders", "", "1", nil)
	if st != http.StatusUnauthorized || errBody["message_key"] != "plugin.external_mail.error.reauth_required" {
		t.Fatalf("expected 401 reauth_required on failed token refresh, got %d %v", st, errBody)
	}
	reloaded, _ := p.sync.GetAccount(ctx, "existing-gmail-1")
	if reloaded.AuthStatus != AuthStatusReauthRequired {
		t.Fatalf("expected AuthStatus=reauth_required persisted, got %q", reloaded.AuthStatus)
	}
}

func TestSourceForbiddenAndIMAPSyncWindowDays(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}

	// Disabled account -> OnSource returns SOURCE_FORBIDDEN.
	disabled := LinkedAccount{ID: "dis-1", MailboxID: 7, Provider: ProviderGenericIMAPSMTP, Email: "d@example.com", Enabled: false}
	_ = p.sync.SaveAccount(ctx, &disabled)
	res := p.OnSource(ctx, plugingo.ProviderRequest{
		Contract:  plugingo.ProviderMailSource,
		ID:        "external-mail",
		Operation: "folders",
		MailboxID: 7,
		Payload:   json.RawMessage(`{"account_id":"dis-1"}`),
	})
	if res.OK || res.Error != "SOURCE_FORBIDDEN" {
		t.Fatalf("expected SOURCE_FORBIDDEN for disabled account, got %+v", res)
	}

	// IMAP initial sync respects sync_window_days while advancing maxUID.
	now := time.Unix(plat.NowUnix(), 0).UTC()
	recent := now.Add(-2 * 24 * time.Hour)
	old := now.Add(-120 * 24 * time.Hour)
	plat.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		return plugingo.IMAPOpResponse{
			OK:          true,
			UIDValidity: 55,
			Messages: []plugingo.IMAPMessage{
				{UID: 10, Subject: "Old", Date: old.Format(time.RFC3339)},
				{UID: 20, Subject: "Recent", Date: recent.Format(time.RFC3339)},
			},
		}, nil
	}
	ic := NewIMAPSMTPClient(plat, LinkedAccount{Email: "i@example.com"})
	sinceUnix := plat.NowUnix() - 30*86400
	msgs, nextCur, _, err := ic.SyncDelta(ctx, "INBOX", SyncCursorState{}, 50, sinceUnix)
	if err != nil {
		t.Fatalf("IMAP SyncDelta: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Subject != "Recent" || nextCur.LastUID != 20 {
		t.Fatalf("expected only Recent message and LastUID=20, got msgs=%+v nextCur=%+v", msgs, nextCur)
	}
}
