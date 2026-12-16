package extapp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

type mcpToolEnvelope struct {
	Tool      string          `json:"tool"`
	Risk      string          `json:"risk"`
	Arguments json.RawMessage `json:"arguments"`
}

// OnMCPTool dispatches mcp.tool@1 calls brokered by core:app_tools@1.
// Mailbox identity is taken strictly from req.MailboxID supplied by the host.
func (p *WASMPlugin) OnMCPTool(ctx context.Context, req plugingo.ProviderRequest) plugingo.ProviderResponse {
	if req.Contract != plugingo.ProviderMCPTool || req.MailboxID <= 0 {
		return plugingo.ProviderResponse{Error: "FORBIDDEN"}
	}
	if req.Operation != "" && req.Operation != "call" {
		return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
	}
	// Verify member source.mail:read grant is still active before accessing linked accounts.
	if !p.sync.mailboxSourceEnabled(ctx, req.MailboxID) {
		return plugingo.ProviderResponse{Error: "FORBIDDEN"}
	}

	toolID := strings.TrimSpace(req.ID)
	argsRaw := json.RawMessage(`{}`)
	if len(req.Payload) > 0 {
		var env mcpToolEnvelope
		if err := json.Unmarshal(req.Payload, &env); err != nil {
			return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
		}
		if toolID == "" {
			toolID = strings.TrimSpace(env.Tool)
		}
		if len(env.Arguments) > 0 {
			argsRaw = env.Arguments
		} else if env.Tool == "" && env.Risk == "" {
			argsRaw = req.Payload
		}
	}

	switch toolID {
	case "list_accounts":
		return p.mcpListAccounts(ctx, req.MailboxID)
	case "list_messages":
		return p.mcpListMessages(ctx, req.MailboxID, argsRaw)
	case "read_message":
		return p.mcpReadMessage(ctx, req.MailboxID, argsRaw)
	case "send_message":
		// Sending mutates mailbox state: the caller must hold the send scope
		// (or MCP app-tool write scope), not just read (F-3416e581ae).
		if !mcpCallerHasScope(req, "source.mail:send", "apps:write") {
			return plugingo.ProviderResponse{Error: "FORBIDDEN"}
		}
		return p.mcpSendMessage(ctx, req.MailboxID, argsRaw)
	case "delete_message":
		// Deleting mutates mailbox state: the caller must hold the write scope
		// (or MCP app-tool destructive scope), not just read (F-3416e581ae).
		if !mcpCallerHasScope(req, "source.mail:write", "apps:destructive") {
			return plugingo.ProviderResponse{Error: "FORBIDDEN"}
		}
		return p.mcpDeleteMessage(ctx, req.MailboxID, argsRaw)
	default:
		return plugingo.ProviderResponse{Error: "UNKNOWN_TOOL"}
	}
}

// mcpCallerHasScope reports whether the calling MCP token carries any of the
// accepted scopes. When the host supplies no caller-scope information the
// core-level approved scope gate still applies; any supplied list must contain
// at least one accepted scope (F-3416e581ae).
func mcpCallerHasScope(req plugingo.ProviderRequest, accepted ...string) bool {
	if len(req.CallerScopes) == 0 && !req.EnforceCallerScopes {
		return true
	}
	for _, scope := range accepted {
		if slices.Contains(req.CallerScopes, scope) {
			return true
		}
	}
	return false
}

func mcpSuccess(text string, structured any) plugingo.ProviderResponse {
	var structRaw json.RawMessage
	if structured != nil {
		b, err := json.Marshal(structured)
		if err == nil {
			structRaw = b
		}
	}
	data, err := json.Marshal(plugingo.MCPToolResult{
		Text:       text,
		Structured: structRaw,
	})
	if err != nil {
		return plugingo.ProviderResponse{Error: "INTERNAL_ERROR"}
	}
	return plugingo.ProviderResponse{OK: true, Data: data}
}

func mapHTTPStatusToMCPError(status int) string {
	switch status {
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusBadRequest:
		return "INVALID_PARAMS"
	case http.StatusForbidden:
		return "FORBIDDEN"
	case http.StatusUnauthorized:
		return "REAUTH_REQUIRED"
	default:
		return "SOURCE_UNAVAILABLE"
	}
}

func (p *WASMPlugin) mcpCallInternal(ctx context.Context, mailboxID int64, method, path, query string, body any) (int, []byte) {
	// Recheck the source.mail grant immediately before dispatch: a revocation
	// that lands between the OnMCPTool entry check and this call must still
	// stop the operation (X-558f7511da).
	if !p.sync.mailboxSourceEnabled(ctx, mailboxID) {
		return http.StatusForbidden, nil
	}
	var bodyB64 string
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return http.StatusBadRequest, nil
		}
		bodyB64 = base64.StdEncoding.EncodeToString(raw)
	}
	res := p.HandleHTTP(ctx, plugingo.HTTPRequest{
		Method:  method,
		Path:    path,
		Query:   query,
		Headers: map[string]string{"X-Urmail-Mailbox-ID": strconv.FormatInt(mailboxID, 10)},
		BodyB64: bodyB64,
	})
	data, _ := base64.StdEncoding.DecodeString(res.BodyB64)
	return res.Status, data
}

func (p *WASMPlugin) mcpListAccounts(ctx context.Context, mailboxID int64) plugingo.ProviderResponse {
	status, raw := p.mcpCallInternal(ctx, mailboxID, http.MethodGet, "/accounts", "", nil)
	if status < 200 || status >= 300 {
		return plugingo.ProviderResponse{Error: mapHTTPStatusToMCPError(status)}
	}
	var out struct {
		Accounts []RedactedLinkedAccount `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return plugingo.ProviderResponse{Error: "SOURCE_UNAVAILABLE"}
	}
	if len(out.Accounts) == 0 {
		return mcpSuccess("No external mail accounts are linked.", map[string]any{"accounts": []RedactedLinkedAccount{}})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Found %d linked external mail account(s):\n", len(out.Accounts))
	for _, a := range out.Accounts {
		state := a.AuthStatus
		if !a.Enabled {
			state = "disabled"
		}
		fmt.Fprintf(&b, "- %s (%s, id=%s, status=%s, unread=%d)\n", a.Email, a.Provider, a.ID, state, a.UnreadCount)
	}
	return mcpSuccess(strings.TrimSpace(b.String()), map[string]any{"accounts": out.Accounts})
}

func (p *WASMPlugin) mcpListMessages(ctx context.Context, mailboxID int64, argsRaw json.RawMessage) plugingo.ProviderResponse {
	var args struct {
		AccountID string `json:"account_id"`
		Folder    string `json:"folder"`
		Query     string `json:"query"`
		Cursor    string `json:"cursor"`
		Limit     int    `json:"limit"`
	}
	if err := json.Unmarshal(argsRaw, &args); err != nil || !validAccountID(args.AccountID) {
		return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
	}
	if args.Limit <= 0 {
		args.Limit = 20
	}
	if args.Limit > 100 {
		args.Limit = 100
	}
	q := url.Values{}
	if args.Folder != "" {
		q.Set("folder", args.Folder)
	}
	if args.Query != "" {
		q.Set("q", args.Query)
	}
	if args.Cursor != "" {
		q.Set("cursor", args.Cursor)
	}
	q.Set("limit", strconv.Itoa(args.Limit))
	q.Set("refresh", "1")

	status, raw := p.mcpCallInternal(ctx, mailboxID, http.MethodGet, "/accounts/"+args.AccountID+"/messages", q.Encode(), nil)
	if status < 200 || status >= 300 {
		return plugingo.ProviderResponse{Error: mapHTTPStatusToMCPError(status)}
	}
	var out struct {
		Messages   []MessageSummary `json:"messages"`
		NextCursor string           `json:"next_cursor,omitempty"`
		Total      int              `json:"total"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return plugingo.ProviderResponse{Error: "SOURCE_UNAVAILABLE"}
	}
	if len(out.Messages) == 0 {
		return mcpSuccess("No messages found.", out)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Returned %d message(s):\n", len(out.Messages))
	for _, m := range out.Messages {
		from := ""
		if len(m.From) > 0 {
			from = m.From[0].Email
		}
		subj := m.Subject
		if subj == "" {
			subj = "(no subject)"
		}
		fmt.Fprintf(&b, "- [%s] %s | From: %s | Read: %t\n", m.ProviderNativeID, subj, from, m.Read)
	}
	return mcpSuccess(strings.TrimSpace(b.String()), out)
}

func (p *WASMPlugin) mcpReadMessage(ctx context.Context, mailboxID int64, argsRaw json.RawMessage) plugingo.ProviderResponse {
	var args struct {
		AccountID string `json:"account_id"`
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(argsRaw, &args); err != nil || !validAccountID(args.AccountID) || args.MessageID == "" || tooLongOrControl(args.MessageID, maxMessageIDLen) {
		return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
	}
	status, raw := p.mcpCallInternal(ctx, mailboxID, http.MethodGet, "/accounts/"+args.AccountID+"/messages/"+url.PathEscape(args.MessageID), "", nil)
	if status < 200 || status >= 300 {
		return plugingo.ProviderResponse{Error: mapHTTPStatusToMCPError(status)}
	}
	var out struct {
		Message *MessageDetail `json:"message"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Message == nil {
		return plugingo.ProviderResponse{Error: "SOURCE_UNAVAILABLE"}
	}
	msg := out.Message
	var b strings.Builder
	fmt.Fprintf(&b, "Subject: %s\n", msg.Subject)
	if len(msg.From) > 0 {
		fmt.Fprintf(&b, "From: %s\n", formatAddrEmails(msg.From))
	}
	if len(msg.To) > 0 {
		fmt.Fprintf(&b, "To: %s\n", formatAddrEmails(msg.To))
	}
	if len(msg.Cc) > 0 {
		fmt.Fprintf(&b, "Cc: %s\n", formatAddrEmails(msg.Cc))
	}
	if msg.Date != nil {
		fmt.Fprintf(&b, "Date: %s\n", msg.Date.UTC().Format("2006-01-02T15:04:05Z"))
	}
	body := strings.TrimSpace(msg.TextBody)
	if body == "" {
		body = strings.TrimSpace(msg.HTMLBody)
	}
	if body != "" {
		fmt.Fprintf(&b, "\n%s", body)
	}
	return mcpSuccess(strings.TrimSpace(b.String()), map[string]any{"message": msg})
}

func (p *WASMPlugin) mcpSendMessage(ctx context.Context, mailboxID int64, argsRaw json.RawMessage) plugingo.ProviderResponse {
	var args struct {
		AccountID string   `json:"account_id"`
		To        []string `json:"to"`
		Cc        []string `json:"cc"`
		Bcc       []string `json:"bcc"`
		Subject   string   `json:"subject"`
		TextBody  string   `json:"text_body"`
		HTMLBody  string   `json:"html_body"`
		InReplyTo string   `json:"in_reply_to"`
	}
	if err := json.Unmarshal(argsRaw, &args); err != nil || !validAccountID(args.AccountID) {
		return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
	}
	sendReq := SendMessageRequest{
		To:        args.To,
		Cc:        args.Cc,
		Bcc:       args.Bcc,
		Subject:   args.Subject,
		TextBody:  args.TextBody,
		HTMLBody:  args.HTMLBody,
		InReplyTo: args.InReplyTo,
	}
	if msg := validateSendRequest(sendReq); msg != "" {
		return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
	}
	status, _ := p.mcpCallInternal(ctx, mailboxID, http.MethodPost, "/accounts/"+args.AccountID+"/send", "", sendReq)
	if status < 200 || status >= 300 {
		return plugingo.ProviderResponse{Error: mapHTTPStatusToMCPError(status)}
	}
	return mcpSuccess(fmt.Sprintf("Message sent to %d recipient(s).", len(args.To)+len(args.Cc)+len(args.Bcc)), map[string]any{
		"ok":         true,
		"account_id": args.AccountID,
	})
}

func (p *WASMPlugin) mcpDeleteMessage(ctx context.Context, mailboxID int64, argsRaw json.RawMessage) plugingo.ProviderResponse {
	var args struct {
		AccountID  string   `json:"account_id"`
		MessageIDs []string `json:"message_ids"`
	}
	if err := json.Unmarshal(argsRaw, &args); err != nil || !validAccountID(args.AccountID) {
		return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
	}
	if msg := validateIDList(args.MessageIDs); msg != "" {
		return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
	}
	status, _ := p.mcpCallInternal(ctx, mailboxID, http.MethodPost, "/accounts/"+args.AccountID+"/messages/delete", "", map[string]any{
		"ids": args.MessageIDs,
	})
	if status < 200 || status >= 300 {
		return plugingo.ProviderResponse{Error: mapHTTPStatusToMCPError(status)}
	}
	return mcpSuccess(fmt.Sprintf("Deleted %d message(s).", len(args.MessageIDs)), map[string]any{
		"ok":         true,
		"account_id": args.AccountID,
		"deleted":    len(args.MessageIDs),
	})
}

func formatAddrEmails(addrs []Address) string {
	parts := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a.Name != "" && a.Email != "" {
			parts = append(parts, fmt.Sprintf("%s <%s>", a.Name, a.Email))
		} else if a.Email != "" {
			parts = append(parts, a.Email)
		}
	}
	return strings.Join(parts, ", ")
}
