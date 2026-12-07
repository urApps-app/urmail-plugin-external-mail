package extapp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	plugingo "github.com/bushixiucai/urmail/sdk/plugin-go"
)

// IMAPSMTPClient implements generic external IMAP/SMTP operations via
// Platform.MailIMAPOp and Platform.MailSMTPSend host functions.
type IMAPSMTPClient struct {
	platform Platform
	acct     LinkedAccount
}

func NewIMAPSMTPClient(platform Platform, acct LinkedAccount) *IMAPSMTPClient {
	return &IMAPSMTPClient{platform: platform, acct: acct}
}

func (c *IMAPSMTPClient) baseIMAPReq(op string) plugingo.IMAPOpRequest {
	user := strings.TrimSpace(c.acct.Username)
	if user == "" {
		user = strings.TrimSpace(c.acct.Email)
	}
	authMethod := "plain"
	if c.acct.AccessToken != "" && c.acct.Password == "" {
		authMethod = "xoauth2"
	}
	return plugingo.IMAPOpRequest{
		Host:        c.acct.IMAPHost,
		Port:        c.acct.IMAPPort,
		TLSMode:     c.acct.IMAPTLSMode,
		Username:    user,
		Password:    c.acct.Password,
		AccessToken: c.acct.AccessToken,
		AuthMethod:  authMethod,
		Op:          op,
	}
}

func (c *IMAPSMTPClient) ListFolders(ctx context.Context) ([]Folder, error) {
	req := c.baseIMAPReq("list_folders")
	resp, err := c.platform.MailIMAPOp(ctx, req)
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		return nil, errors.New(resp.Error)
	}
	out := make([]Folder, 0, len(resp.Folders))
	for _, f := range resp.Folders {
		if hasIMAPFlag(f.Flags, `\Noselect`) {
			continue
		}
		out = append(out, Folder{
			ID:          f.Name,
			Name:        decodeIMAPModifiedUTF7(f.Name),
			Delimiter:   f.Delimiter,
			SpecialUse:  extractIMAPSpecialUse(f.Flags),
			Flags:       f.Flags,
			TotalCount:  f.Total,
			UnreadCount: f.Unread,
			UIDValidity: f.UIDValidity,
		})
	}
	return out, nil
}

func hasIMAPFlag(flags []string, target string) bool {
	for _, f := range flags {
		if strings.EqualFold(strings.TrimSpace(f), target) {
			return true
		}
	}
	return false
}

func extractIMAPSpecialUse(flags []string) string {
	for _, f := range flags {
		switch strings.ToLower(strings.TrimSpace(f)) {
		case `\inbox`:
			return `\Inbox`
		case `\sent`:
			return `\Sent`
		case `\drafts`:
			return `\Drafts`
		case `\trash`:
			return `\Trash`
		case `\junk`:
			return `\Junk`
		case `\archive`:
			return `\Archive`
		case `\flagged`:
			return `\Flagged`
		case `\important`:
			return `\Important`
		}
	}
	return ""
}

func (c *IMAPSMTPClient) ListMessages(ctx context.Context, folder, cursor string, limit, offset int) ([]MessageSummary, string, int, error) {
	if folder == "" {
		folder = "INBOX"
	}
	req := c.baseIMAPReq("fetch_headers")
	req.Folder = folder
	req.Limit = limit
	req.Offset = offset
	if strings.HasPrefix(cursor, "before:") {
		if ts, err := strconv.ParseInt(strings.TrimPrefix(cursor, "before:"), 10, 64); err == nil && ts > 0 {
			req.BeforeUnix = ts
		}
	}
	resp, err := c.platform.MailIMAPOp(ctx, req)
	if err != nil {
		return nil, "", 0, err
	}
	if !resp.OK {
		return nil, "", 0, errors.New(resp.Error)
	}
	out := make([]MessageSummary, 0, len(resp.Messages))
	var oldestUnix int64
	for _, m := range resp.Messages {
		sum := imapMsgToSummary(folder, m)
		if ts := msgSortUnix(sum); ts > 0 && (oldestUnix == 0 || ts < oldestUnix) {
			oldestUnix = ts
		}
		out = append(out, sum)
	}
	var nextCursor string
	if len(out) >= limit && oldestUnix > 0 && (req.BeforeUnix == 0 || oldestUnix < req.BeforeUnix) {
		nextCursor = fmt.Sprintf("before:%d", oldestUnix)
	}
	return out, nextCursor, resp.Total, nil
}

func (c *IMAPSMTPClient) FetchRawMessage(ctx context.Context, nativeID string) ([]byte, MessageSummary, error) {
	folder, uid, err := parseIMAPNativeID(nativeID)
	if err != nil {
		return nil, MessageSummary{}, err
	}
	req := c.baseIMAPReq("fetch_body")
	req.Folder = folder
	req.UID = uid
	resp, err := c.platform.MailIMAPOp(ctx, req)
	if err != nil {
		return nil, MessageSummary{}, err
	}
	if !resp.OK {
		return nil, MessageSummary{}, errors.New(resp.Error)
	}
	raw, err := decodeB64(resp.BodyB64)
	if err != nil {
		return nil, MessageSummary{}, err
	}
	var summary MessageSummary
	if len(resp.Messages) > 0 {
		summary = imapMsgToSummary(folder, resp.Messages[0])
	} else {
		summary = MessageSummary{ProviderNativeID: nativeID, FolderLabels: []string{folder}}
	}
	return raw, summary, nil
}

func (c *IMAPSMTPClient) GetMessage(ctx context.Context, nativeID string) (*MessageDetail, error) {
	raw, summary, err := c.FetchRawMessage(ctx, nativeID)
	if err != nil {
		return nil, err
	}
	detail := parseRawRFC2822Detail(raw, summary)
	return &detail, nil
}

func (c *IMAPSMTPClient) MarkRead(ctx context.Context, nativeIDs []string, read bool) error {
	byFolder := groupIMAPNativeIDs(nativeIDs)
	for folder, uids := range byFolder {
		req := c.baseIMAPReq("mark_read")
		req.Folder = folder
		req.UIDs = uids
		req.Read = read
		resp, err := c.platform.MailIMAPOp(ctx, req)
		if err != nil {
			return err
		}
		if !resp.OK {
			return errors.New(resp.Error)
		}
	}
	return nil
}

func (c *IMAPSMTPClient) MarkStarred(ctx context.Context, nativeIDs []string, starred bool) error {
	byFolder := groupIMAPNativeIDs(nativeIDs)
	for folder, uids := range byFolder {
		req := c.baseIMAPReq("set_starred")
		req.Folder = folder
		req.UIDs = uids
		req.Starred = starred
		resp, err := c.platform.MailIMAPOp(ctx, req)
		if err != nil {
			return err
		}
		if !resp.OK {
			return errors.New(resp.Error)
		}
	}
	return nil
}

func (c *IMAPSMTPClient) DeleteMessages(ctx context.Context, nativeIDs []string) error {
	byFolder := groupIMAPNativeIDs(nativeIDs)
	for folder, uids := range byFolder {
		req := c.baseIMAPReq("delete")
		req.Folder = folder
		req.UIDs = uids
		resp, err := c.platform.MailIMAPOp(ctx, req)
		if err != nil {
			return err
		}
		if !resp.OK {
			return errors.New(resp.Error)
		}
	}
	return nil
}

func (c *IMAPSMTPClient) SendMessage(ctx context.Context, from string, sendReq SendMessageRequest) error {
	user := strings.TrimSpace(c.acct.Username)
	if user == "" {
		user = strings.TrimSpace(c.acct.Email)
	}
	if from == "" {
		from = c.acct.Email
	}
	authMethod := "plain"
	if c.acct.AccessToken != "" && c.acct.Password == "" {
		authMethod = "xoauth2"
	}
	rawMIME := buildRFC2822Message(from, sendReq)
	var smtpAtts []plugingo.SMTPAttachment
	if len(sendReq.Attachments) > 0 {
		smtpAtts = make([]plugingo.SMTPAttachment, 0, len(sendReq.Attachments))
		for _, a := range sendReq.Attachments {
			smtpAtts = append(smtpAtts, plugingo.SMTPAttachment{
				Filename:    a.Filename,
				ContentType: a.ContentType,
				ContentB64:  a.ContentB64,
			})
		}
	}
	resp, err := c.platform.MailSMTPSend(ctx, plugingo.SMTPSendRequest{
		Host:          c.acct.SMTPHost,
		Port:          c.acct.SMTPPort,
		TLSMode:       c.acct.SMTPTLSMode,
		Username:      user,
		Password:      c.acct.Password,
		AccessToken:   c.acct.AccessToken,
		AuthMethod:    authMethod,
		From:          from,
		To:            sendReq.To,
		Cc:            sendReq.Cc,
		Bcc:           sendReq.Bcc,
		Subject:       sendReq.Subject,
		TextBody:      sendReq.TextBody,
		HTMLBody:      sendReq.HTMLBody,
		InReplyTo:     sendReq.InReplyTo,
		Attachments:   smtpAtts,
		RawMessageB64: encodeB64(rawMIME),
	})
	if err != nil {
		return err
	}
	if !resp.OK {
		return errors.New(resp.Error)
	}
	return nil
}

func (c *IMAPSMTPClient) SyncDelta(ctx context.Context, folder string, cursor SyncCursorState, limit int) ([]MessageSummary, SyncCursorState, error) {
	if folder == "" {
		folder = "INBOX"
	}
	req := c.baseIMAPReq("sync_uids")
	req.Folder = folder
	req.SinceUID = cursor.LastUID
	req.UIDValidity = cursor.UIDValidity
	req.Limit = limit
	resp, err := c.platform.MailIMAPOp(ctx, req)
	if err != nil {
		return nil, cursor, err
	}
	if !resp.OK {
		return nil, cursor, errors.New(resp.Error)
	}
	maxUID := cursor.LastUID
	if resp.UIDValidity != 0 && resp.UIDValidity != cursor.UIDValidity {
		maxUID = 0
	}
	msgs := make([]MessageSummary, 0, len(resp.Messages))
	for _, m := range resp.Messages {
		if m.UID > maxUID {
			maxUID = m.UID
		}
		msgs = append(msgs, imapMsgToSummary(folder, m))
	}
	next := SyncCursorState{
		Folder:      folder,
		UIDValidity: resp.UIDValidity,
		LastUID:     maxUID,
		UpdatedUnix: c.platform.NowUnix(),
	}
	return msgs, next, nil
}

func formatIMAPNativeID(folder string, uid uint32) string {
	return fmt.Sprintf("%s:%d", folder, uid)
}

func parseIMAPNativeID(nativeID string) (string, uint32, error) {
	idx := strings.LastIndexByte(nativeID, ':')
	if idx <= 0 || idx == len(nativeID)-1 {
		if uid, err := strconv.ParseUint(nativeID, 10, 32); err == nil && uid > 0 {
			return "INBOX", uint32(uid), nil
		}
		return "", 0, fmt.Errorf("invalid imap native id %q", nativeID)
	}
	folder := nativeID[:idx]
	uid, err := strconv.ParseUint(nativeID[idx+1:], 10, 32)
	if err != nil || uid == 0 {
		return "", 0, fmt.Errorf("invalid imap uid in %q", nativeID)
	}
	return folder, uint32(uid), nil
}

func groupIMAPNativeIDs(ids []string) map[string][]uint32 {
	out := make(map[string][]uint32)
	for _, id := range ids {
		folder, uid, err := parseIMAPNativeID(id)
		if err != nil {
			continue
		}
		out[folder] = append(out[folder], uid)
	}
	return out
}

func imapMsgToSummary(folder string, m plugingo.IMAPMessage) MessageSummary {
	s := MessageSummary{
		ProviderNativeID: formatIMAPNativeID(folder, m.UID),
		FolderLabels:     []string{folder},
		Subject:          m.Subject,
		From:             parseAddressList(m.From),
		Flags:            m.Flags,
		Read:             m.Read,
		Starred:          m.Starred,
		HasAttachments:   m.HasAttachments,
		SizeBytes:        m.SizeBytes,
		MessageID:        m.MessageID,
		InReplyTo:        m.InReplyTo,
		UIDValidity:      m.UIDValidity,
	}
	for _, to := range m.To {
		s.To = append(s.To, Address{Email: to})
	}
	if m.Date != "" {
		if dt, err := time.Parse(time.RFC3339, m.Date); err == nil {
			utc := dt.UTC()
			s.Date = &utc
		}
	}
	if m.InternalDate != "" {
		if dt, err := time.Parse(time.RFC3339, m.InternalDate); err == nil {
			utc := dt.UTC()
			s.InternalDate = &utc
		}
	}
	return s
}
