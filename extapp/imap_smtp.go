package extapp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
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
	req.OrderByInternalDate = offset == 0
	req.Folder = folder
	req.Limit = limit
	req.Offset = offset
	if cursor != "" {
		parts := strings.Split(cursor, ":")
		if len(parts) < 2 || len(parts) > 4 || parts[0] != "before" {
			return nil, "", 0, errors.New("invalid IMAP cursor")
		}
		ts, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || ts <= 0 {
			return nil, "", 0, errors.New("invalid IMAP cursor")
		}
		req.BeforeUnix = ts
		if len(parts) >= 3 {
			uid, err := strconv.ParseUint(parts[2], 10, 32)
			if err != nil || uid == 0 {
				return nil, "", 0, errors.New("invalid IMAP cursor")
			}
			req.BeforeUID = uint32(uid)
		}
		if len(parts) == 4 {
			validity, err := strconv.ParseUint(parts[3], 10, 32)
			if err != nil || validity == 0 {
				return nil, "", 0, errors.New("invalid IMAP cursor")
			}
			req.UIDValidity = uint32(validity)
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
	var oldestUID uint32
	for _, m := range resp.Messages {
		sum := imapMsgToSummary(folder, m)
		ts := msgSortUnix(sum)
		if sum.InternalDate != nil {
			ts = sum.InternalDate.Unix()
		}
		if ts > 0 && (oldestUnix == 0 || ts < oldestUnix || (ts == oldestUnix && m.UID < oldestUID)) {
			oldestUnix, oldestUID = ts, m.UID
		}
		out = append(out, sum)
	}
	var nextCursor string
	if len(out) >= limit && oldestUnix > 0 && (req.BeforeUnix == 0 || oldestUnix < req.BeforeUnix || (oldestUnix == req.BeforeUnix && oldestUID < req.BeforeUID)) {
		nextCursor = fmt.Sprintf("before:%d:%d", oldestUnix, oldestUID)
		if resp.UIDValidity != 0 {
			nextCursor += ":" + strconv.FormatUint(uint64(resp.UIDValidity), 10)
		}
	}
	return out, nextCursor, resp.Total, nil
}

func (c *IMAPSMTPClient) FetchRawMessage(ctx context.Context, nativeID string) ([]byte, MessageSummary, error) {
	folder, uid, err := parseIMAPNativeID(nativeID)
	if err != nil {
		return nil, MessageSummary{}, err
	}
	req := c.baseIMAPReq("fetch_body")
	req.Folder = folder.name
	req.UIDValidity = folder.validity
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
		summary = imapMsgToSummary(folder.name, resp.Messages[0])
	} else {
		summary = MessageSummary{ProviderNativeID: nativeID, FolderLabels: []string{folder.name}}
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
	byFolder, err := groupIMAPNativeIDs(nativeIDs)
	if err != nil {
		return err
	}
	for folder, uids := range byFolder {
		req := c.baseIMAPReq("mark_read")
		req.Folder = folder.name
		req.UIDValidity = folder.validity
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
	byFolder, err := groupIMAPNativeIDs(nativeIDs)
	if err != nil {
		return err
	}
	for folder, uids := range byFolder {
		req := c.baseIMAPReq("set_starred")
		req.Folder = folder.name
		req.UIDValidity = folder.validity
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
	byFolder, err := groupIMAPNativeIDs(nativeIDs)
	if err != nil {
		return err
	}
	for folder, uids := range byFolder {
		req := c.baseIMAPReq("delete")
		req.Folder = folder.name
		req.UIDValidity = folder.validity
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
	rawMIME := buildRFC2822Message(from, sendReq, false)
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

func (c *IMAPSMTPClient) SyncDelta(ctx context.Context, folder string, cursor SyncCursorState, limit int, sinceUnix int64) ([]MessageSummary, SyncCursorState, bool, error) {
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
		return nil, cursor, false, err
	}
	if !resp.OK {
		return nil, cursor, false, errors.New(resp.Error)
	}
	// A UIDVALIDITY change or an empty cursor means the folder generation is
	// unknown: the caller must replace, not merge, the stored index
	// (X-3cdab7fdaf / X-d2ff665cd6).
	uidValidityChanged := resp.UIDValidity != 0 && resp.UIDValidity != cursor.UIDValidity
	fullResync := uidValidityChanged || (cursor.LastUID == 0 && cursor.UIDValidity == 0)
	maxUID := cursor.LastUID
	if uidValidityChanged {
		maxUID = 0
	}
	initialSync := cursor.LastUID == 0 && sinceUnix > 0
	msgs := make([]MessageSummary, 0, len(resp.Messages))
	for _, m := range resp.Messages {
		if m.UID > maxUID {
			maxUID = m.UID
		}
		sum := imapMsgToSummary(folder, m)
		if initialSync {
			if ts := msgSortUnix(sum); ts > 0 && ts < sinceUnix {
				continue
			}
		}
		msgs = append(msgs, sum)
	}
	next := SyncCursorState{
		Folder:      folder,
		UIDValidity: resp.UIDValidity,
		LastUID:     maxUID,
		UpdatedUnix: c.platform.NowUnix(),
	}
	return msgs, next, fullResync, nil
}

type imapFolderGeneration struct {
	name     string
	validity uint32
}

func formatIMAPNativeID(folder string, uid, validity uint32) string {
	if validity == 0 {
		return fmt.Sprintf("%s:%d", folder, uid)
	}
	return fmt.Sprintf("imap2~%d~%d~%s", validity, uid, base64.RawURLEncoding.EncodeToString([]byte(folder)))
}

func parseIMAPNativeID(id string) (imapFolderGeneration, uint32, error) {
	var generation imapFolderGeneration
	if strings.HasPrefix(id, "imap2~") && !strings.Contains(id, ":") {
		parts := strings.Split(id, "~")
		if len(parts) == 4 {
			validity, ve := strconv.ParseUint(parts[1], 10, 32)
			uid, ue := strconv.ParseUint(parts[2], 10, 32)
			name, ne := base64.RawURLEncoding.DecodeString(parts[3])
			if ve == nil && ue == nil && ne == nil && validity != 0 && uid != 0 && len(name) > 0 {
				return imapFolderGeneration{string(name), uint32(validity)}, uint32(uid), nil
			}
		}
		return generation, 0, errors.New("invalid IMAP message id")
	}
	folder, number := "INBOX", id
	if idx := strings.LastIndexByte(id, ':'); idx >= 0 {
		folder, number = id[:idx], id[idx+1:]
	}
	uid, err := strconv.ParseUint(number, 10, 32)
	if err != nil || folder == "" || uid == 0 {
		return generation, 0, errors.New("invalid IMAP message id")
	}
	return imapFolderGeneration{name: folder}, uint32(uid), nil
}

func groupIMAPNativeIDs(ids []string) (map[imapFolderGeneration][]uint32, error) {
	out := make(map[imapFolderGeneration][]uint32)
	for _, id := range ids {
		folder, uid, err := parseIMAPNativeID(id)
		if err != nil {
			return nil, err
		}
		out[folder] = append(out[folder], uid)
	}
	return out, nil
}

func imapMsgToSummary(folder string, m plugingo.IMAPMessage) MessageSummary {
	s := MessageSummary{
		ProviderNativeID: formatIMAPNativeID(folder, m.UID, m.UIDValidity),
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
