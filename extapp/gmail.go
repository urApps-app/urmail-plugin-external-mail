package extapp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

const (
	defaultGmailBaseURL  = "https://gmail.googleapis.com/gmail/v1"
	defaultGmailBatchURL = "https://gmail.googleapis.com/batch/gmail/v1"
	gmailMetadataQuery   = "format=metadata&metadataHeaders=Subject&metadataHeaders=From&metadataHeaders=To&metadataHeaders=Date&metadataHeaders=Message-Id&metadataHeaders=In-Reply-To"
)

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
		return fmt.Errorf("gmail api status %d: %s", resp.Status, safeErrText(string(rawResp)))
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
	ids := make([]string, 0, len(listResp.Messages))
	for _, m := range listResp.Messages {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	out, err := g.fetchMetadataList(ctx, ids)
	if err != nil {
		return nil, "", err
	}
	return out, listResp.NextPageToken, nil
}

func (g *GmailClient) fetchMetadataList(ctx context.Context, ids []string) ([]MessageSummary, error) {
	if len(ids) == 0 {
		return []MessageSummary{}, nil
	}
	if len(ids) > 1 {
		if msgs, err := g.batchFetchMetadata(ctx, ids); err == nil && len(msgs) == len(ids) {
			missing := map[string]int{}
			for _, id := range ids {
				missing[id]++
			}
			for _, msg := range msgs {
				missing[msg.ProviderNativeID]--
			}
			complete := true
			for _, n := range missing {
				if n != 0 {
					complete = false
					break
				}
			}
			if complete {
				return msgs, nil
			}
		}
	}
	return g.fetchMetadataSequential(ctx, ids)
}

func (g *GmailClient) fetchMetadataSequential(ctx context.Context, ids []string) ([]MessageSummary, error) {
	out := make([]MessageSummary, 0, len(ids))
	for _, id := range ids {
		var gm gmailMessage
		if err := g.doJSON(ctx, http.MethodGet, "/users/me/messages/"+url.PathEscape(id)+"?"+gmailMetadataQuery, nil, &gm); err != nil {
			return nil, err
		}
		if gm.ID != id {
			return nil, fmt.Errorf("gmail metadata mismatch")
		}
		out = append(out, gmailToSummary(gm))
	}
	return out, nil
}

func (g *GmailClient) batchURL() string {
	if g.baseURL == "" || g.baseURL == defaultGmailBaseURL {
		return defaultGmailBatchURL
	}
	if strings.HasSuffix(g.baseURL, "/gmail/v1") {
		return strings.TrimSuffix(g.baseURL, "/gmail/v1") + "/batch/gmail/v1"
	}
	return g.baseURL + "/batch/gmail/v1"
}

func (g *GmailClient) batchFetchMetadata(ctx context.Context, ids []string) ([]MessageSummary, error) {
	const maxBatch = 50
	out := make([]MessageSummary, 0, len(ids))
	for start := 0; start < len(ids); start += maxBatch {
		end := start + maxBatch
		if end > len(ids) {
			end = len(ids)
		}
		chunk, err := g.batchFetchMetadataChunk(ctx, ids[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, chunk...)
	}
	return out, nil
}

func (g *GmailClient) batchFetchMetadataChunk(ctx context.Context, ids []string) ([]MessageSummary, error) {
	boundary := fmt.Sprintf("urmail_batch_%d", time.Now().UnixNano())
	var reqBuf bytes.Buffer
	for i, id := range ids {
		fmt.Fprintf(&reqBuf, "--%s\r\n", boundary)
		fmt.Fprintf(&reqBuf, "Content-Type: application/http\r\n")
		fmt.Fprintf(&reqBuf, "Content-ID: <item-%d>\r\n\r\n", i)
		fmt.Fprintf(&reqBuf, "GET /gmail/v1/users/me/messages/%s?%s HTTP/1.1\r\n\r\n", url.PathEscape(id), gmailMetadataQuery)
	}
	fmt.Fprintf(&reqBuf, "--%s--\r\n", boundary)

	resp, err := g.platform.DoHTTPRequest(ctx, plugingo.OutboundHTTPRequest{
		Method: http.MethodPost,
		URL:    g.batchURL(),
		Headers: map[string]string{
			"Authorization": "Bearer " + g.token,
			"Content-Type":  "multipart/mixed; boundary=" + boundary,
		},
		BodyB64:   encodeB64(reqBuf.Bytes()),
		TimeoutMS: 25000,
	})
	if err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("gmail batch error: %s", resp.Error)
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return nil, fmt.Errorf("gmail batch status %d", resp.Status)
	}
	rawResp, err := decodeB64(resp.BodyB64)
	if err != nil {
		return nil, err
	}
	var ct string
	for k, v := range resp.Headers {
		if strings.EqualFold(k, "Content-Type") {
			ct = v
			break
		}
	}
	_, params, err := mime.ParseMediaType(ct)
	if err != nil || params["boundary"] == "" {
		return nil, fmt.Errorf("invalid gmail batch content-type %q", ct)
	}

	mr := multipart.NewReader(bytes.NewReader(rawResp), params["boundary"])
	byIdx := make(map[int]MessageSummary, len(ids))
	seqIdx := 0
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		partBytes, err := io.ReadAll(part)
		_ = part.Close()
		if err != nil {
			continue
		}
		idx := seqIdx
		seqIdx++
		if cid := part.Header.Get("Content-ID"); cid != "" {
			cid = strings.Trim(cid, "<>")
			if strings.HasPrefix(cid, "response-item-") {
				if n, convErr := strconv.Atoi(strings.TrimPrefix(cid, "response-item-")); convErr == nil {
					idx = n
				}
			} else if strings.HasPrefix(cid, "item-") {
				if n, convErr := strconv.Atoi(strings.TrimPrefix(cid, "item-")); convErr == nil {
					idx = n
				}
			}
		}
		httpResp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(partBytes)), nil)
		if err != nil {
			continue
		}
		bodyBytes, readErr := io.ReadAll(httpResp.Body)
		_ = httpResp.Body.Close()
		if readErr != nil || httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
			continue
		}
		var gm gmailMessage
		if err := json.Unmarshal(bodyBytes, &gm); err != nil {
			continue
		}
		byIdx[idx] = gmailToSummary(gm)
	}

	out := make([]MessageSummary, 0, len(byIdx))
	for i := range ids {
		if m, ok := byIdx[i]; ok {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("gmail batch returned 0 parsed messages")
	}
	return out, nil
}

func (g *GmailClient) GetMessage(ctx context.Context, id string) (*MessageDetail, error) {
	var gm gmailMessage
	if err := g.doJSON(ctx, http.MethodGet, "/users/me/messages/"+url.PathEscape(id)+"?format=full", nil, &gm); err != nil {
		return nil, err
	}
	detail := &MessageDetail{MessageSummary: gmailToSummary(gm)}
	if gm.Payload != nil {
		extractGmailPayload(gm.Payload, detail, &mimeParseState{})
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
	rawMIME := buildRFC2822Message(from, req, true)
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

func (g *GmailClient) initialSync(ctx context.Context, folder string, limit int, sinceUnix int64) ([]MessageSummary, []string, string, bool, error) {
	query := ""
	if sinceUnix > 0 {
		query = fmt.Sprintf("after:%d", sinceUnix)
	}
	var prof struct {
		HistoryID string `json:"historyId"`
	}
	if err := g.doJSON(ctx, http.MethodGet, "/users/me/profile", nil, &prof); err != nil {
		return nil, nil, "", false, err
	}
	if prof.HistoryID == "" {
		return nil, nil, "", false, fmt.Errorf("missing Gmail history baseline")
	}
	list, next, err := g.ListMessages(ctx, folder, query, "", limit)
	if err != nil {
		return nil, nil, "", false, err
	}
	if next != "" {
		return nil, nil, "", false, errHistoryRestart
	}
	return list, nil, prof.HistoryID, true, nil
}

func (g *GmailClient) SyncDelta(ctx context.Context, folder, startHistoryID string, limit int, sinceUnix int64) (msgs []MessageSummary, deletedIDs []string, nextHistoryID string, fullResync bool, err error) {
	if folder == "" {
		folder = "INBOX"
	}
	if startHistoryID == "" {
		return g.initialSync(ctx, folder, limit, sinceUnix)
	}

	const maxHistoryPages = 20
	state := make(map[string]string) // id -> "upsert" | "delete"
	var order []string
	recordState := func(id, action string) {
		if id == "" {
			return
		}
		if _, seen := state[id]; !seen {
			order = append(order, id)
		}
		state[id] = action
	}

	pageToken := ""
	lastPageToken := ""
	truncated := false
	nextHistoryID = startHistoryID
	for page := 0; page < maxHistoryPages; page++ {
		q := url.Values{}
		q.Set("startHistoryId", startHistoryID)
		q.Set("labelId", folder)
		if limit > 0 {
			q.Set("maxResults", strconv.Itoa(limit))
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		lastPageToken = "" // cleared each iteration; refilled when the page has more
		var histResp struct {
			History []struct {
				MessagesAdded []struct {
					Message gmailMessage `json:"message"`
				} `json:"messagesAdded"`
				MessagesDeleted []struct {
					Message gmailMessage `json:"message"`
				} `json:"messagesDeleted"`
				LabelsAdded []struct {
					Message  gmailMessage `json:"message"`
					LabelIDs []string     `json:"labelIds"`
				} `json:"labelsAdded"`
				LabelsRemoved []struct {
					Message  gmailMessage `json:"message"`
					LabelIDs []string     `json:"labelIds"`
				} `json:"labelsRemoved"`
			} `json:"history"`
			HistoryID     string `json:"historyId"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := g.doJSON(ctx, http.MethodGet, "/users/me/history?"+q.Encode(), nil, &histResp); err != nil {
			// Gmail returns 404 when startHistoryId is expired (~7 days). Reset cursor and do a full resync.
			if strings.Contains(err.Error(), "gmail api status 404") {
				return g.initialSync(ctx, folder, limit, sinceUnix)
			}
			return nil, nil, "", false, err
		}
		if histResp.HistoryID != "" {
			nextHistoryID = histResp.HistoryID
		}
		for _, h := range histResp.History {
			for _, added := range h.MessagesAdded {
				recordState(added.Message.ID, "upsert")
			}
			for _, del := range h.MessagesDeleted {
				recordState(del.Message.ID, "delete")
			}
			for _, la := range h.LabelsAdded {
				recordState(la.Message.ID, "upsert")
			}
			for _, lr := range h.LabelsRemoved {
				removedFolder := false
				for _, lbl := range lr.LabelIDs {
					if strings.EqualFold(lbl, folder) {
						removedFolder = true
						break
					}
				}
				if removedFolder {
					recordState(lr.Message.ID, "delete")
				} else {
					recordState(lr.Message.ID, "upsert")
				}
			}
		}
		if histResp.NextPageToken == "" {
			break
		}
		pageToken = histResp.NextPageToken
		lastPageToken = histResp.NextPageToken
	}
	// A still-non-empty page token means the history was truncated by the
	// page cap: advancing the cursor now would silently lose events
	// (X-577eef670d). Surface an error so the caller retries without moving
	// the cursor.
	if lastPageToken != "" {
		truncated = true
	}

	var upsertIDs []string
	for _, id := range order {
		switch state[id] {
		case "upsert":
			upsertIDs = append(upsertIDs, id)
		case "delete":
			deletedIDs = append(deletedIDs, id)
		}
	}
	if len(upsertIDs) > 0 {
		// Propagate metadata fetch failures: returning success here would
		// advance the cursor past messages that were never fetched
		// (X-577eef670d).
		fetched, fetchErr := g.fetchMetadataList(ctx, upsertIDs)
		if fetchErr != nil {
			return nil, nil, "", false, fetchErr
		}
		msgs = append(msgs, fetched...)
	}
	if truncated {
		return nil, nil, "", false, fmt.Errorf("gmail history truncated after %d pages", maxHistoryPages)
	}
	return msgs, deletedIDs, nextHistoryID, false, nil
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
		s.HasAttachments = hasGmailAttachment(gm.Payload, 0)
	}
	return s
}

// Gmail payload parse bounds (X-3863e065bc): recursion depth, attachment
// count, per-part decoded size, and total decoded text are all capped.
const (
	maxGmailPartDepth   = 10
	maxGmailAttachments = 64
	maxGmailPartBytes   = 8 << 20  // per decoded part
	maxGmailTotalBytes  = 16 << 20 // total decoded text per message
)

func hasGmailAttachment(part *gmailMessagePart, depth int) bool {
	if part == nil || depth >= maxGmailPartDepth {
		return false
	}
	if part.Filename != "" && part.Body != nil && part.Body.AttachmentID != "" {
		return true
	}
	for i := range part.Parts {
		if hasGmailAttachment(&part.Parts[i], depth+1) {
			return true
		}
	}
	return false
}

func extractGmailPayload(part *gmailMessagePart, detail *MessageDetail, st *mimeParseState) {
	if part == nil || st == nil || st.depth >= maxGmailPartDepth {
		return
	}
	if part.Filename != "" && part.Body != nil {
		if st.attachments < maxGmailAttachments {
			st.attachments++
			detail.HasAttachments = true
			detail.Attachments = append(detail.Attachments, AttachmentMeta{
				PartID:      part.Body.AttachmentID,
				Filename:    part.Filename,
				ContentType: part.MimeType,
				SizeBytes:   part.Body.Size,
			})
		}
	}
	if part.Body != nil && part.Body.Data != "" {
		if raw, err := decodeBase64URL(part.Body.Data); err == nil {
			if len(raw) > maxGmailPartBytes {
				raw = raw[:maxGmailPartBytes]
			}
			if st.bodyBytes+len(raw) <= maxGmailTotalBytes {
				st.bodyBytes += len(raw)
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
	}
	st.depth++
	for i := range part.Parts {
		extractGmailPayload(&part.Parts[i], detail, st)
	}
	st.depth--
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
