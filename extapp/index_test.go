package extapp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

type gatewayWrites struct {
	*mockPlatform
	rejected int
	failAt   int
}

func (g *gatewayWrites) KVPut(ctx context.Context, k string, b []byte, ttl int64) error {
	if strings.HasPrefix(k, kvBlockPrefix) && g.failAt > 0 {
		g.failAt--
		if g.failAt == 0 {
			return errors.New("write interrupted")
		}
	}
	if len(b) > 256*1024 || base64.StdEncoding.EncodedLen(len(b)) > 512*1024 {
		g.rejected = len(b)
		return fmt.Errorf("kv_put returned HTTP 400")
	}
	return g.mockPlatform.KVPut(ctx, k, b, ttl)
}
func TestLegacyWindowRebuildAndAtomicPublication(t *testing.T) {
	ctx := context.Background()
	plat := &gatewayWrites{mockPlatform: newMockPlatform()}
	p, _ := NewWASMPlugin(plat)
	acct := LinkedAccount{ID: "bound-42", MailboxID: 42, Email: "member@example.org", Provider: ProviderGenericIMAPSMTP, Enabled: true}
	if err := p.sync.SaveAccount(ctx, &acct); err != nil {
		t.Fatal(err)
	}
	idx := indexKVKey(42, acct.ID, "INBOX")
	cursor := cursorKVKey(42, acct.ID, "INBOX")
	var old []MessageSummary
	for i := range 450 {
		old = append(old, MessageSummary{ProviderNativeID: fmt.Sprint(i), Subject: strings.Repeat("a", 410)})
	}
	raw, _ := json.Marshal(old)
	if err := plat.KVPut(ctx, idx, raw, 0); err != nil {
		t.Fatalf("bad seed %d", len(raw))
	}
	plat.kv[cursor] = []byte(`{"last_uid":450,"uid_validity":999}`)
	plat.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		var msgs []plugingo.IMAPMessage
		top := uint32(500)
		if req.BeforeUID != 0 {
			top = req.BeforeUID - 1
		}
		for uid := top; uid > 0 && len(msgs) < 50; uid-- {
			msgs = append(msgs, plugingo.IMAPMessage{UID: uid, UIDValidity: 999, Subject: strings.Repeat("a", 410), InternalDate: time.Unix(plat.NowUnix(), 0).UTC().Format(time.RFC3339)})
		}
		return plugingo.IMAPOpResponse{OK: true, UIDValidity: 999, Messages: msgs, Total: 500}, nil
	}
	for i := range 3 {
		n, err := p.sync.SyncAccount(ctx, PluginConfig{}, &acct)
		if i < 2 {
			if !errors.Is(err, errRebuildPending) || n != 0 {
				t.Fatalf("page %d: n=%d err=%v", i, n, err)
			}
			if len(p.sync.loadIndexedMessages(ctx, 42, acct.ID, "INBOX")) != 450 {
				t.Fatal("partial rebuild escaped")
			}
		} else if err != nil || n != 500 {
			t.Fatalf("rebuild n=%d err=%v", n, err)
		}
	}
	current, err := p.sync.readIndex(ctx, 42, acct.ID, "INBOX")
	if err != nil || len(current.messages) != 500 || len(current.head.Blocks) < 2 || current.head.Cursor.LastUID != 500 || plat.rejected > 0 {
		t.Fatalf("index=%d blocks=%d cursor=%+v err=%v", len(current.messages), len(current.head.Blocks), current.head.Cursor, err)
	}
	next := current.head.Cursor
	next.LastUID++
	plat.failAt = 2
	if err := p.sync.writeIndex(ctx, current, current.messages, next, 30, 500); err == nil {
		t.Fatal("expected second block to fail")
	}
	if read, err := p.sync.readIndex(ctx, 42, acct.ID, "INBOX"); err != nil || read.expected != current.expected {
		t.Fatal("failed write changed head", err)
	}
	if err := p.sync.writeIndex(ctx, current, current.messages, next, 30, 500); err != nil {
		t.Fatal(err)
	}
	if err := p.sync.writeIndex(ctx, current, nil, next, 30, 500); err == nil {
		t.Fatal("stale generation overwritten")
	}
	if err := p.sync.DeleteAccount(ctx, 42, acct.ID); err != nil {
		t.Fatal(err)
	}
	if err := p.sync.writeIndex(ctx, current, nil, next, 30, 500); err == nil {
		t.Fatal("deleted generation resurrected")
	}
}

func TestGmailRebuildValidatesEveryMetadataIDAndCatchesUp(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	p, _ := NewWASMPlugin(plat)
	acct := LinkedAccount{ID: "linked", MailboxID: 42, Provider: ProviderGmail, Enabled: true, AccessToken: "mock", TokenExpiresUnix: plat.nowUnix + 600}
	if err := p.sync.SaveAccount(ctx, &acct); err != nil {
		t.Fatal(err)
	}
	missing := true
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		reply := func(data string) (plugingo.OutboundHTTPResponse, error) {
			return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64([]byte(data))}, nil
		}
		switch {
		case strings.HasSuffix(req.URL, "/profile"):
			return reply(`{"historyId":"12"}`)
		case strings.Contains(req.URL, "/messages?") && strings.Contains(req.URL, "pageToken=more"):
			return reply(`{"messages":[{"id":"b"}]}`)
		case strings.Contains(req.URL, "/messages?"):
			return reply(`{"messages":[{"id":"a"}],"nextPageToken":"more"}`)
		case strings.Contains(req.URL, "/messages/a?"):
			return reply(`{"id":"a","internalDate":"1700000000000"}`)
		case strings.Contains(req.URL, "/messages/b?"):
			if missing {
				return reply(`{"id":"wrong"}`)
			}
			return reply(`{"id":"b","internalDate":"1700000000000"}`)
		case strings.Contains(req.URL, "/history?") && strings.Contains(req.URL, "startHistoryId=12"):
			return reply(`{"historyId":"14","history":[{"messagesDeleted":[{"message":{"id":"a"}}]}]}`)
		}
		return plugingo.OutboundHTTPResponse{}, fmt.Errorf("unexpected URL %s", req.URL)
	}
	if _, err := p.sync.SyncAccount(ctx, PluginConfig{}, &acct); err == nil || !strings.Contains(err.Error(), "metadata mismatch") {
		t.Fatal(err)
	}
	if _, ok := plat.kv["ix2:42:linked:INBOX"]; ok {
		t.Fatal("missing metadata advanced cursor")
	}
	missing = false
	if _, err := p.sync.SyncAccount(ctx, PluginConfig{}, &acct); err != nil {
		t.Fatal(err)
	}
	snapshot, err := p.sync.readIndex(ctx, 42, acct.ID, "INBOX")
	if err != nil || snapshot.head.Cursor.Cursor != "14" || len(snapshot.messages) != 1 || snapshot.messages[0].ProviderNativeID != "b" {
		t.Fatalf("snapshot: %+v %v", snapshot, err)
	}
}

func TestGraphRebuildResumesAfterRestartWithoutPublishingNextLink(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	p, _ := NewWASMPlugin(plat)
	acct := LinkedAccount{ID: "linked", MailboxID: 42, Provider: ProviderMSGraph, Enabled: true, AccessToken: "mock", TokenExpiresUnix: plat.nowUnix + 600}
	if err := p.sync.SaveAccount(ctx, &acct); err != nil {
		t.Fatal(err)
	}
	const base = "https://graph.microsoft.com/v1.0/me/mailFolders/Inbox/messages/delta"
	page := 0
	plat.httpHandler = func(req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
		page++
		if page > 1 && req.URL != fmt.Sprintf("%s?page=%d", base, page) {
			return plugingo.OutboundHTTPResponse{}, fmt.Errorf("incorrect page %s", req.URL)
		}
		data := fmt.Sprintf(`{"value":[{"id":"%d","receivedDateTime":"2023-11-14T22:13:20Z"}],"@odata.nextLink":"%s?page=%d"}`, page, base, page+1)
		if page == 6 {
			data = fmt.Sprintf(`{"value":[{"id":"1","@removed":{"reason":"deleted"}}],"@odata.deltaLink":"%s?done"}`, base)
		}
		return plugingo.OutboundHTTPResponse{Status: 200, BodyB64: encodeB64([]byte(data))}, nil
	}
	if _, err := p.sync.SyncAccount(ctx, PluginConfig{}, &acct); !errors.Is(err, errRebuildPending) || page != 4 {
		t.Fatalf("page=%d err=%v", page, err)
	}
	if _, ok := plat.kv["ix2:42:linked:INBOX"]; ok {
		t.Fatal("partial publication")
	}
	p, _ = NewWASMPlugin(plat)
	if _, err := p.sync.SyncAccount(ctx, PluginConfig{}, &acct); err != nil {
		t.Fatal(err)
	}
	snapshot, err := p.sync.readIndex(ctx, 42, acct.ID, "INBOX")
	if err != nil || snapshot.head.Cursor.Cursor != base+"?done" || len(snapshot.messages) != 4 || page != 6 {
		t.Fatalf("snapshot: %+v %v", snapshot, err)
	}
}
