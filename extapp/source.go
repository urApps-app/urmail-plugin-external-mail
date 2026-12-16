package extapp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

// OnSource dispatches source.mail@1 operations using the authenticated mailbox
// supplied by the host. The caller cannot supply the mailbox through the payload.
func (p *WASMPlugin) OnSource(ctx context.Context, req plugingo.ProviderRequest) plugingo.ProviderResponse {
	if req.Contract != plugingo.ProviderMailSource || req.ID != "external-mail" || req.MailboxID <= 0 {
		return plugingo.ProviderResponse{Error: "SOURCE_FORBIDDEN"}
	}
	// Verify the mailbox source.mail grant is still active before serving any
	// operation; a revoked grant must yield SOURCE_FORBIDDEN even though the
	// internal HTTP dispatcher would also refuse (X-1549a1f1ea).
	if !p.sync.mailboxSourceEnabled(ctx, req.MailboxID) {
		return plugingo.ProviderResponse{Error: "SOURCE_FORBIDDEN"}
	}
	var in struct {
		AccountID string `json:"account_id"`
		Folder    string `json:"folder"`
		Query     string `json:"q"`
		Cursor    string `json:"cursor"`
		Limit     int    `json:"limit"`
		MessageID string `json:"message_id"`
		PartID    string `json:"part_id"`
	}
	if len(req.Payload) > 0 && json.Unmarshal(req.Payload, &in) != nil {
		return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
	}
	method, route := http.MethodGet, "/accounts"
	query := url.Values{}
	if req.Operation != "accounts" {
		if !validAccountID(in.AccountID) {
			return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
		}
		route += "/" + in.AccountID
		switch req.Operation {
		case "folders":
			route += "/folders"
		case "list":
			route += "/messages"
			query.Set("folder", in.Folder)
			query.Set("q", in.Query)
			query.Set("cursor", in.Cursor)
			query.Set("limit", strconv.Itoa(in.Limit))
			// Use the upstream cursor from the first page, even when an indexed page exists.
			query.Set("refresh", "1")
		case "read", "attachment":
			if in.MessageID == "" || tooLongOrControl(in.MessageID, maxMessageIDLen) {
				return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
			}
			route += "/messages/" + url.PathEscape(in.MessageID)
			if req.Operation == "attachment" {
				if in.PartID == "" || tooLongOrControl(in.PartID, maxMessageIDLen) {
					return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
				}
				route += "/attachments/" + url.PathEscape(in.PartID)
			}
		case "mark_read":
			method, route = http.MethodPost, route+"/messages/read"
		case "mark_starred":
			method, route = http.MethodPost, route+"/messages/star"
		case "delete":
			method, route = http.MethodPost, route+"/messages/delete"
		case "send":
			method, route = http.MethodPost, route+"/send"
		default:
			return plugingo.ProviderResponse{Error: "UNKNOWN_OPERATION"}
		}
	}
	httpReq := plugingo.HTTPRequest{Method: method, Path: route, Query: query.Encode(), Headers: map[string]string{
		"X-Urmail-Mailbox-ID": strconv.FormatInt(req.MailboxID, 10),
	}}
	if method == http.MethodPost {
		httpReq.BodyB64 = base64.StdEncoding.EncodeToString(req.Payload)
	}
	res := p.HandleHTTP(ctx, httpReq)
	if res.Status < 200 || res.Status >= 300 {
		switch res.Status {
		case http.StatusNotFound:
			return plugingo.ProviderResponse{Error: "NOT_FOUND"}
		case http.StatusBadRequest:
			return plugingo.ProviderResponse{Error: "INVALID_PARAMS"}
		case http.StatusForbidden:
			return plugingo.ProviderResponse{Error: "SOURCE_FORBIDDEN"}
		case http.StatusUnauthorized:
			return plugingo.ProviderResponse{Error: "REAUTH_REQUIRED"}
		default:
			return plugingo.ProviderResponse{Error: "SOURCE_UNAVAILABLE"}
		}
	}
	data, err := base64.StdEncoding.DecodeString(res.BodyB64)
	if err != nil || !json.Valid(data) {
		return plugingo.ProviderResponse{Error: "SOURCE_UNAVAILABLE"}
	}
	return plugingo.ProviderResponse{OK: true, Data: data}
}
