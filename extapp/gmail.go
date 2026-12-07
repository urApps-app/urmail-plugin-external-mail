package extapp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	plugingo "github.com/bushixiucai/urmail/sdk/plugin-go"
)

const defaultGmailBaseURL = "https://gmail.googleapis.com/gmail/v1"

// GmailClient implements Gmail REST API operations via Platform.DoHTTPRequest.
type GmailClient struct {
	platform Platform
	baseURL  string
	token    string
}

func NewGmailClient(platform Platform, baseURL, token string) *GmailClient {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = defaultGmailBaseURL
	}
	return &GmailClient{
		platform: platform,
		baseURL:  base,
		token:    token,
	}
}

func (g *GmailClient) doJSON(ctx context.Context, method, path string, body any, dst any) error {
	var bodyB64 string
	headers := map[string]string{
		"Authorization": "Bearer " + g.token,
		"Accept":        "application/json",
	}
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyB64 = encodeB64(raw)
		headers["Content-Type"] = "application/json"
	}
	resp, err := g.platform.DoHTTPRequest(ctx, plugingo.OutboundHTTPRequest{
		Method:    method,
		URL:       g.baseURL + path,
		Headers:   headers,
		BodyB64:   bodyB64,
		TimeoutMS: 20000,
	})
	if err != nil {
		return err
	}
	if resp.Error != "" {
		return fmt.Errorf("gmail http error: %s", resp.Error)
	}
	rawResp, err := decodeB64(resp.BodyB64)
	if err != nil {
		return err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return fmt.Errorf("gmail api status %d: %s", resp.Status, string(rawResp))
	}
	if dst != nil && len(rawResp) > 0 {
		return json.Unmarshal(rawResp, dst)
	}
	return nil
}

type gmailLabel struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Type           string `json:"type,omitempty"`
	MessagesTotal  int    `json:"messagesTotal"`
	MessagesUnread int    `json:"messagesUnread"`
}

func isHiddenGmailLabel(id string) bool {
	switch strings.ToUpper(strings.TrimSpace(id)) {
	case "CHAT", "UNREAD",
		"YELLOW_STAR", "ORANGE_STAR", "RED_STAR", "PURPLE_STAR", "BLUE_STAR", "GREEN_STAR",
		"RED_BANG", "ORANGE_GUILLEMET", "YELLOW_BANG", "GREEN_CHECK", "BLUE_INFO", "PURPLE_QUESTION":
		return true
	default:
		return false
	}
}

func (g *GmailClient) ListFolders(ctx context.Context) ([]Folder, error) {
	var resp struct {
		Labels []gmailLabel `json:"labels"`
	}
	if err := g.doJSON(ctx, http.MethodGet, "/users/me/labels", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]Folder, 0, len(resp.Labels))
	inboxIdx := -1
	for _, lbl := range resp.Labels {
		if isHiddenGmailLabel(lbl.ID) {
			continue
		}
		f := Folder{
			ID:          lbl.ID,
			Name:        lbl.Name,
			SpecialUse:  gmailLabelSpecialUse(lbl.ID),
			TotalCount:  lbl.MessagesTotal,
			UnreadCount: lbl.MessagesUnread,
		}
		if strings.EqualFold(lbl.ID, "INBOX") {
			inboxIdx = len(out)
		}
		out = append(out, f)
	}
	// Gmail's /labels list endpoint omits counts; fetch INBOX detail best-effort.
	if inboxIdx >= 0 && out[inboxIdx].UnreadCount == 0 && out[inboxIdx].TotalCount == 0 {
		var detail gmailLabel
		if err := g.doJSON(ctx, http.MethodGet, "/users/me/labels/INBOX", nil, &detail); err == nil {
			out[inboxIdx].TotalCount = detail.MessagesTotal
			out[inboxIdx].UnreadCount = detail.MessagesUnread
		}
	}
	return out, nil
}

func gmailLabelSpecialUse(id string) string {
	switch strings.ToUpper(id) {
	case "INBOX":
		return `\Inbox`
	case "SENT":
		return `\Sent`
	case "DRAFT":
		return `\Drafts`
	case "TRASH":
		return `\Trash`
	case "SPAM":
		return `\Junk`
	case "STARRED":
		return `\Flagged`
	case "IMPORTANT":
		return `\Important`
	case "CATEGORY_PERSONAL":
		return `\CategoryPersonal`
	case "CATEGORY_SOCIAL":
		return `\CategorySocial`
	case "CATEGORY_PROMOTIONS":
		return `\CategoryPromotions`
	case "CATEGORY_UPDATES":
		return `\CategoryUpdates`
	case "CATEGORY_FORUMS":
		return `\CategoryForums`
	default:
		return ""
	}
}

type gmailHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type gmailMessagePart struct {
	PartID   string             `json:"partId"`
	MimeType string             `json:"mimeType"`
	Filename string             `json:"filename"`
	Headers  []gmailHeader      `json:"headers"`
	Body     *gmailPartBody     `json:"body"`
	Parts    []gmailMessagePart `json:"parts"`
}

type gmailPartBody struct {
	AttachmentID string `json:"attachmentId"`
	Size         int64  `json:"size"`
	Data         string `json:"data"`
}

type gmailMessage struct {
	ID           string            `json:"id"`
	ThreadID     string            `json:"threadId"`
	LabelIDs     []string          `json:"labelIds"`
	Snippet      string            `json:"snippet"`
	HistoryID    string            `json:"historyId"`
	InternalDate string            `json:"internalDate"`
	SizeEstimate int64             `json:"sizeEstimate"`
	Payload      *gmailMessagePart `json:"payload"`
}

func (g *GmailClient) ListMessages(ctx context.Context, folder, query, cursor string, limit int) ([]MessageSummary, string, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	q := url.Values{}
	q.Set("maxResults", strconv.Itoa(limit))
	if folder != "" {
		q.Set("labelIds", folder)
	}
	if query != "" {
		q.Set("q", query)
	}
	if cursor != "" {
		q.Set("pageToken", cursor)
	}
	var listResp struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err := g.doJSON(ctx, http.MethodGet, "/users/me/messages?"+q.Encode(), nil, &listResp); err != nil {
		return nil, "", err
	}
	out := make([]MessageSummary, 0, len(listResp.Messages))
	for _, m := range listResp.Messages {
		var gm gmailMessage
		if err := g.doJSON(ctx, http.MethodGet, "/users/me/messages/"+url.PathEscape(m.ID)+"?format=metadata", nil, &gm); err != nil {
			continue
		}
		out = append(out, gmailToSummary(gm))
	}
	return out, listResp.NextPageToken, nil
}

func (g *GmailClient) GetMessage(ctx context.Context, id string) (*MessageDetail, error) {
	var gm gmailMessage
	if err := g.doJSON(ctx, http.MethodGet, "/users/me/messages/"+url.PathEscape(id)+"?format=full", nil, &gm); err != nil {
		return nil, err
	}
	detail := &MessageDetail{MessageSummary: gmailToSummary(gm)}
	if gm.Payload != nil {
		extractGmailPayload(gm.Payload, detail)
	}
	return detail, nil
}

func (g *GmailClient) MarkRead(ctx context.Context, ids []string, read bool) error {
	for _, id := range ids {
		body := map[string]any{}
		if read {
			body["removeLabelIds"] = []string{"UNREAD"}
		} else {
			body["addLabelIds"] = []string{"UNREAD"}
		}
		if err := g.doJSON(ctx, http.MethodPost, "/users/me/messages/"+url.PathEscape(id)+"/modify", body, nil); err != nil {
			return err
		}
	}
	return nil
}

func (g *GmailClient) MarkStarred(ctx context.Context, ids []string, starred bool) error {
	for _, id := range ids {
		body := map[string]any{}
		if starred {
			body["addLabelIds"] = []string{"STARRED"}
		} else {
			body["removeLabelIds"] = []string{"STARRED"}
		}
		if err := g.doJSON(ctx, http.MethodPost, "/users/me/messages/"+url.PathEscape(id)+"/modify", body, nil); err != nil {
			return err
		}
	}
	return nil
}

func (g *GmailClient) GetAttachment(ctx context.Context, msgID, partID string) (*AttachmentDownload, error) {
	var attResp struct {
		Size int64  `json:"size"`
		Data string `json:"data"`
	}
	if err := g.doJSON(ctx, http.MethodGet, "/users/me/messages/"+url.PathEscape(msgID)+"/attachments/"+url.PathEscape(partID), nil, &attResp); err != nil {
		return nil, err
	}
	raw, err := decodeBase64URL(attResp.Data)
	if err != nil {
		return nil, fmt.Errorf("decode gmail attachment: %w", err)
	}
	if len(raw) > MaxAttachmentBytes {
		return nil, errAttachmentTooLarge
	}
	filename := partID
	contentType := "application/octet-stream"
	if detail, err := g.GetMessage(ctx, msgID); err == nil && detail != nil {
		for _, a := range detail.Attachments {
			if a.PartID == partID {
				if a.Filename != "" {
					filename = a.Filename
				}
				if a.ContentType != "" {
					contentType = a.ContentType
				}
				break
			}
		}
	}
	return &AttachmentDownload{
		Filename:    filename,
		ContentType: contentType,
		SizeBytes:   int64(len(raw)),
		ContentB64:  encodeB64(raw),
	}, nil
}

func (g *GmailClient) DeleteMessages(ctx context.Context, ids []string) error {
	for _, id := range ids {
		if err := g.doJSON(ctx, http.MethodPost, "/users/me/messages/"+url.PathEscape(id)+"/trash", map[string]any{}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (g *GmailClient) SendMessage(ctx context.Context, from string, req SendMessageRequest) (string, error) {
	rawMIME := buildRFC2822Message(from, req)
	payload := map[string]string{
		"raw": base64.RawURLEncoding.EncodeToString(rawMIME),
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := g.doJSON(ctx, http.MethodPost, "/users/me/messages/send", payload, &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

func (g *GmailClient) SyncDelta(ctx context.Context, folder, startHistoryID string, limit int) (msgs []MessageSummary, deletedIDs []string, nextHistoryID string, err error) {
	if folder == "" {
		folder = "INBOX"
	}
	if startHistoryID == "" {
		// Initial sync: fetch recent messages and use the profile's historyId.
		list, _, err := g.ListMessages(ctx, folder, "", "", limit)
		if err != nil {
			return nil, nil, "", err
		}
		var prof struct {
			HistoryID string `json:"historyId"`
		}
		_ = g.doJSON(ctx, http.MethodGet, "/users/me/profile", nil, &prof)
		return list, nil, prof.HistoryID, nil
	}

	q := url.Values{}
	q.Set("startHistoryId", startHistoryID)
	if limit > 0 {
		q.Set("maxResults", strconv.Itoa(limit))
	}
	var histResp struct {
		History []struct {
			MessagesAdded []struct {
				Message gmailMessage `json:"message"`
			} `json:"messagesAdded"`
			MessagesDeleted []struct {
				Message gmailMessage `json:"message"`
			} `json:"messagesDeleted"`
		} `json:"history"`
		HistoryID string `json:"historyId"`
	}
	if err := g.doJSON(ctx, http.MethodGet, "/users/me/history?"+q.Encode(), nil, &histResp); err != nil {
		return nil, nil, "", err
	}
	seenUpsert := make(map[string]struct{})
	for _, h := range histResp.History {
		for _, added := range h.MessagesAdded {
			if _, ok := seenUpsert[added.Message.ID]; ok {
				continue
			}
			seenUpsert[added.Message.ID] = struct{}{}
			var gm gmailMessage
			if err := g.doJSON(ctx, http.MethodGet, "/users/me/messages/"+url.PathEscape(added.Message.ID)+"?format=metadata", nil, &gm); err == nil {
				msgs = append(msgs, gmailToSummary(gm))
			}
		}
		for _, del := range h.MessagesDeleted {
			deletedIDs = append(deletedIDs, del.Message.ID)
		}
	}
	nextHistoryID = histResp.HistoryID
	if nextHistoryID == "" {
		nextHistoryID = startHistoryID
	}
	return msgs, deletedIDs, nextHistoryID, nil
}

func gmailToSummary(gm gmailMessage) MessageSummary {
	s := MessageSummary{
		ProviderNativeID: gm.ID,
		ThreadID:         gm.ThreadID,
		FolderLabels:     gm.LabelIDs,
		Snippet:          html.UnescapeString(gm.Snippet),
		SizeBytes:        gm.SizeEstimate,
		Read:             true,
	}
	for _, lbl := range gm.LabelIDs {
		if strings.EqualFold(lbl, "UNREAD") {
			s.Read = false
		}
		if strings.EqualFold(lbl, "STARRED") {
			s.Starred = true
		}
	}
	if ms, err := strconv.ParseInt(gm.InternalDate, 10, 64); err == nil && ms > 0 {
		t := time.UnixMilli(ms).UTC()
		s.InternalDate = &t
		s.Date = &t
	}
	if gm.Payload != nil {
		for _, h := range gm.Payload.Headers {
			switch strings.ToLower(h.Name) {
			case "subject":
				s.Subject = h.Value
			case "from":
				s.From = parseAddressList(h.Value)
			case "to":
				s.To = parseAddressList(h.Value)
			case "message-id":
				s.MessageID = h.Value
			case "in-reply-to":
				s.InReplyTo = h.Value
			}
		}
		s.HasAttachments = hasGmailAttachment(gm.Payload)
	}
	return s
}

func hasGmailAttachment(part *gmailMessagePart) bool {
	if part == nil {
		return false
	}
	if part.Filename != "" && part.Body != nil && part.Body.AttachmentID != "" {
		return true
	}
	for i := range part.Parts {
		if hasGmailAttachment(&part.Parts[i]) {
			return true
		}
	}
	return false
}

func extractGmailPayload(part *gmailMessagePart, detail *MessageDetail) {
	if part == nil {
		return
	}
	if part.Filename != "" && part.Body != nil {
		detail.HasAttachments = true
		detail.Attachments = append(detail.Attachments, AttachmentMeta{
			PartID:      part.Body.AttachmentID,
			Filename:    part.Filename,
			ContentType: part.MimeType,
			SizeBytes:   part.Body.Size,
		})
	}
	if part.Body != nil && part.Body.Data != "" {
		if raw, err := decodeBase64URL(part.Body.Data); err == nil {
			switch strings.ToLower(part.MimeType) {
			case "text/plain":
				if detail.TextBody == "" {
					detail.TextBody = string(raw)
				}
			case "text/html":
				if detail.HTMLBody == "" {
					detail.HTMLBody = string(raw)
				}
			}
		}
	}
	for i := range part.Parts {
		extractGmailPayload(&part.Parts[i], detail)
	}
}

// GetProfileEmail returns the authenticated Gmail user's email address.
func (g *GmailClient) GetProfileEmail(ctx context.Context) (string, error) {
	var prof struct {
		EmailAddress string `json:"emailAddress"`
	}
	if err := g.doJSON(ctx, http.MethodGet, "/users/me/profile", nil, &prof); err != nil {
		return "", err
	}
	return strings.TrimSpace(prof.EmailAddress), nil
}
