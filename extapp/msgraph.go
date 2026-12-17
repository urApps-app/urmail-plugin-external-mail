package extapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

const defaultMSGraphBaseURL = "https://graph.microsoft.com/v1.0"

// MSGraphClient implements Microsoft Graph Mail API operations via Platform.DoHTTPRequest.
type MSGraphClient struct {
	platform Platform
	baseURL  string
	token    string
}

func NewMSGraphClient(platform Platform, baseURL, token string) *MSGraphClient {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = defaultMSGraphBaseURL
	}
	return &MSGraphClient{
		platform: platform,
		baseURL:  base,
		token:    token,
	}
}

func (m *MSGraphClient) doJSON(ctx context.Context, method, pathOrURL string, body any, dst any) error {
	targetURL, err := m.resolveTargetURL(pathOrURL)
	if err != nil {
		return err
	}
	headers := map[string]string{
		"Authorization": "Bearer " + m.token,
		"Accept":        "application/json",
	}
	var bodyB64 string
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyB64 = encodeB64(raw)
		headers["Content-Type"] = "application/json"
	}
	resp, err := m.platform.DoHTTPRequest(ctx, plugingo.OutboundHTTPRequest{
		Method:    method,
		URL:       targetURL,
		Headers:   headers,
		BodyB64:   bodyB64,
		TimeoutMS: 20000,
	})
	if err != nil {
		return err
	}
	if resp.Error != "" {
		return fmt.Errorf("msgraph http error: %s", resp.Error)
	}
	rawResp, err := decodeB64(resp.BodyB64)
	if err != nil {
		return err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return fmt.Errorf("msgraph api status %d: %s", resp.Status, safeErrText(string(rawResp)))
	}
	if dst != nil && len(rawResp) > 0 {
		return json.Unmarshal(rawResp, dst)
	}
	return nil
}

// resolveTargetURL permits server-relative Graph paths and absolute Graph
// URLs (such as @odata.nextLink values). Absolute URLs must use HTTPS, must
// not carry userinfo, and must have exactly the same host as the configured
// base URL; a raw prefix check would accept userinfo/host-confusion targets.
func (m *MSGraphClient) resolveTargetURL(pathOrURL string) (string, error) {
	u, err := url.Parse(pathOrURL)
	if err != nil {
		return "", fmt.Errorf("msgraph invalid request target")
	}
	if u.Scheme == "" && u.Host == "" {
		return m.baseURL + pathOrURL, nil
	}
	base, err := url.Parse(m.baseURL)
	if err != nil || base.Host == "" || !strings.EqualFold(base.Scheme, "https") {
		return "", fmt.Errorf("msgraph cursor origin mismatch")
	}
	if !strings.EqualFold(u.Scheme, "https") || u.User != nil || !strings.EqualFold(u.Host, base.Host) {
		return "", fmt.Errorf("msgraph cursor origin mismatch")
	}
	// Stay within the configured Graph API base path as well. This rejects
	// authority-confusion forms such as base/v1.0@attacker.example that a raw
	// prefix check (or a parser treating the path before '@' as userinfo) would
	// otherwise accept.
	if basePath := strings.TrimRight(base.Path, "/"); basePath != "" {
		if u.Path != basePath && !strings.HasPrefix(u.Path, basePath+"/") {
			return "", fmt.Errorf("msgraph cursor origin mismatch")
		}
	}
	return u.String(), nil
}

type msGraphFolder struct {
	ID              string `json:"id"`
	DisplayName     string `json:"displayName"`
	TotalItemCount  int    `json:"totalItemCount"`
	UnreadItemCount int    `json:"unreadItemCount"`
}

func (m *MSGraphClient) ListFolders(ctx context.Context) ([]Folder, error) {
	var resp struct {
		Value []msGraphFolder `json:"value"`
	}
	if err := m.doJSON(ctx, http.MethodGet, "/me/mailFolders?$top=100", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]Folder, 0, len(resp.Value))
	for _, f := range resp.Value {
		out = append(out, Folder{
			ID:          f.ID,
			Name:        f.DisplayName,
			SpecialUse:  msGraphFolderSpecialUse(f.DisplayName),
			TotalCount:  f.TotalItemCount,
			UnreadCount: f.UnreadItemCount,
		})
	}
	return out, nil
}

func msGraphFolderSpecialUse(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "inbox":
		return `\Inbox`
	case "sent items", "sent":
		return `\Sent`
	case "drafts":
		return `\Drafts`
	case "deleted items", "trash":
		return `\Trash`
	case "junk email", "spam":
		return `\Junk`
	default:
		return ""
	}
}

type msGraphEmailAddr struct {
	EmailAddress struct {
		Name    string `json:"name"`
		Address string `json:"address"`
	} `json:"emailAddress"`
}

type msGraphBody struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

type msGraphMessage struct {
	ID                string             `json:"id"`
	ConversationID    string             `json:"conversationId"`
	Subject           string             `json:"subject"`
	BodyPreview       string             `json:"bodyPreview"`
	IsRead            bool               `json:"isRead"`
	HasAttachments    bool               `json:"hasAttachments"`
	ReceivedDateTime  string             `json:"receivedDateTime"`
	SentDateTime      string             `json:"sentDateTime"`
	InternetMessageID string             `json:"internetMessageId"`
	From              *msGraphEmailAddr  `json:"from"`
	ToRecipients      []msGraphEmailAddr `json:"toRecipients"`
	CcRecipients      []msGraphEmailAddr `json:"ccRecipients"`
	Body              *msGraphBody       `json:"body"`
	Flag              *struct {
		FlagStatus string `json:"flagStatus"`
	} `json:"flag"`
	Removed *struct {
		Reason string `json:"reason"`
	} `json:"@removed"`
}

func (m *MSGraphClient) ListMessages(ctx context.Context, folder, query, cursor string, limit int) ([]MessageSummary, string, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	target := cursor
	if target == "" {
		q := url.Values{}
		q.Set("$top", strconv.Itoa(limit))
		if query != "" {
			// Microsoft Graph rejects combining $search with $orderby (HTTP 400 SearchWithOrderBy).
			q.Set("$search", `"`+strings.ReplaceAll(query, `"`, "")+`"`)
		} else {
			q.Set("$orderby", "receivedDateTime desc")
		}
		if folder != "" && !strings.EqualFold(folder, "ALL") {
			target = "/me/mailFolders/" + url.PathEscape(folder) + "/messages?" + q.Encode()
		} else {
			target = "/me/messages?" + q.Encode()
		}
	}
	var resp struct {
		Value    []msGraphMessage `json:"value"`
		NextLink string           `json:"@odata.nextLink"`
	}
	if err := m.doJSON(ctx, http.MethodGet, target, nil, &resp); err != nil {
		return nil, "", err
	}
	out := make([]MessageSummary, 0, len(resp.Value))
	for _, gm := range resp.Value {
		out = append(out, msGraphToSummary(gm, folder))
	}
	return out, resp.NextLink, nil
}

func (m *MSGraphClient) GetMessage(ctx context.Context, id string) (*MessageDetail, error) {
	var gm msGraphMessage
	if err := m.doJSON(ctx, http.MethodGet, "/me/messages/"+url.PathEscape(id), nil, &gm); err != nil {
		return nil, err
	}
	detail := &MessageDetail{
		MessageSummary: msGraphToSummary(gm, ""),
		Cc:             toGraphAddrs(gm.CcRecipients),
	}
	if gm.Body != nil {
		if strings.EqualFold(gm.Body.ContentType, "html") {
			detail.HTMLBody = gm.Body.Content
		} else {
			detail.TextBody = gm.Body.Content
		}
	}
	if gm.HasAttachments {
		var attResp struct {
			Value []struct {
				ID          string `json:"id"`
				Name        string `json:"name"`
				ContentType string `json:"contentType"`
				Size        int64  `json:"size"`
				ContentID   string `json:"contentId"`
				IsInline    bool   `json:"isInline"`
			} `json:"value"`
		}
		if err := m.doJSON(ctx, http.MethodGet, "/me/messages/"+url.PathEscape(id)+"/attachments?$select=id,name,contentType,size,contentId,isInline", nil, &attResp); err == nil {
			for _, a := range attResp.Value {
				detail.Attachments = append(detail.Attachments, AttachmentMeta{
					PartID:      a.ID,
					Filename:    a.Name,
					ContentType: a.ContentType,
					SizeBytes:   a.Size,
					ContentID:   a.ContentID,
					Inline:      a.IsInline,
				})
			}
		}
	}
	return detail, nil
}

func (m *MSGraphClient) MarkRead(ctx context.Context, ids []string, read bool) error {
	for _, id := range ids {
		if err := m.doJSON(ctx, http.MethodPatch, "/me/messages/"+url.PathEscape(id), map[string]any{"isRead": read}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (m *MSGraphClient) MarkStarred(ctx context.Context, ids []string, starred bool) error {
	status := "notFlagged"
	if starred {
		status = "flagged"
	}
	for _, id := range ids {
		if err := m.doJSON(ctx, http.MethodPatch, "/me/messages/"+url.PathEscape(id), map[string]any{
			"flag": map[string]string{"flagStatus": status},
		}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (m *MSGraphClient) GetAttachment(ctx context.Context, msgID, partID string) (*AttachmentDownload, error) {
	var att struct {
		Name         string `json:"name"`
		ContentType  string `json:"contentType"`
		Size         int64  `json:"size"`
		ContentBytes string `json:"contentBytes"`
	}
	if err := m.doJSON(ctx, http.MethodGet, "/me/messages/"+url.PathEscape(msgID)+"/attachments/"+url.PathEscape(partID), nil, &att); err != nil {
		return nil, err
	}
	raw, err := decodeB64(att.ContentBytes)
	if err != nil {
		return nil, fmt.Errorf("decode msgraph attachment: %w", err)
	}
	if len(raw) > MaxAttachmentBytes {
		return nil, errAttachmentTooLarge
	}
	ct := att.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	return &AttachmentDownload{
		Filename:    att.Name,
		ContentType: ct,
		SizeBytes:   int64(len(raw)),
		ContentB64:  encodeB64(raw),
	}, nil
}

// GetProfileEmail returns the authenticated Microsoft Graph user's email address.
func (m *MSGraphClient) GetProfileEmail(ctx context.Context) (string, error) {
	var me struct {
		Mail              string `json:"mail"`
		UserPrincipalName string `json:"userPrincipalName"`
	}
	if err := m.doJSON(ctx, http.MethodGet, "/me", nil, &me); err != nil {
		return "", err
	}
	if email := strings.TrimSpace(me.Mail); email != "" {
		return email, nil
	}
	return strings.TrimSpace(me.UserPrincipalName), nil
}

func (m *MSGraphClient) DeleteMessages(ctx context.Context, ids []string) error {
	for _, id := range ids {
		if err := m.doJSON(ctx, http.MethodDelete, "/me/messages/"+url.PathEscape(id), nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func (m *MSGraphClient) SendMessage(ctx context.Context, req SendMessageRequest) error {
	toRecipients := make([]map[string]any, 0, len(req.To))
	for _, addr := range req.To {
		toRecipients = append(toRecipients, map[string]any{"emailAddress": map[string]string{"address": addr}})
	}
	ccRecipients := make([]map[string]any, 0, len(req.Cc))
	for _, addr := range req.Cc {
		ccRecipients = append(ccRecipients, map[string]any{"emailAddress": map[string]string{"address": addr}})
	}
	bccRecipients := make([]map[string]any, 0, len(req.Bcc))
	for _, addr := range req.Bcc {
		bccRecipients = append(bccRecipients, map[string]any{"emailAddress": map[string]string{"address": addr}})
	}
	contentType := "Text"
	content := req.TextBody
	if req.HTMLBody != "" {
		contentType = "HTML"
		content = req.HTMLBody
	}
	msgObj := map[string]any{
		"subject":      req.Subject,
		"body":         map[string]string{"contentType": contentType, "content": content},
		"toRecipients": toRecipients,
		"ccRecipients": ccRecipients,
	}
	if len(bccRecipients) > 0 {
		msgObj["bccRecipients"] = bccRecipients
	}
	if replyTo := sanitizeHeaderValue(req.InReplyTo); replyTo != "" {
		msgObj["internetMessageHeaders"] = []map[string]string{
			{"name": "In-Reply-To", "value": replyTo},
		}
	}
	if len(req.Attachments) > 0 {
		atts := make([]map[string]any, 0, len(req.Attachments))
		for _, a := range req.Attachments {
			ct := strings.TrimSpace(a.ContentType)
			if ct == "" {
				ct = "application/octet-stream"
			}
			atts = append(atts, map[string]any{
				"@odata.type":  "#microsoft.graph.fileAttachment",
				"name":         a.Filename,
				"contentType":  ct,
				"contentBytes": a.ContentB64,
			})
		}
		msgObj["attachments"] = atts
	}
	payload := map[string]any{
		"message":         msgObj,
		"saveToSentItems": true,
	}
	return m.doJSON(ctx, http.MethodPost, "/me/sendMail", payload, nil)
}

func (m *MSGraphClient) SyncDelta(ctx context.Context, folder, cursor string, limit int, sinceUnix int64) (msgs []MessageSummary, deletedIDs []string, nextCursor string, err error) {
	msgs, deletedIDs, nextCursor, _, err = m.deltaPage(ctx, folder, cursor, limit, sinceUnix)
	return
}

func (m *MSGraphClient) deltaPage(ctx context.Context, folder, cursor string, limit int, sinceUnix int64) (msgs []MessageSummary, deletedIDs []string, nextCursor string, final bool, err error) {
	if folder == "" {
		folder = "Inbox"
	}
	target := cursor
	if target == "" {
		if limit <= 0 || limit > 100 {
			limit = 50
		}
		q := url.Values{}
		q.Set("$top", strconv.Itoa(limit))
		if sinceUnix > 0 {
			q.Set("$filter", fmt.Sprintf("receivedDateTime ge %s", time.Unix(sinceUnix, 0).UTC().Format(time.RFC3339)))
		}
		target = fmt.Sprintf("/me/mailFolders/%s/messages/delta?%s", url.PathEscape(folder), q.Encode())
	}
	var resp struct {
		Value     []msGraphMessage `json:"value"`
		NextLink  string           `json:"@odata.nextLink"`
		DeltaLink string           `json:"@odata.deltaLink"`
	}
	if err := m.doJSON(ctx, http.MethodGet, target, nil, &resp); err != nil {
		return nil, nil, "", false, err
	}
	for _, gm := range resp.Value {
		if gm.Removed != nil {
			deletedIDs = append(deletedIDs, gm.ID)
			continue
		}
		msgs = append(msgs, msGraphToSummary(gm, folder))
	}
	nextCursor = resp.DeltaLink
	if nextCursor == "" {
		nextCursor = resp.NextLink
	}
	if nextCursor == "" {
		return nil, nil, "", false, fmt.Errorf("missing Graph continuation")
	}
	return msgs, deletedIDs, nextCursor, resp.DeltaLink != "", nil
}

func msGraphToSummary(gm msGraphMessage, folder string) MessageSummary {
	s := MessageSummary{
		ProviderNativeID: gm.ID,
		ThreadID:         gm.ConversationID,
		Subject:          gm.Subject,
		Snippet:          gm.BodyPreview,
		Read:             gm.IsRead,
		HasAttachments:   gm.HasAttachments,
		MessageID:        gm.InternetMessageID,
		To:               toGraphAddrs(gm.ToRecipients),
	}
	if folder != "" {
		s.FolderLabels = []string{folder}
	}
	if gm.From != nil && gm.From.EmailAddress.Address != "" {
		s.From = []Address{{Name: gm.From.EmailAddress.Name, Email: gm.From.EmailAddress.Address}}
	}
	if gm.Flag != nil && strings.EqualFold(gm.Flag.FlagStatus, "flagged") {
		s.Starred = true
	}
	if gm.ReceivedDateTime != "" {
		if dt, err := time.Parse(time.RFC3339, gm.ReceivedDateTime); err == nil {
			utc := dt.UTC()
			s.Date = &utc
			s.InternalDate = &utc
		}
	}
	return s
}

func toGraphAddrs(in []msGraphEmailAddr) []Address {
	if len(in) == 0 {
		return nil
	}
	out := make([]Address, 0, len(in))
	for _, item := range in {
		if item.EmailAddress.Address != "" {
			out = append(out, Address{Name: item.EmailAddress.Name, Email: item.EmailAddress.Address})
		}
	}
	return out
}
