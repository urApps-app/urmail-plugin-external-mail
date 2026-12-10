package extapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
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
// It never panics: unexpected failures become a generic 500.
func (p *WASMPlugin) HandleHTTP(ctx context.Context, req plugingo.HTTPRequest) (resp plugingo.HTTPResponse) {
	defer func() {
		if r := recover(); r != nil {
			p.platform.Log("error", "external mail http handler panic", map[string]any{"panic_type": fmt.Sprintf("%T", r)})
			resp = jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": "internal error"})
		}
	}()
	if len(req.BodyB64) > maxRequestBodyB64 {
		return jsonMarshalResponse(http.StatusRequestEntityTooLarge, map[string]any{"error": "request body too large"})
	}
	if len(req.Path) > maxRequestPath || len(req.Query) > maxRequestQuery {
		return jsonMarshalResponse(http.StatusRequestURITooLong, map[string]any{"error": "request target too long"})
	}
	return p.handleHTTP(ctx, req)
}

func (p *WASMPlugin) handleHTTP(ctx context.Context, req plugingo.HTTPRequest) plugingo.HTTPResponse {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	path := normalizeExternalRoutePath(req.Path)
	query, _ := url.ParseQuery(req.Query)
	mailboxID := parseMailboxIDHeader(req.Headers)

	cfg := p.loadConfig(ctx)

	// Public/status & admin OAuth app endpoints (may be called without mailbox_id).
	switch {
	case method == http.MethodGet && path == "/status":
		gmailApp, gmailErr := p.oauth.GetApp(ctx, ProviderGmail, cfg)
		msApp, msErr := p.oauth.GetApp(ctx, ProviderMSGraph, cfg)
		return jsonMarshalResponse(http.StatusOK, map[string]any{
			"enabled":                  true,
			"supports_unified_inbox":   true,
			"allow_user_binding":       cfg.IsUserBindingAllowed(),
			"max_accounts_per_mailbox": cfg.EffectiveMaxAccountsPerMailbox(),
			"oauth_providers": map[string]bool{
				"gmail":   gmailErr == nil && gmailApp != nil && gmailApp.Enabled,
				"msgraph": msErr == nil && msApp != nil && msApp.Enabled,
			},
			"ui_labels": map[string]string{
				"unified_inbox":       "plugin.external_mail.ui.unified_inbox",
				"accounts":            "plugin.external_mail.ui.accounts",
				"manage_accounts":     "plugin.external_mail.ui.manage_accounts",
				"connect_account":     "plugin.external_mail.ui.connect_account",
				"sync":                "plugin.external_mail.ui.sync",
				"categories":          "plugin.external_mail.ui.categories",
				"all_accounts":        "plugin.external_mail.ui.all_accounts",
				"switch_account":      "plugin.external_mail.ui.switch_account",
				"select_message":      "plugin.external_mail.ui.select_message",
				"no_messages":         "plugin.external_mail.ui.no_messages",
				"category_personal":   "plugin.external_mail.ui.category_personal",
				"category_social":     "plugin.external_mail.ui.category_social",
				"category_promotions": "plugin.external_mail.ui.category_promotions",
				"category_updates":    "plugin.external_mail.ui.category_updates",
				"category_forums":     "plugin.external_mail.ui.category_forums",
			},
		})

	case method == http.MethodGet && path == "/oauth/apps":
		var apps []OAuthAppConfig
		for _, prov := range []string{ProviderGmail, ProviderMSGraph} {
			if app, err := p.oauth.GetApp(ctx, prov, cfg); err == nil {
				cp := *app
				cp.ClientSecret = ""
				apps = append(apps, cp)
			}
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"apps": apps})
	}

	if mailboxID <= 0 {
		return jsonMarshalResponse(http.StatusUnauthorized, map[string]any{"error": "mailbox authorization required"})
	}

	switch {
	case method == http.MethodPost && path == "/oauth/start":
		var body OAuthStartRequest
		if err := decodeReqJSON(req.BodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": safeErr(err)})
		}
		res, err := p.oauth.StartAuth(ctx, mailboxID, cfg, body)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": safeErr(err)})
		}
		return jsonMarshalResponse(http.StatusOK, res)

	case method == http.MethodPost && path == "/oauth/callback":
		if resp := p.checkBindingQuota(ctx, mailboxID, cfg); resp != nil {
			return *resp
		}
		var body OAuthCallbackRequest
		if err := decodeReqJSON(req.BodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": safeErr(err)})
		}
		if body.State == "" || body.Code == "" || len(body.State) > maxCursorLen || len(body.Code) > maxTokenLen {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": "invalid oauth callback"})
		}
		st, err := p.oauth.VerifyState(ctx, mailboxID, body.State)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": safeErr(err)})
		}
		tok, err := p.oauth.ExchangeCode(ctx, cfg, st, body.Code)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": safeErr(err)})
		}
		acct := LinkedAccount{
			MailboxID:        mailboxID,
			Provider:         st.Provider,
			Enabled:          true,
			AuthStatus:       AuthStatusOK,
			AccessToken:      tok.AccessToken,
			RefreshToken:     tok.RefreshToken,
			TokenExpiresUnix: p.platform.NowUnix() + tok.ExpiresIn,
		}
		if st.Provider == ProviderGmail {
			if email, profErr := NewGmailClient(p.platform, "", tok.AccessToken).GetProfileEmail(ctx); profErr == nil && email != "" {
				acct.Email = email
			}
		} else if st.Provider == ProviderMSGraph {
			if email, profErr := NewMSGraphClient(p.platform, "", tok.AccessToken).GetProfileEmail(ctx); profErr == nil && email != "" {
				acct.Email = email
			}
		}
		if err := p.sync.SaveAccount(ctx, &acct); err != nil {
			return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": safeErr(err)})
		}
		_, _ = p.sync.SyncAccount(ctx, cfg, &acct)
		return jsonMarshalResponse(http.StatusOK, map[string]any{"account": acct.Redact()})

	case method == http.MethodGet && path == "/widget":
		return p.handleWidget(ctx, mailboxID, cfg, query)

	case method == http.MethodGet && path == "/accounts":
		accts, err := p.sync.ListAccounts(ctx, mailboxID)
		if err != nil {
			return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": safeErr(err)})
		}
		redacted := make([]RedactedLinkedAccount, 0, len(accts))
		for _, a := range accts {
			redacted = append(redacted, a.Redact())
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"accounts": redacted})

	case method == http.MethodPost && path == "/accounts":
		if resp := p.checkBindingQuota(ctx, mailboxID, cfg); resp != nil {
			return *resp
		}
		var acct LinkedAccount
		if err := decodeReqJSON(req.BodyB64, &acct); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": safeErr(err)})
		}
		if msg := validateLinkedAccountInput(acct); msg != "" {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": msg})
		}
		acct.ID = ""
		acct.MailboxID = mailboxID
		acct.ConsecutiveFailures = 0
		acct.LastSyncUnix = 0
		acct.NextRetryUnix = 0
		acct.LastError = ""
		if acct.Provider == "" {
			acct.Provider = ProviderGenericIMAPSMTP
		}
		acct.Enabled = true
		acct.AuthStatus = AuthStatusOK
		if err := p.sync.SaveAccount(ctx, &acct); err != nil {
			return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": safeErr(err)})
		}
		return jsonMarshalResponse(http.StatusCreated, map[string]any{"account": acct.Redact()})

	case method == http.MethodPost && path == "/accounts/test":
		var acct LinkedAccount
		if err := decodeReqJSON(req.BodyB64, &acct); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": safeErr(err)})
		}
		if msg := validateLinkedAccountInput(acct); msg != "" {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": msg})
		}
		return p.handleTestAccount(ctx, acct)

	case method == http.MethodGet && path == "/unified-inbox":
		limit, _ := strconv.Atoi(query.Get("limit"))
		offset, _ := strconv.Atoi(query.Get("offset"))
		limit, offset = clampPaging(limit, offset)
		if !validFolderParam(query.Get("folder")) || len(query.Get("q")) > maxSearchQueryLen ||
			(query.Get("account_id") != "" && !validAccountID(strings.TrimSpace(query.Get("account_id")))) {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": "invalid query parameter"})
		}
		res, err := p.sync.UnifiedInbox(ctx, mailboxID, UnifiedInboxQuery{
			AccountID:   strings.TrimSpace(query.Get("account_id")),
			Folder:      query.Get("folder"),
			Query:       query.Get("q"),
			UnreadOnly:  parseBoolQuery(query.Get("unread_only")),
			StarredOnly: parseBoolQuery(query.Get("starred_only")),
			Limit:       limit,
			Offset:      offset,
		})
		if err != nil {
			return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": safeErr(err)})
		}
		return jsonMarshalResponse(http.StatusOK, res)
	}

	if strings.HasPrefix(path, "/accounts/") {
		return p.handleAccountSubroute(ctx, method, path, query, mailboxID, cfg, req.BodyB64)
	}

	return jsonMarshalResponse(http.StatusNotFound, map[string]any{"error": "route not found"})
}

func normalizeExternalRoutePath(raw string) string {
	p := strings.TrimSpace(raw)
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	for _, prefix := range []string{"/v1/external", "/external"} {
		if p == prefix {
			return "/"
		}
		if strings.HasPrefix(p, prefix+"/") {
			return strings.TrimPrefix(p, prefix)
		}
	}
	return p
}

func (p *WASMPlugin) handleAccountSubroute(ctx context.Context, method, path string, query url.Values, mailboxID int64, cfg PluginConfig, bodyB64 string) plugingo.HTTPResponse {
	rest := strings.TrimPrefix(path, "/accounts/")
	parts := strings.Split(rest, "/")
	acctID := parts[0]
	if acctID == "" {
		return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": "account id required"})
	}
	if !validAccountID(acctID) {
		return jsonMarshalResponse(http.StatusNotFound, map[string]any{"error": "account not found"})
	}
	acct, err := p.sync.getAccountForMailbox(ctx, mailboxID, acctID)
	if err != nil || acct.MailboxID != mailboxID {
		return jsonMarshalResponse(http.StatusNotFound, map[string]any{"error": "account not found"})
	}
	if len(parts) > 1 && !acct.Enabled {
		return jsonMarshalResponse(http.StatusForbidden, map[string]any{"error": "account disabled"})
	}
	if len(parts) > 1 {
		_ = p.sync.ensureFreshToken(ctx, cfg, acct)
	}

	if len(parts) == 1 && method == http.MethodDelete {
		if err := p.sync.DeleteAccount(ctx, mailboxID, acctID); err != nil {
			return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": safeErr(err)})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"ok": true})
	}

	if len(parts) == 1 && method == http.MethodPatch {
		var patch PatchAccountRequest
		if err := decodeReqJSON(bodyB64, &patch); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": safeErr(err)})
		}
		if msg := validatePatchInput(patch); msg != "" {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": msg})
		}
		applyAccountPatch(acct, patch)
		if err := p.sync.SaveAccount(ctx, acct); err != nil {
			return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": safeErr(err)})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"account": acct.Redact()})
	}

	sub := ""
	if len(parts) >= 2 {
		sub = parts[1]
	}

	switch {
	case method == http.MethodPost && sub == "sync":
		count, err := p.sync.SyncAccount(ctx, cfg, acct)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": safeErr(err)})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"ok": true, "synced": count})

	case method == http.MethodGet && sub == "folders":
		refresh := query.Get("refresh") == "1"
		if !refresh {
			if cached, ok := p.sync.GetCachedFolders(ctx, acct.MailboxID, acct.ID); ok {
				return jsonMarshalResponse(http.StatusOK, map[string]any{"folders": cached, "cached": true})
			}
		}
		folders, err := p.listAccountFolders(ctx, acct)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": safeErr(err)})
		}
		p.sync.PutCachedFolders(ctx, acct.MailboxID, acct.ID, folders)
		return jsonMarshalResponse(http.StatusOK, map[string]any{"folders": folders})

	case method == http.MethodGet && sub == "messages" && len(parts) == 2:
		folder := query.Get("folder")
		q := query.Get("q")
		cursor := query.Get("cursor")
		limit, _ := strconv.Atoi(query.Get("limit"))
		offset, _ := strconv.Atoi(query.Get("offset"))
		refresh := query.Get("refresh") == "1"
		if !validFolderParam(folder) || len(q) > maxSearchQueryLen || len(cursor) > maxCursorLen {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": "invalid query parameter"})
		}
		limit, offset = clampPaging(limit, offset)
		if limit <= 0 {
			limit = 50
		}
		if q == "" && cursor == "" && !refresh {
			idxFolder := folder
			if idxFolder == "" {
				idxFolder = "INBOX"
			}
			if indexed := p.sync.loadIndexedMessages(ctx, acct.MailboxID, acct.ID, idxFolder); len(indexed) > 0 {
				total := len(indexed)
				start := offset
				if start < 0 {
					start = 0
				}
				if start > total {
					start = total
				}
				end := start + limit
				if end > total {
					end = total
				}
				pageMsgs := indexed[start:end]
				reportedTotal := total
				if cachedFolders, ok := p.sync.GetCachedFolders(ctx, acct.MailboxID, acct.ID); ok {
					for _, cf := range cachedFolders {
						if cf.ID == idxFolder || (strings.EqualFold(idxFolder, "INBOX") && strings.EqualFold(cf.ID, "INBOX")) {
							if cf.TotalCount > reportedTotal {
								reportedTotal = cf.TotalCount
							}
							break
						}
					}
				}
				nextCursor := ""
				if acct.Provider == ProviderGenericIMAPSMTP && len(pageMsgs) > 0 && (reportedTotal > end || len(pageMsgs) >= limit) {
					var oldestUnix int64
					for _, m := range pageMsgs {
						if ts := msgSortUnix(m); ts > 0 && (oldestUnix == 0 || ts < oldestUnix) {
							oldestUnix = ts
						}
					}
					if oldestUnix > 0 {
						nextCursor = fmt.Sprintf("before:%d", oldestUnix)
					}
				}
				return jsonMarshalResponse(http.StatusOK, map[string]any{
					"messages":    pageMsgs,
					"next_cursor": nextCursor,
					"total":       reportedTotal,
					"cached":      true,
				})
			}
			if cachedMsgs, nextCur, total, ok := p.sync.GetCachedFolderPage(ctx, acct.MailboxID, acct.ID, idxFolder); ok {
				return jsonMarshalResponse(http.StatusOK, map[string]any{
					"messages":    cachedMsgs,
					"next_cursor": nextCur,
					"total":       total,
					"cached":      true,
				})
			}
		}
		msgs, nextCursor, total, err := p.listAccountMessages(ctx, acct, folder, q, cursor, limit, offset)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": safeErr(err)})
		}
		if q == "" && cursor == "" {
			cacheFolder := folder
			if cacheFolder == "" {
				cacheFolder = "INBOX"
			}
			p.sync.PutCachedFolderPage(ctx, acct.MailboxID, acct.ID, cacheFolder, msgs, nextCursor, total)
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{
			"messages":    msgs,
			"next_cursor": nextCursor,
			"total":       total,
		})

	case method == http.MethodGet && sub == "messages" && len(parts) == 3:
		msgID, _ := url.PathUnescape(parts[2])
		if msgID == "" || tooLongOrControl(msgID, maxMessageIDLen) {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": "invalid message id"})
		}
		if cached, ok := p.sync.GetCachedBody(ctx, acct.MailboxID, acct.ID, msgID); ok {
			return jsonMarshalResponse(http.StatusOK, map[string]any{"message": cached, "cached": true})
		}
		detail, err := p.getAccountMessage(ctx, cfg, acct, msgID)
		if err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": safeErr(err)})
		}
		p.sync.PutCachedBody(ctx, cfg, acct.MailboxID, acct.ID, msgID, detail)
		return jsonMarshalResponse(http.StatusOK, map[string]any{"message": detail, "cached": false})

	case method == http.MethodGet && sub == "messages" && len(parts) == 5 && parts[3] == "attachments":
		msgID, _ := url.PathUnescape(parts[2])
		partID, _ := url.PathUnescape(parts[4])
		if msgID == "" || tooLongOrControl(msgID, maxMessageIDLen) || partID == "" || tooLongOrControl(partID, maxMessageIDLen) {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": "invalid message or attachment id"})
		}
		att, err := p.getAccountAttachment(ctx, cfg, acct, msgID, partID)
		if err != nil {
			switch {
			case errors.Is(err, errAttachmentNotFound):
				return jsonMarshalResponse(http.StatusNotFound, map[string]any{"error": safeErr(err), "message_key": "plugin.external_mail.error.attachment_not_found"})
			case errors.Is(err, errAttachmentTooLarge):
				return jsonMarshalResponse(http.StatusRequestEntityTooLarge, map[string]any{"error": safeErr(err), "message_key": "plugin.external_mail.error.attachment_too_large"})
			default:
				return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": safeErr(err)})
			}
		}
		return jsonMarshalResponse(http.StatusOK, att)

	case method == http.MethodPost && sub == "messages" && len(parts) == 3 && parts[2] == "read":
		var body struct {
			IDs  []string `json:"ids"`
			Read bool     `json:"read"`
		}
		if err := decodeReqJSON(bodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": safeErr(err)})
		}
		if msg := validateIDList(body.IDs); msg != "" {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": msg})
		}
		if err := p.markAccountRead(ctx, acct, body.IDs, body.Read); err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": safeErr(err)})
		}
		p.sync.UpdateLocalReadState(ctx, acct.MailboxID, acct.ID, body.IDs, body.Read)
		return jsonMarshalResponse(http.StatusOK, map[string]any{"ok": true})

	case method == http.MethodPost && sub == "messages" && len(parts) == 3 && parts[2] == "star":
		var body struct {
			IDs     []string `json:"ids"`
			Starred bool     `json:"starred"`
		}
		if err := decodeReqJSON(bodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": safeErr(err)})
		}
		if msg := validateIDList(body.IDs); msg != "" {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": msg})
		}
		if err := p.markAccountStarred(ctx, acct, body.IDs, body.Starred); err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": safeErr(err)})
		}
		p.sync.UpdateLocalStarredState(ctx, acct.MailboxID, acct.ID, body.IDs, body.Starred)
		return jsonMarshalResponse(http.StatusOK, map[string]any{"ok": true})

	case method == http.MethodPost && sub == "messages" && len(parts) == 3 && parts[2] == "delete":
		var body struct {
			IDs []string `json:"ids"`
		}
		if err := decodeReqJSON(bodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": safeErr(err)})
		}
		if msg := validateIDList(body.IDs); msg != "" {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": msg})
		}
		if err := p.deleteAccountMessages(ctx, acct, body.IDs); err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": safeErr(err)})
		}
		p.sync.DeleteLocalIndexedMessages(ctx, acct.MailboxID, acct.ID, body.IDs)
		return jsonMarshalResponse(http.StatusOK, map[string]any{"ok": true})

	case method == http.MethodPost && sub == "send":
		var body SendMessageRequest
		if err := decodeReqJSON(bodyB64, &body); err != nil {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": safeErr(err)})
		}
		if msg := validateSendRequest(body); msg != "" {
			return jsonMarshalResponse(http.StatusBadRequest, map[string]any{"error": msg})
		}
		if err := p.sendAccountMessage(ctx, acct, body); err != nil {
			return jsonMarshalResponse(http.StatusBadGateway, map[string]any{"error": safeErr(err)})
		}
		return jsonMarshalResponse(http.StatusOK, map[string]any{"ok": true})
	}

	return jsonMarshalResponse(http.StatusNotFound, map[string]any{"error": "route not found"})
}

func (p *WASMPlugin) listAccountFolders(ctx context.Context, acct *LinkedAccount) ([]Folder, error) {
	var (
		folders []Folder
		err     error
	)
	switch acct.Provider {
	case ProviderGmail:
		folders, err = NewGmailClient(p.platform, "", acct.AccessToken).ListFolders(ctx)
	case ProviderMSGraph:
		folders, err = NewMSGraphClient(p.platform, "", acct.AccessToken).ListFolders(ctx)
	default:
		folders, err = NewIMAPSMTPClient(p.platform, *acct).ListFolders(ctx)
	}
	if err != nil {
		return nil, err
	}
	for i := range folders {
		if (folders[i].SpecialUse == `\Inbox` || strings.EqualFold(folders[i].ID, "INBOX")) && folders[i].UnreadCount == 0 {
			cached := p.sync.loadIndexedMessages(ctx, acct.MailboxID, acct.ID, "INBOX")
			unread := 0
			for _, m := range cached {
				if !m.Read {
					unread++
				}
			}
			if unread > 0 {
				folders[i].UnreadCount = unread
			}
		}
	}
	return folders, nil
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
		messages, next, total, err := NewIMAPSMTPClient(p.platform, *acct).ListMessages(ctx, folder, cursor, limit, offset)
		if err != nil || q == "" {
			return messages, next, total, err
		}
		filtered := messages[:0]
		for _, m := range messages {
			if matchesQuery(m, strings.ToLower(q)) {
				filtered = append(filtered, m)
			}
		}
		return filtered, next, total, nil
	}
}

func (p *WASMPlugin) getAccountMessage(ctx context.Context, cfg PluginConfig, acct *LinkedAccount, msgID string) (*MessageDetail, error) {
	switch acct.Provider {
	case ProviderGmail:
		return NewGmailClient(p.platform, "", acct.AccessToken).GetMessage(ctx, msgID)
	case ProviderMSGraph:
		return NewMSGraphClient(p.platform, "", acct.AccessToken).GetMessage(ctx, msgID)
	default:
		ic := NewIMAPSMTPClient(p.platform, *acct)
		raw, summary, err := ic.FetchRawMessage(ctx, msgID)
		if err != nil {
			return nil, err
		}
		p.sync.PutCachedRawBody(ctx, cfg, acct.MailboxID, acct.ID, msgID, raw)
		detail := parseRawRFC2822Detail(raw, summary)
		return &detail, nil
	}
}

func (p *WASMPlugin) getAccountAttachment(ctx context.Context, cfg PluginConfig, acct *LinkedAccount, msgID, partID string) (*AttachmentDownload, error) {
	switch acct.Provider {
	case ProviderGmail:
		return NewGmailClient(p.platform, "", acct.AccessToken).GetAttachment(ctx, msgID, partID)
	case ProviderMSGraph:
		return NewMSGraphClient(p.platform, "", acct.AccessToken).GetAttachment(ctx, msgID, partID)
	default:
		raw, ok := p.sync.GetCachedRawBody(ctx, acct.MailboxID, acct.ID, msgID)
		if !ok {
			var err error
			raw, _, err = NewIMAPSMTPClient(p.platform, *acct).FetchRawMessage(ctx, msgID)
			if err != nil {
				return nil, err
			}
			p.sync.PutCachedRawBody(ctx, cfg, acct.MailboxID, acct.ID, msgID, raw)
		}
		return extractAttachmentFromRFC2822(raw, partID)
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

func (p *WASMPlugin) markAccountStarred(ctx context.Context, acct *LinkedAccount, ids []string, starred bool) error {
	switch acct.Provider {
	case ProviderGmail:
		return NewGmailClient(p.platform, "", acct.AccessToken).MarkStarred(ctx, ids, starred)
	case ProviderMSGraph:
		return NewMSGraphClient(p.platform, "", acct.AccessToken).MarkStarred(ctx, ids, starred)
	default:
		return NewIMAPSMTPClient(p.platform, *acct).MarkStarred(ctx, ids, starred)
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
func (p *WASMPlugin) OnTick(ctx context.Context, req plugingo.TickRequest) (resp plugingo.TickResponse) {
	defer func() {
		if r := recover(); r != nil {
			p.platform.Log("error", "external mail tick panic", map[string]any{"panic_type": fmt.Sprintf("%T", r)})
			resp = plugingo.TickResponse{OK: false, Error: "internal panic"}
		}
	}()
	if req.TickName == "sync_external_mail" {
		cfg := p.loadConfig(ctx)
		synced, failed, skipped := p.sync.RunTickSync(ctx, cfg)
		p.platform.Log("info", "external mail tick sync finished", map[string]any{
			"synced":  synced,
			"failed":  failed,
			"skipped": skipped,
		})
	}
	return plugingo.TickResponse{OK: true}
}

// OnAction executes admin-triggered plugin actions.
func (p *WASMPlugin) OnAction(ctx context.Context, req plugingo.ActionRequest) (resp plugingo.ActionResponse) {
	defer func() {
		if r := recover(); r != nil {
			p.platform.Log("error", "external mail action panic", map[string]any{"panic_type": fmt.Sprintf("%T", r)})
			resp = plugingo.ActionResponse{OK: false, Error: "internal panic"}
		}
	}()
	if req.ActionID == "sync_now" {
		cfg := p.loadConfig(ctx)
		cfg.SyncIntervalSeconds = 0 // manual run: never throttled
		synced, failed, skipped := p.sync.RunTickSync(ctx, cfg)
		data, _ := json.Marshal(map[string]any{"synced": synced, "failed": failed, "skipped": skipped})
		return plugingo.ActionResponse{
			OK:         true,
			MessageKey: "plugin.external_mail.sync.completed",
			Data:       data,
		}
	}
	return plugingo.ActionResponse{OK: false, Error: "unknown action"}
}

func (p *WASMPlugin) checkBindingQuota(ctx context.Context, mailboxID int64, cfg PluginConfig) *plugingo.HTTPResponse {
	if !cfg.IsUserBindingAllowed() {
		r := jsonMarshalResponse(http.StatusForbidden, map[string]any{
			"error":       "external account binding is disabled",
			"message_key": "plugin.external_mail.error.binding_disabled",
		})
		return &r
	}
	existing, err := p.sync.ListAccounts(ctx, mailboxID)
	if err != nil {
		r := jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": safeErr(err)})
		return &r
	}
	if len(existing) >= cfg.EffectiveMaxAccountsPerMailbox() {
		r := jsonMarshalResponse(http.StatusForbidden, map[string]any{
			"error":       "maximum linked accounts per mailbox reached",
			"message_key": "plugin.external_mail.error.max_accounts_reached",
		})
		return &r
	}
	return nil
}

func (p *WASMPlugin) handleTestAccount(ctx context.Context, acct LinkedAccount) plugingo.HTTPResponse {
	start := time.Now()
	ic := NewIMAPSMTPClient(p.platform, acct)
	pingReq := ic.baseIMAPReq("ping")
	pingResp, err := p.platform.MailIMAPOp(ctx, pingReq)
	if err != nil {
		return jsonMarshalResponse(http.StatusOK, map[string]any{
			"ok":           false,
			"folder_count": 0,
			"latency_ms":   time.Since(start).Milliseconds(),
			"error":        safeErr(err),
		})
	}
	if !pingResp.OK {
		return jsonMarshalResponse(http.StatusOK, map[string]any{
			"ok":           false,
			"folder_count": 0,
			"latency_ms":   time.Since(start).Milliseconds(),
			"error":        safeErrText(pingResp.Error),
		})
	}
	folders, err := ic.ListFolders(ctx)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return jsonMarshalResponse(http.StatusOK, map[string]any{
			"ok":           false,
			"folder_count": 0,
			"latency_ms":   latency,
			"error":        safeErr(err),
		})
	}
	return jsonMarshalResponse(http.StatusOK, map[string]any{
		"ok":           true,
		"folder_count": len(folders),
		"latency_ms":   latency,
		"error":        "",
	})
}

func applyAccountPatch(acct *LinkedAccount, patch PatchAccountRequest) {
	if patch.DisplayName != nil {
		acct.DisplayName = strings.TrimSpace(*patch.DisplayName)
	}
	if patch.Enabled != nil {
		acct.Enabled = *patch.Enabled
	}
	if patch.SyncFolders != nil {
		acct.SyncFolders = *patch.SyncFolders
	}
	if patch.IMAPHost != nil {
		acct.IMAPHost = strings.TrimSpace(*patch.IMAPHost)
	}
	if patch.IMAPPort != nil {
		acct.IMAPPort = *patch.IMAPPort
	}
	if patch.IMAPTLSMode != nil {
		acct.IMAPTLSMode = strings.TrimSpace(*patch.IMAPTLSMode)
	}
	if patch.SMTPHost != nil {
		acct.SMTPHost = strings.TrimSpace(*patch.SMTPHost)
	}
	if patch.SMTPPort != nil {
		acct.SMTPPort = *patch.SMTPPort
	}
	if patch.SMTPTLSMode != nil {
		acct.SMTPTLSMode = strings.TrimSpace(*patch.SMTPTLSMode)
	}
	if patch.Username != nil {
		acct.Username = strings.TrimSpace(*patch.Username)
	}
	credsUpdated := false
	if patch.Password != nil && *patch.Password != "" {
		acct.Password = *patch.Password
		credsUpdated = true
	}
	if patch.AccessToken != nil && *patch.AccessToken != "" {
		acct.AccessToken = *patch.AccessToken
		credsUpdated = true
	}
	if patch.RefreshToken != nil && *patch.RefreshToken != "" {
		acct.RefreshToken = *patch.RefreshToken
		credsUpdated = true
	}
	if credsUpdated {
		acct.AuthStatus = AuthStatusOK
		acct.ConsecutiveFailures = 0
		acct.NextRetryUnix = 0
		acct.LastError = ""
	}
}

func parseBoolQuery(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	return v == "true" || v == "1" || v == "yes"
}

func parseMailboxIDHeader(headers map[string]string) int64 {
	for k, v := range headers {
		if strings.EqualFold(k, "X-Urmail-Mailbox-ID") {
			if len(v) > 20 {
				return 0
			}
			id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil || id < 0 {
				return 0
			}
			return id
		}
	}
	return 0
}

func decodeReqJSON(bodyB64 string, dst any) error {
	if len(bodyB64) > maxRequestBodyB64 {
		return errors.New("request body too large")
	}
	raw, err := decodeB64(bodyB64)
	if err != nil {
		return errors.New("invalid request body encoding")
	}
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return errors.New("invalid json body")
	}
	return nil
}

type widgetConfig struct {
	MaxAccounts    *int  `json:"max_accounts,omitempty"`
	ShowSyncButton *bool `json:"show_sync_button,omitempty"`
}

func parseWidgetConfig(raw string) widgetConfig {
	var wc widgetConfig
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		_ = json.Unmarshal([]byte(trimmed), &wc)
	}
	return wc
}

func widgetAccountStatusAndMeta(acct LinkedAccount, nowUnix int64) (status string, metaKey string, metaParams map[string]any) {
	switch acct.AuthStatus {
	case AuthStatusReauthRequired:
		return "warn", "plugin.external_mail.widget.item.reauth_required", nil
	case AuthStatusError:
		return "error", "plugin.external_mail.widget.item.sync_error", nil
	default:
		status = "ok"
	}
	if acct.LastSyncUnix <= 0 {
		return status, "plugin.external_mail.widget.item.pending_sync", nil
	}
	diff := nowUnix - acct.LastSyncUnix
	if diff < 60 {
		return status, "plugin.external_mail.widget.item.synced_just_now", nil
	}
	if diff < 3600 {
		return status, "plugin.external_mail.widget.item.synced_minutes_ago", map[string]any{"minutes": diff / 60}
	}
	if diff < 86400 {
		return status, "plugin.external_mail.widget.item.synced_hours_ago", map[string]any{"hours": diff / 3600}
	}
	return status, "plugin.external_mail.widget.item.synced_days_ago", map[string]any{"days": diff / 86400}
}

func (p *WASMPlugin) handleWidget(ctx context.Context, mailboxID int64, cfg PluginConfig, query url.Values) plugingo.HTTPResponse {
	accts, err := p.sync.ListAccounts(ctx, mailboxID)
	if err != nil {
		return jsonMarshalResponse(http.StatusInternalServerError, map[string]any{"error": safeErr(err)})
	}

	wc := parseWidgetConfig(query.Get("config"))
	maxAccounts := cfg.EffectiveMaxAccountsPerMailbox()
	if wc.MaxAccounts != nil && *wc.MaxAccounts > 0 {
		maxAccounts = *wc.MaxAccounts
	}
	showSyncButton := true
	if wc.ShowSyncButton != nil {
		showSyncButton = *wc.ShowSyncButton
	}

	visible := len(accts) > 0 || cfg.IsUserBindingAllowed()
	if len(accts) == 0 {
		payload := map[string]any{
			"visible":       visible,
			"title_key":     "plugin.external_mail.widget.title",
			"badge_key":     "plugin.external_mail.widget.badge.idle",
			"badge_variant": "secondary",
			"empty": map[string]any{
				"title_key":        "plugin.external_mail.widget.empty.title",
				"description_key":  "plugin.external_mail.widget.empty.description",
				"action_label_key": "plugin.external_mail.widget.action.connect",
				"action_route":     "/workspace/apps/external-mail",
			},
		}
		return jsonMarshalResponse(http.StatusOK, payload)
	}

	shown := accts
	if len(shown) > maxAccounts {
		shown = shown[:maxAccounts]
	}

	errCount := 0
	for _, a := range accts {
		if a.AuthStatus != "" && a.AuthStatus != AuthStatusOK {
			errCount++
		}
	}

	badgeKey := "plugin.external_mail.widget.badge.connected"
	badgeVariant := "success"
	subtitleKey := "plugin.external_mail.widget.subtitle.synced"
	subtitleParams := map[string]any{"count": len(accts)}
	if errCount > 0 {
		badgeKey = "plugin.external_mail.widget.badge.attention"
		badgeVariant = "destructive"
		subtitleKey = "plugin.external_mail.widget.subtitle.attention"
		subtitleParams = map[string]any{"count": len(accts), "errors": errCount}
	} else if len(accts) > len(shown) {
		subtitleKey = "plugin.external_mail.widget.subtitle.partial"
		subtitleParams = map[string]any{"shown": len(shown), "total": len(accts)}
	}

	nowUnix := p.platform.NowUnix()
	items := make([]map[string]any, 0, len(shown))
	for _, a := range shown {
		label := strings.TrimSpace(a.Email)
		if label == "" {
			label = strings.TrimSpace(a.DisplayName)
		}
		if label == "" {
			label = a.ID
		}
		status, metaKey, metaParams := widgetAccountStatusAndMeta(a, nowUnix)
		item := map[string]any{
			"id":       a.ID,
			"label":    label,
			"status":   status,
			"meta_key": metaKey,
			"route":    "/workspace/apps/external-mail",
		}
		if len(metaParams) > 0 {
			item["meta_params"] = metaParams
		}
		items = append(items, item)
	}

	payload := map[string]any{
		"visible":         visible,
		"title_key":       "plugin.external_mail.widget.title",
		"badge_key":       badgeKey,
		"badge_variant":   badgeVariant,
		"value":           fmt.Sprintf("%d", len(accts)),
		"subtitle_key":    subtitleKey,
		"subtitle_params": subtitleParams,
		"items":           items,
	}
	if showSyncButton {
		payload["action_route"] = "/workspace/apps/external-mail"
		payload["action_label_key"] = "plugin.external_mail.widget.action.open"
		payload["actions"] = []map[string]any{
			{
				"id":        "open_app",
				"label_key": "plugin.external_mail.widget.action.open",
				"route":     "/workspace/apps/external-mail",
				"variant":   "outline",
			},
			{
				"id":        "manage_accounts",
				"label_key": "plugin.external_mail.widget.action.manage",
				"route":     "/workspace/settings?tab=plugin:external-mail",
				"variant":   "ghost",
			},
		}
	}
	return jsonMarshalResponse(http.StatusOK, payload)
}

// OnActivate handles the optional on_activate WASM lifecycle hook.
func (p *WASMPlugin) OnActivate(ctx context.Context, timestamp int64) plugingo.StatusResponse {
	if timestamp <= 0 {
		timestamp = p.platform.NowUnix()
	}
	p.platform.Log("info", "external-mail plugin activated", map[string]any{"timestamp": timestamp})
	return plugingo.StatusResponse{OK: true}
}

// OnDeactivate handles the optional on_deactivate WASM lifecycle hook.
func (p *WASMPlugin) OnDeactivate(ctx context.Context, timestamp int64) plugingo.StatusResponse {
	if timestamp <= 0 {
		timestamp = p.platform.NowUnix()
	}
	p.platform.Log("info", "external-mail plugin deactivated", map[string]any{"timestamp": timestamp})
	return plugingo.StatusResponse{OK: true}
}
