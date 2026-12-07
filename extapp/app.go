package extapp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	plugingo "github.com/bushixiucai/urmail/sdk/plugin-go"
)

// WASMPlugin is the root application controller for the external-mail plugin.
type WASMPlugin struct {
	platform Platform
	oauth    *BYOOAuthManager
	sync     *StoreAndSync
}

// NewWASMPlugin constructs a WASMPlugin bound to platform.
func NewWASMPlugin(platform Platform) (*WASMPlugin, error) {
	oauth := NewBYOOAuthManager(platform)
	syncMgr := NewStoreAndSync(platform, oauth)
	return &WASMPlugin{
		platform: platform,
		oauth:    oauth,
		sync:     syncMgr,
	}, nil
}

func (p *WASMPlugin) loadConfig(ctx context.Context) PluginConfig {
	resp, err := p.platform.HostAPICall(ctx, plugingo.HostAPICallRequest{
		Method: http.MethodGet,
		Path:   "/api/plugin/v1/self/config",
	})
	if err != nil || resp.Status < 200 || resp.Status >= 300 {
		return PluginConfig{
			SyncIntervalSeconds: DefaultSyncIntervalSec,
			SyncWindowDays:      DefaultSyncWindowDays,
			BodyCacheTTLSeconds: DefaultBodyCacheTTLSec,
		}
	}
	raw, err := decodeB64(resp.BodyB64)
	if err != nil {
		return PluginConfig{}
	}
	var wrap struct {
		Config PluginConfig `json:"config"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return PluginConfig{}
	}
	return wrap.Config
}

// HandleHTTP dispatches incoming /_internal/call/external-mail HTTP requests.
func (p *WASMPlugin) HandleHTTP(ctx context.Context, req plugingo.HTTPRequest) plugingo.HTTPResponse {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	path := strings.TrimSpace(req.Path)
	query, _ := url.ParseQuery(req.Query)
	mailboxID := parseMailboxIDHeader(req.Headers)

	cfg := p.loadConfig(ctx)

	// Admin OAuth app endpoints (may be called without mailbox_id when admin configures BYO OAuth).
	switch {
	case method == http.MethodGet && path == "/v1/external/oauth/apps":
		var apps []OAuthAppConfig
		for _, prov := range []string{ProviderGmail, ProviderMSGraph} {
			if app, err := p.oauth.GetApp(ctx, prov, cfg); err == nil {
				cp := *app
				cp.ClientSecret = ""
				apps = append(apps, cp)
			}
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"apps": apps})

	case method == http.MethodPut && path == "/v1/external/oauth/apps":
		var body OAuthAppConfig
		if err := decodeReqJSON(req.BodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		saved, err := p.oauth.SaveApp(ctx, body)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"app": saved})
	}

	if mailboxID <= 0 {
		return jsonMarshalResponse(http.StatusUnauthorized, map[string]any{"error": "mailbox authorization required"})
	}

	switch {
	case method == http.MethodPost && path == "/v1/external/oauth/start":
		var body OAuthStartRequest
		if err := decodeReqJSON(req.BodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		res, err := p.oauth.StartAuth(ctx, mailboxID, cfg, body)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusOK, res)

	case method == http.MethodPost && path == "/v1/external/oauth/callback":
		var body OAuthCallbackRequest
		if err := decodeReqJSON(req.BodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		st, err := p.oauth.VerifyState(ctx, mailboxID, body.State)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		tok, err := p.oauth.ExchangeCode(ctx, cfg, st, body.Code)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": err.Error()})
		}
		acct := LinkedAccount{
			MailboxID:        mailboxID,
			Provider:         st.Provider,
			Enabled:          true,
			AccessToken:      tok.AccessToken,
			RefreshToken:     tok.RefreshToken,
			TokenExpiresUnix: p.platform.NowUnix() + tok.ExpiresIn,
		}
		if err := p.sync.SaveAccount(ctx, &acct); err != nil {
			return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"account": acct.Redact()})

	case method == http.MethodGet && path == "/v1/external/accounts":
		accts, err := p.sync.ListAccounts(ctx, mailboxID)
		if err != nil {
			return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": err.Error()})
		}
		redacted := make([]RedactedLinkedAccount, 0, len(accts))
		for _, a := range accts {
			redacted = append(redacted, a.Redact())
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"accounts": redacted})

	case method == http.MethodPost && path == "/v1/external/accounts":
		var acct LinkedAccount
		if err := decodeReqJSON(req.BodyB64, &acct); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		acct.MailboxID = mailboxID
		if acct.Provider == "" {
			acct.Provider = ProviderGenericIMAPSMTP
		}
		acct.Enabled = true
		if err := p.sync.SaveAccount(ctx, &acct); err != nil {
			return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusCreated, map[string]any{"account": acct.Redact()})

	case method == http.MethodGet && path == "/v1/external/unified-inbox":
		limit, _ := strconv.Atoi(query.Get("limit"))
		offset, _ := strconv.Atoi(query.Get("offset"))
		res, err := p.sync.UnifiedInbox(ctx, mailboxID, query.Get("folder"), query.Get("q"), limit, offset)
		if err != nil {
			return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusOK, res)
	}

	if strings.HasPrefix(path, "/v1/external/accounts/") {
		return p.handleAccountSubroute(ctx, method, path, query, mailboxID, cfg, req.BodyB64)
	}

	return jsonMarshalResponse(http.StatusNotFound, map[string]any{"error": "route not found"})
}

func (p *WASMPlugin) handleAccountSubroute(ctx context.Context, method, path string, query url.Values, mailboxID int64, cfg PluginConfig, bodyB64 string) plugingo.HTTPResponse {
	rest := strings.TrimPrefix(path, "/v1/external/accounts/")
	parts := strings.Split(rest, "/")
	acctID := parts[0]
	if acctID == "" {
		return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": "account id required"})
	}
	acct, err := p.sync.GetAccount(ctx, acctID)
	if err != nil || acct.MailboxID != mailboxID {
		return jsonMarshalResponse(http.StatusNotFound, map[string]any{"error": "account not found"})
	}
	_ = p.sync.ensureFreshToken(ctx, cfg, acct)

	if len(parts) == 1 && method == http.MethodDelete {
		if err := p.sync.DeleteAccount(ctx, mailboxID, acctID); err != nil {
			return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"ok": true})
	}

	sub := ""
	if len(parts) >= 2 {
		sub = parts[1]
	}

	switch {
	case method == http.MethodPost && sub == "sync":
		count, err := p.sync.SyncAccount(ctx, cfg, acct)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"ok": true, "synced": count})

	case method == http.MethodGet && sub == "folders":
		folders, err := p.listAccountFolders(ctx, acct)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"folders": folders})

	case method == http.MethodGet && sub == "messages" && len(parts) == 2:
		folder := query.Get("folder")
		q := query.Get("q")
		cursor := query.Get("cursor")
		limit, _ := strconv.Atoi(query.Get("limit"))
		offset, _ := strconv.Atoi(query.Get("offset"))
		msgs, nextCursor, total, err := p.listAccountMessages(ctx, acct, folder, q, cursor, limit, offset)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{
			"messages":    msgs,
			"next_cursor": nextCursor,
			"total":       total,
		})

	case method == http.MethodGet && sub == "messages" && len(parts) == 3:
		msgID, _ := url.PathUnescape(parts[2])
		if cached, ok := p.sync.GetCachedBody(ctx, acct.ID, msgID); ok {
			return jsonMarshalResponse(http.StatusOK, map[string]any{"message": cached, "cached": true})
		}
		detail, err := p.getAccountMessage(ctx, acct, msgID)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": err.Error()})
		}
		p.sync.PutCachedBody(ctx, cfg, acct.ID, msgID, detail)
		return jsonMarshalResponse(http.StatusOK, map[string]any{"message": detail, "cached": false})

	case method == http.MethodPost && sub == "messages" && len(parts) == 3 && parts[2] == "read":
		var body struct {
			IDs  []string `json:"ids"`
			Read bool     `json:"read"`
		}
		if err := decodeReqJSON(bodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		if err := p.markAccountRead(ctx, acct, body.IDs, body.Read); err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"ok": true})

	case method == http.MethodPost && sub == "messages" && len(parts) == 3 && parts[2] == "delete":
		var body struct {
			IDs []string `json:"ids"`
		}
		if err := decodeReqJSON(bodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		if err := p.deleteAccountMessages(ctx, acct, body.IDs); err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"ok": true})

	case method == http.MethodPost && sub == "send":
		var body SendMessageRequest
		if err := decodeReqJSON(bodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		if err := p.sendAccountMessage(ctx, acct, body); err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": err.Error()})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"ok": true})
	}

	return jsonMarshalResponse(http.StatusNotFound, map[string]any{"error": "route not found"})
}

func (p *WASMPlugin) listAccountFolders(ctx context.Context, acct *LinkedAccount) ([]Folder, error) {
	switch acct.Provider {
	case ProviderGmail:
		return NewGmailClient(p.platform, "", acct.AccessToken).ListFolders(ctx)
	case ProviderMSGraph:
		return NewMSGraphClient(p.platform, "", acct.AccessToken).ListFolders(ctx)
	default:
		return NewIMAPSMTPClient(p.platform, *acct).ListFolders(ctx)
	}
}

func (p *WASMPlugin) listAccountMessages(ctx context.Context, acct *LinkedAccount, folder, q, cursor string, limit, offset int) ([]MessageSummary, string, int, error) {
	switch acct.Provider {
	case ProviderGmail:
		msgs, next, err := NewGmailClient(p.platform, "", acct.AccessToken).ListMessages(ctx, folder, q, cursor, limit)
		return msgs, next, len(msgs), err
	case ProviderMSGraph:
		msgs, next, err := NewMSGraphClient(p.platform, "", acct.AccessToken).ListMessages(ctx, folder, q, cursor, limit)
		return msgs, next, len(msgs), err
	default:
		msgs, total, err := NewIMAPSMTPClient(p.platform, *acct).ListMessages(ctx, folder, limit, offset)
		return msgs, "", total, err
	}
}

func (p *WASMPlugin) getAccountMessage(ctx context.Context, acct *LinkedAccount, msgID string) (*MessageDetail, error) {
	switch acct.Provider {
	case ProviderGmail:
		return NewGmailClient(p.platform, "", acct.AccessToken).GetMessage(ctx, msgID)
	case ProviderMSGraph:
		return NewMSGraphClient(p.platform, "", acct.AccessToken).GetMessage(ctx, msgID)
	default:
		return NewIMAPSMTPClient(p.platform, *acct).GetMessage(ctx, msgID)
	}
}

func (p *WASMPlugin) markAccountRead(ctx context.Context, acct *LinkedAccount, ids []string, read bool) error {
	switch acct.Provider {
	case ProviderGmail:
		return NewGmailClient(p.platform, "", acct.AccessToken).MarkRead(ctx, ids, read)
	case ProviderMSGraph:
		return NewMSGraphClient(p.platform, "", acct.AccessToken).MarkRead(ctx, ids, read)
	default:
		return NewIMAPSMTPClient(p.platform, *acct).MarkRead(ctx, ids, read)
	}
}

func (p *WASMPlugin) deleteAccountMessages(ctx context.Context, acct *LinkedAccount, ids []string) error {
	switch acct.Provider {
	case ProviderGmail:
		return NewGmailClient(p.platform, "", acct.AccessToken).DeleteMessages(ctx, ids)
	case ProviderMSGraph:
		return NewMSGraphClient(p.platform, "", acct.AccessToken).DeleteMessages(ctx, ids)
	default:
		return NewIMAPSMTPClient(p.platform, *acct).DeleteMessages(ctx, ids)
	}
}

func (p *WASMPlugin) sendAccountMessage(ctx context.Context, acct *LinkedAccount, req SendMessageRequest) error {
	from := req.From
	if from == "" {
		from = acct.Email
	}
	switch acct.Provider {
	case ProviderGmail:
		_, err := NewGmailClient(p.platform, "", acct.AccessToken).SendMessage(ctx, from, req)
		return err
	case ProviderMSGraph:
		return NewMSGraphClient(p.platform, "", acct.AccessToken).SendMessage(ctx, req)
	default:
		return NewIMAPSMTPClient(p.platform, *acct).SendMessage(ctx, from, req)
	}
}

// OnTick executes scheduled periodic sync ticks.
func (p *WASMPlugin) OnTick(ctx context.Context, req plugingo.TickRequest) plugingo.TickResponse {
	if req.TickName == "sync_external_mail" {
		cfg := p.loadConfig(ctx)
		synced, failed := p.sync.RunTickSync(ctx, cfg)
		p.platform.Log("info", "external mail tick sync finished", map[string]any{
			"synced": synced,
			"failed": failed,
		})
	}
	return plugingo.TickResponse{OK: true}
}

// OnAction executes admin-triggered plugin actions.
func (p *WASMPlugin) OnAction(ctx context.Context, req plugingo.ActionRequest) plugingo.ActionResponse {
	if req.ActionID == "sync_now" {
		cfg := p.loadConfig(ctx)
		synced, failed := p.sync.RunTickSync(ctx, cfg)
		data, _ := json.Marshal(map[string]any{"synced": synced, "failed": failed})
		return plugingo.ActionResponse{
			OK:         true,
			MessageKey: "plugin.external_mail.sync.completed",
			Data:       data,
		}
	}
	return plugingo.ActionResponse{OK: false, Error: "unknown action: " + req.ActionID}
}

func parseMailboxIDHeader(headers map[string]string) int64 {
	for k, v := range headers {
		if strings.EqualFold(k, "X-Urmail-Mailbox-ID") {
			id, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return id
		}
	}
	return 0
}

func decodeReqJSON(bodyB64 string, dst any) error {
	raw, err := decodeB64(bodyB64)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}
