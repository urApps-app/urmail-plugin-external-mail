package extapp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

func TestOnMCPToolLifecycleAndScopes(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}

	acct := LinkedAccount{
		ID:        "ext-1",
		MailboxID: 42,
		Provider:  ProviderGenericIMAPSMTP,
		Email:     "work@example.com",
		Enabled:   true,
		IMAPHost:  "imap.example.com",
		IMAPPort:  993,
		SMTPHost:  "smtp.example.com",
		SMTPPort:  465,
		Username:  "work@example.com",
		Password:  "secret",
	}
	if err := p.sync.SaveAccount(ctx, &acct); err != nil {
		t.Fatal(err)
	}
	// Seed 2 indexed messages (1 unread) so unread_count is populated.
	now := time.Unix(plat.NowUnix(), 0).UTC()
	idxRaw, _ := json.Marshal([]MessageSummary{
		{ProviderNativeID: "INBOX:10", Subject: "Unread", Read: false, Date: &now},
		{ProviderNativeID: "INBOX:11", Subject: "Read", Read: true, Date: &now},
	})
	_ = plat.KVPut(ctx, indexKVKey(42, acct.ID, "INBOX"), idxRaw, 0)

	var sentReq plugingo.SMTPSendRequest
	var deletedUIDs []uint32
	plat.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		switch req.Op {
		case "fetch_headers":
			return plugingo.IMAPOpResponse{
				OK: true,
				Messages: []plugingo.IMAPMessage{
					{UID: 10, Subject: "Hello MCP", From: "alice@example.com", Read: false, Date: now.Format(time.RFC3339)},
				},
				Total: 1,
			}, nil
		case "fetch_body":
			raw := "From: alice@example.com\r\nTo: work@example.com\r\nSubject: Hello MCP\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nBody text here."
			return plugingo.IMAPOpResponse{
				OK:      true,
				BodyB64: encodeB64([]byte(raw)),
			}, nil
		case "delete":
			deletedUIDs = append(deletedUIDs, req.UIDs...)
			return plugingo.IMAPOpResponse{OK: true}, nil
		default:
			return plugingo.IMAPOpResponse{OK: true}, nil
		}
	}
	plat.smtpHandler = func(req plugingo.SMTPSendRequest) (plugingo.SMTPSendResponse, error) {
		sentReq = req
		return plugingo.SMTPSendResponse{OK: true}, nil
	}

	callTool := func(mailboxID int64, toolID string, args any) plugingo.ProviderResponse {
		argsRaw, _ := json.Marshal(args)
		payload, _ := json.Marshal(map[string]any{"tool": toolID, "arguments": json.RawMessage(argsRaw)})
		return p.OnMCPTool(ctx, plugingo.ProviderRequest{
			Contract:  plugingo.ProviderMCPTool,
			ID:        toolID,
			Operation: "call",
			MailboxID: mailboxID,
			Payload:   payload,
		})
	}

	// 1. list_accounts
	res := callTool(42, "list_accounts", map[string]any{})
	if !res.OK {
		t.Fatalf("list_accounts failed: %+v", res)
	}
	var tr plugingo.MCPToolResult
	if err := json.Unmarshal(res.Data, &tr); err != nil {
		t.Fatalf("unmarshal MCPToolResult: %v", err)
	}
	if !strings.Contains(tr.Text, "work@example.com") || !strings.Contains(tr.Text, "unread=1") {
		t.Fatalf("unexpected list_accounts text: %q", tr.Text)
	}

	// 2. list_messages
	res = callTool(42, "list_messages", map[string]any{"account_id": "ext-1", "folder": "INBOX", "limit": 10})
	if !res.OK {
		t.Fatalf("list_messages failed: %+v", res)
	}
	_ = json.Unmarshal(res.Data, &tr)
	if !strings.Contains(tr.Text, "Hello MCP") {
		t.Fatalf("unexpected list_messages text: %q", tr.Text)
	}

	// 3. read_message
	res = callTool(42, "read_message", map[string]any{"account_id": "ext-1", "message_id": "INBOX:10"})
	if !res.OK {
		t.Fatalf("read_message failed: %+v", res)
	}
	_ = json.Unmarshal(res.Data, &tr)
	if !strings.Contains(tr.Text, "Body text here.") {
		t.Fatalf("unexpected read_message text: %q", tr.Text)
	}

	// 4. send_message (with Bcc)
	res = callTool(42, "send_message", map[string]any{
		"account_id": "ext-1",
		"to":         []string{"bob@example.com"},
		"bcc":        []string{"audit@example.com"},
		"subject":    "MCP Send",
		"text_body":  "Sent from MCP",
	})
	if !res.OK {
		t.Fatalf("send_message failed: %+v", res)
	}
	if len(sentReq.Bcc) != 1 || sentReq.Bcc[0] != "audit@example.com" {
		t.Fatalf("expected Bcc passed to SMTP, got %+v", sentReq.Bcc)
	}

	// 5. delete_message
	res = callTool(42, "delete_message", map[string]any{
		"account_id":  "ext-1",
		"message_ids": []string{"INBOX:10"},
	})
	if !res.OK || len(deletedUIDs) != 1 || deletedUIDs[0] != 10 {
		t.Fatalf("delete_message failed: res=%+v deleted=%v", res, deletedUIDs)
	}

	// 6. Cross-mailbox isolation: mailbox 99 cannot access mailbox 42's account.
	if res := callTool(99, "list_messages", map[string]any{"account_id": "ext-1"}); res.OK || res.Error != "NOT_FOUND" {
		t.Fatalf("expected NOT_FOUND for foreign mailbox, got %+v", res)
	}

	// 7. Revoked source.mail:read consent fails closed with FORBIDDEN.
	plat.sourceAccess = func() int { return http.StatusForbidden }
	if res := callTool(42, "list_accounts", map[string]any{}); res.OK || res.Error != "FORBIDDEN" {
		t.Fatalf("expected FORBIDDEN when member consent revoked, got %+v", res)
	}
	plat.sourceAccess = nil

	// 8. Unknown tool returns UNKNOWN_TOOL.
	if res := callTool(42, "nope", map[string]any{}); res.OK || res.Error != "UNKNOWN_TOOL" {
		t.Fatalf("expected UNKNOWN_TOOL, got %+v", res)
	}
}
