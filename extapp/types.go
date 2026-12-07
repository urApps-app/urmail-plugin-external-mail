// Package extapp implements the urMail.cn external-mail WASM plugin logic:
// Gmail API, Microsoft Graph API, generic IMAP/SMTP via host functions,
// BYO OAuth 2.0, periodic incremental sync, body cache, and unified inbox.
package extapp

import (
	"context"
	"encoding/json"
	"time"

	plugingo "github.com/bushixiucai/urmail/sdk/plugin-go"
)

const (
	ProviderGmail           = "gmail"
	ProviderMSGraph         = "msgraph"
	ProviderGenericIMAPSMTP = "generic_imap_smtp"

	DefaultSyncWindowDays    = 90
	DefaultBodyCacheTTLSec   = 14 * 24 * 3600
	DefaultSyncIntervalSec   = 300
	DefaultUnifiedInboxLimit = 50
	MaxUnifiedInboxLimit     = 200
)

// Platform abstracts host capabilities exposed to the WASM plugin.
type Platform interface {
	HostAPICall(ctx context.Context, req plugingo.HostAPICallRequest) (plugingo.HostAPICallResponse, error)
	DoHTTPRequest(ctx context.Context, req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error)
	MailIMAPOp(ctx context.Context, req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error)
	MailSMTPSend(ctx context.Context, req plugingo.SMTPSendRequest) (plugingo.SMTPSendResponse, error)
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVPut(ctx context.Context, key string, val []byte, ttlSeconds int64) error
	KVDelete(ctx context.Context, key string) error
	KVList(ctx context.Context, prefix string, limit int) ([]string, error)
	Log(level, msg string, fields map[string]any)
	NowUnix() int64
	RandomBytes(n int) []byte
}

// PluginConfig mirrors manifest.json config_schema.
type PluginConfig struct {
	SyncIntervalSeconds   int    `json:"sync_interval_seconds"`
	SyncWindowDays        int    `json:"sync_window_days"`
	BodyCacheTTLSeconds   int64  `json:"body_cache_ttl_seconds"`
	GoogleEnabled         bool   `json:"google_enabled"`
	GoogleClientID        string `json:"google_client_id"`
	GoogleClientSecret    string `json:"google_client_secret"`
	GoogleRedirectURI     string `json:"google_redirect_uri"`
	MSGraphEnabled        bool   `json:"msgraph_enabled"`
	MSGraphClientID       string `json:"msgraph_client_id"`
	MSGraphClientSecret   string `json:"msgraph_client_secret"`
	MSGraphRedirectURI    string `json:"msgraph_redirect_uri"`
	AllowPrivateEndpoints bool   `json:"allow_private_endpoints"`
}

// Address represents a parsed email display name and address.
type Address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

// Folder represents an external mailbox folder or label.
type Folder struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Delimiter   string   `json:"delimiter,omitempty"`
	SpecialUse  string   `json:"special_use,omitempty"`
	Flags       []string `json:"flags,omitempty"`
	UnreadCount int      `json:"unread_count"`
	TotalCount  int      `json:"total_count"`
	UIDValidity uint32   `json:"uid_validity,omitempty"`
}

// AttachmentMeta describes an attachment without its binary payload.
type AttachmentMeta struct {
	PartID      string `json:"part_id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	ContentID   string `json:"content_id,omitempty"`
	Inline      bool   `json:"inline,omitempty"`
}

// MessageSummary is a normalized external message list item.
type MessageSummary struct {
	LinkedAccountID  int64      `json:"linked_account_id"`
	ProviderNativeID string     `json:"provider_native_id"`
	ThreadID         string     `json:"thread_id,omitempty"`
	FolderLabels     []string   `json:"folder_labels,omitempty"`
	Subject          string     `json:"subject"`
	From             []Address  `json:"from,omitempty"`
	To               []Address  `json:"to,omitempty"`
	Snippet          string     `json:"snippet,omitempty"`
	Flags            []string   `json:"flags,omitempty"`
	Read             bool       `json:"read"`
	Starred          bool       `json:"starred"`
	HasAttachments   bool       `json:"has_attachments"`
	SizeBytes        int64      `json:"size_bytes"`
	Date             *time.Time `json:"date,omitempty"`
	InternalDate     *time.Time `json:"internal_date,omitempty"`
	MessageID        string     `json:"message_id,omitempty"`
	InReplyTo        string     `json:"in_reply_to,omitempty"`
	UIDValidity      uint32     `json:"uid_validity,omitempty"`
}

// MessageDetail is a full external message with body and attachments.
type MessageDetail struct {
	MessageSummary
	Cc          []Address        `json:"cc,omitempty"`
	Bcc         []Address        `json:"bcc,omitempty"`
	ReplyTo     []Address        `json:"reply_to,omitempty"`
	TextBody    string           `json:"text_body,omitempty"`
	HTMLBody    string           `json:"html_body,omitempty"`
	Attachments []AttachmentMeta `json:"attachments,omitempty"`
}

// SendMessageRequest is the outgoing message payload.
type SendMessageRequest struct {
	From     string   `json:"from,omitempty"`
	To       []string `json:"to"`
	Cc       []string `json:"cc,omitempty"`
	Bcc      []string `json:"bcc,omitempty"`
	Subject  string   `json:"subject"`
	TextBody string   `json:"text_body,omitempty"`
	HTMLBody string   `json:"html_body,omitempty"`
	InReplyTo string  `json:"in_reply_to,omitempty"`
}

// LinkedAccount represents a user's linked external mailbox stored in plugin KV.
type LinkedAccount struct {
	ID               string `json:"id"`
	MailboxID        int64  `json:"mailbox_id"`
	Provider         string `json:"provider"`
	Email            string `json:"email"`
	DisplayName      string `json:"display_name,omitempty"`
	Enabled          bool   `json:"enabled"`
	IMAPHost         string `json:"imap_host,omitempty"`
	IMAPPort         int    `json:"imap_port,omitempty"`
	IMAPTLSMode      string `json:"imap_tls_mode,omitempty"`
	SMTPHost         string `json:"smtp_host,omitempty"`
	SMTPPort         int    `json:"smtp_port,omitempty"`
	SMTPTLSMode      string `json:"smtp_tls_mode,omitempty"`
	Username         string `json:"username,omitempty"`
	Password         string `json:"password,omitempty"`
	AccessToken      string `json:"access_token,omitempty"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	TokenExpiresUnix int64  `json:"token_expires_unix,omitempty"`
	SyncWindowDays   int    `json:"sync_window_days,omitempty"`
	LastSyncUnix     int64  `json:"last_sync_unix,omitempty"`
	LastError        string `json:"last_error,omitempty"`
}

// RedactedLinkedAccount strips secret credentials before returning to HTTP callers.
type RedactedLinkedAccount struct {
	ID             string `json:"id"`
	MailboxID      int64  `json:"mailbox_id"`
	Provider       string `json:"provider"`
	Email          string `json:"email"`
	DisplayName    string `json:"display_name,omitempty"`
	Enabled        bool   `json:"enabled"`
	IMAPHost       string `json:"imap_host,omitempty"`
	IMAPPort       int    `json:"imap_port,omitempty"`
	IMAPTLSMode    string `json:"imap_tls_mode,omitempty"`
	SMTPHost       string `json:"smtp_host,omitempty"`
	SMTPPort       int    `json:"smtp_port,omitempty"`
	SMTPTLSMode    string `json:"smtp_tls_mode,omitempty"`
	Username       string `json:"username,omitempty"`
	HasCredentials bool   `json:"has_credentials"`
	LastSyncUnix   int64  `json:"last_sync_unix,omitempty"`
	LastError      string `json:"last_error,omitempty"`
}

func (a LinkedAccount) Redact() RedactedLinkedAccount {
	return RedactedLinkedAccount{
		ID:             a.ID,
		MailboxID:      a.MailboxID,
		Provider:       a.Provider,
		Email:          a.Email,
		DisplayName:    a.DisplayName,
		Enabled:        a.Enabled,
		IMAPHost:       a.IMAPHost,
		IMAPPort:       a.IMAPPort,
		IMAPTLSMode:    a.IMAPTLSMode,
		SMTPHost:       a.SMTPHost,
		SMTPPort:       a.SMTPPort,
		SMTPTLSMode:    a.SMTPTLSMode,
		Username:       a.Username,
		HasCredentials: a.Password != "" || a.AccessToken != "" || a.RefreshToken != "",
		LastSyncUnix:   a.LastSyncUnix,
		LastError:      a.LastError,
	}
}

// SyncCursorState tracks incremental sync progress for an account/folder.
type SyncCursorState struct {
	Folder        string `json:"folder"`
	Cursor        string `json:"cursor,omitempty"`
	UIDValidity   uint32 `json:"uid_validity,omitempty"`
	LastUID       uint32 `json:"last_uid,omitempty"`
	HighestModSeq uint64 `json:"highest_modseq,omitempty"`
	UpdatedUnix   int64  `json:"updated_unix"`
}

// UnifiedMessage is a normalized item returned by UnifiedInbox.
type UnifiedMessage struct {
	MessageSummary
	AccountID    string `json:"account_id"`
	Provider     string `json:"provider"`
	AccountEmail string `json:"account_email"`
	SortUnix     int64  `json:"sort_unix"`
}

// UnifiedInboxResult holds merged, time-sorted messages across linked accounts.
type UnifiedInboxResult struct {
	Messages []UnifiedMessage `json:"messages"`
	Total    int              `json:"total"`
	HasMore  bool             `json:"has_more"`
}

func jsonMarshalResponse(status int, payload any) plugingo.HTTPResponse {
	raw, _ := json.Marshal(payload)
	return plugingo.HTTPResponse{
		Status:  status,
		Headers: map[string]string{"Content-Type": "application/json"},
		BodyB64: encodeB64(raw),
	}
}
