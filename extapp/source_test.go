package extapp

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

func TestSourceMembersAndImapCursor(t *testing.T) {
	ctx := context.Background()
	platform := newMockPlatform()
	p, err := NewWASMPlugin(platform)
	if err != nil {
		t.Fatal(err)
	}
	account := LinkedAccount{ID: "bound-42", MailboxID: 42, Email: "member@example.org", Provider: ProviderGenericIMAPSMTP, Enabled: true}
	if err := p.sync.SaveAccount(ctx, &account); err != nil {
		t.Fatal(err)
	}
	call := func(owner int64, operation, payload string) plugingo.ProviderResponse {
		return p.OnSource(ctx, plugingo.ProviderRequest{Contract: plugingo.ProviderMailSource, ID: "external-mail", Operation: operation, MailboxID: owner, Payload: json.RawMessage(payload)})
	}
	res := call(42, "accounts", "{}")
	var listing struct{ Accounts []LinkedAccount }
	if !res.OK || json.Unmarshal(res.Data, &listing) != nil || len(listing.Accounts) != 1 || listing.Accounts[0].ID != account.ID {
		t.Fatalf("owner listing: %#v", res)
	}
	remoteCalls := 0
	platform.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		remoteCalls++
		if req.Op != "fetch_headers" || req.BeforeUnix != 1700000000 || req.BeforeUID != 90 || req.UIDValidity != 123 {
			t.Fatalf("cursor was not passed to IMAP: %+v", req)
		}
		return plugingo.IMAPOpResponse{OK: true, UIDValidity: 123, Messages: []plugingo.IMAPMessage{{UID: 80, UIDValidity: 123, InternalDate: "2023-11-14T22:13:20Z"}, {UID: 75, InternalDate: "2023-11-14T22:13:20Z"}}}, nil
	}
	payload := `{"account_id":"bound-42","mailbox_id":42,"limit":2,"cursor":"before:1700000000:90:123"}`
	if res := call(19, "list", payload); res.OK || res.Error != "NOT_FOUND" || remoteCalls != 0 {
		t.Fatalf("foreign listing: %#v, calls %d", res, remoteCalls)
	}
	res = call(42, "list", payload)
	var page struct {
		Next string `json:"next_cursor"`
	}
	if !res.OK || json.Unmarshal(res.Data, &page) != nil || page.Next != "before:1700000000:75:123" || remoteCalls != 1 {
		t.Fatalf("tie continuation: %#v calls %d", res, remoteCalls)
	}
}

func TestTickRechecksRevocationBeforeSync(t *testing.T) {
	ctx := context.Background()
	platform := newMockPlatform()
	p, err := NewWASMPlugin(platform)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.sync.SaveAccount(ctx, &LinkedAccount{ID: "bound-42", MailboxID: 42, Email: "member@example.org", Provider: ProviderGenericIMAPSMTP, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	platform.sourceAccess = func() int {
		calls++
		if calls == 1 {
			return http.StatusNoContent
		}
		return http.StatusForbidden
	}
	platform.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		t.Fatalf("unexpected IMAP call after revocation: %s", req.Op)
		return plugingo.IMAPOpResponse{}, nil
	}
	synced, failed, skipped := p.sync.RunTickSync(ctx, PluginConfig{})
	if calls != 2 || synced != 0 || failed != 0 || skipped != 1 {
		t.Fatalf("access calls=%d sync=%d failed=%d skipped=%d", calls, synced, failed, skipped)
	}
}
