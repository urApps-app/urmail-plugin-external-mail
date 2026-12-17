package extapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

// countingPlatform wraps mockPlatform to count KVList calls, record KVPut TTLs,
// and optionally fail KVDelete calls so tests can verify strict loop termination.
type countingPlatform struct {
	*mockPlatform
	kvListCalls int
	kvDeleteErr error
	putTTLs     map[string]int64
}

func newCountingPlatform() *countingPlatform {
	return &countingPlatform{
		mockPlatform: newMockPlatform(),
		putTTLs:      make(map[string]int64),
	}
}

func (c *countingPlatform) KVList(ctx context.Context, prefix string, limit int) ([]string, error) {
	c.kvListCalls++
	if c.kvListCalls > 1000 {
		panic(fmt.Sprintf("KVList infinite loop detected on prefix %q (calls=%d)", prefix, c.kvListCalls))
	}
	return c.mockPlatform.KVList(ctx, prefix, limit)
}

func (c *countingPlatform) KVPut(ctx context.Context, key string, val []byte, ttl int64) error {
	c.putTTLs[key] = ttl
	return c.mockPlatform.KVPut(ctx, key, val, ttl)
}

func (c *countingPlatform) KVDelete(ctx context.Context, key string) error {
	if c.kvDeleteErr != nil {
		return c.kvDeleteErr
	}
	return c.mockPlatform.KVDelete(ctx, key)
}

func TestOnConfigChangedBoundedSinglePass(t *testing.T) {
	ctx := context.Background()
	plat := newCountingPlatform()
	plat.configJSON = `{"plugin_id":"external-mail","config":{"body_cache_ttl_seconds":600,"max_indexed_messages_per_folder":50}}`
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}

	// Seed more keys than the per-prefix list limit for body, raw body, and index.
	for i := 0; i < 250; i++ {
		_ = plat.mockPlatform.KVPut(ctx, fmt.Sprintf("%s1:acct1:msg-%03d", kvBodyPrefix, i), []byte(`{"provider_native_id":"x"}`), 0)
		_ = plat.mockPlatform.KVPut(ctx, fmt.Sprintf("%s1:acct1:msg-%03d", kvRawBodyPrefix, i), []byte("raw"), 0)
		msgs := make([]MessageSummary, 60)
		for j := range msgs {
			msgs[j] = MessageSummary{ProviderNativeID: fmt.Sprintf("m-%d-%d", i, j)}
		}
		rawIdx, _ := json.Marshal(msgs)
		_ = plat.mockPlatform.KVPut(ctx, fmt.Sprintf("%s1:acct1:folder-%03d", kvIndexPrefix, i), rawIdx, 0)
	}

	plat.kvListCalls = 0
	resp := p.OnConfigChanged(ctx)
	if !resp.OK {
		t.Fatalf("OnConfigChanged returned OK=false: %+v", resp)
	}
	// Scan body:, raw:, ix2: and the rollback-compatible idx: prefix once.
	if plat.kvListCalls != 4 {
		t.Fatalf("OnConfigChanged made %d KVList calls, want 4", plat.kvListCalls)
	}

	// Verify at least one rewritten body received the new TTL and one index was trimmed.
	sawBodyTTL := false
	for k, ttl := range plat.putTTLs {
		if len(k) > len(kvBodyPrefix) && k[:len(kvBodyPrefix)] == kvBodyPrefix && ttl == 600 {
			sawBodyTTL = true
			break
		}
	}
	if !sawBodyTTL {
		t.Fatalf("expected OnConfigChanged to rewrite body keys with ttl=600")
	}
}

func TestPurgeStaleFolderCachesTerminatesWithManyKeptKeys(t *testing.T) {
	ctx := context.Background()
	plat := newCountingPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}

	keepSet := make(map[string]struct{}, 1100)
	for i := 0; i < 1100; i++ {
		id := fmt.Sprintf("kept-%04d", i)
		keepSet[id] = struct{}{}
		_ = plat.mockPlatform.KVPut(ctx, bodyKVKey(1, "acct1", id), []byte("body"), 0)
		_ = plat.mockPlatform.KVPut(ctx, rawBodyKVKey(1, "acct1", id), []byte("raw"), 0)
	}

	plat.kvListCalls = 0
	p.sync.purgeStaleFolderCaches(ctx, 1, "acct1", keepSet)
	// No keys deleted -> must stop after 1 pass per prefix (2 total calls).
	if plat.kvListCalls != 2 {
		t.Fatalf("purgeStaleFolderCaches made %d KVList calls with all keys kept, want 2", plat.kvListCalls)
	}
}

func TestIsMessageIndexedTerminatesWithoutLooping(t *testing.T) {
	ctx := context.Background()
	plat := newCountingPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}

	// Seed 550 folder indexes without the target message ID.
	emptyIdx, _ := json.Marshal([]MessageSummary{{ProviderNativeID: "other"}})
	for i := 0; i < 550; i++ {
		_ = plat.mockPlatform.KVPut(ctx, indexKVKey(1, "acct1", fmt.Sprintf("F%03d", i)), emptyIdx, 0)
	}

	plat.kvListCalls = 0
	if p.sync.isMessageIndexed(ctx, 1, "acct1", "missing-id") {
		t.Fatalf("expected missing-id not to be indexed")
	}
	if plat.kvListCalls != 2 {
		t.Fatalf("isMessageIndexed made %d KVList calls, want 2", plat.kvListCalls)
	}
}

func TestDeleteKeysByPrefixDrainedAndPurgeAllDataTerminateOnDeleteError(t *testing.T) {
	ctx := context.Background()
	plat := newCountingPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}

	// Seed more keys than listLimit for deleteKeysByPrefixDrained (500) and purgeAllData (100).
	for i := 0; i < 520; i++ {
		_ = plat.mockPlatform.KVPut(ctx, fmt.Sprintf("%s1:acct1:k-%03d", kvBodyPrefix, i), []byte("v"), 0)
	}
	plat.kvDeleteErr = errors.New("kv delete failed")

	plat.kvListCalls = 0
	err = p.sync.deleteKeysByPrefixDrained(ctx, kvBodyPrefix+"1:acct1:")
	if err == nil {
		t.Fatalf("expected deleteKeysByPrefixDrained to return KVDelete error")
	}
	if plat.kvListCalls != 1 {
		t.Fatalf("deleteKeysByPrefixDrained made %d KVList calls when deletes fail, want 1", plat.kvListCalls)
	}

	plat.kvListCalls = 0
	err = p.purgeAllData(ctx)
	if err == nil {
		t.Fatalf("expected purgeAllData to return KVDelete error")
	}
	if plat.kvListCalls != len(externalMailKVPrefixes) {
		t.Fatalf("purgeAllData made %d KVList calls when deletes fail, want %d", plat.kvListCalls, len(externalMailKVPrefixes))
	}
}

func TestSyncAccountMultiFolderFullResyncPreservesOtherFoldersCaches(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}

	acct := LinkedAccount{
		ID:          "multi-1",
		MailboxID:   7,
		Provider:    ProviderGenericIMAPSMTP,
		Email:       "multi@example.com",
		Enabled:     true,
		SyncFolders: []string{"Sent"},
		IMAPHost:    "imap.example.com",
		IMAPPort:    993,
		Username:    "multi@example.com",
		Password:    "secret",
	}
	if err := p.sync.SaveAccount(ctx, &acct); err != nil {
		t.Fatal(err)
	}

	// Pre-seed cached bodies for INBOX (kept), Sent (kept), and an orphaned message (stale).
	_ = plat.KVPut(ctx, bodyKVKey(7, acct.ID, "INBOX:10"), []byte(`{"provider_native_id":"INBOX:10"}`), 0)
	_ = plat.KVPut(ctx, bodyKVKey(7, acct.ID, "Sent:20"), []byte(`{"provider_native_id":"Sent:20"}`), 0)
	_ = plat.KVPut(ctx, rawBodyKVKey(7, acct.ID, "Sent:20"), []byte("raw-sent"), 0)
	_ = plat.KVPut(ctx, bodyKVKey(7, acct.ID, "INBOX:999"), []byte(`{"provider_native_id":"INBOX:999"}`), 0)
	_ = plat.KVPut(ctx, rawBodyKVKey(7, acct.ID, "INBOX:999"), []byte("raw-orphan"), 0)

	now := time.Unix(plat.NowUnix(), 0).UTC().Format(time.RFC3339)
	plat.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		switch req.Folder {
		case "INBOX":
			return plugingo.IMAPOpResponse{
				OK:          true,
				UIDValidity: 100,
				Messages:    []plugingo.IMAPMessage{{UID: 10, Subject: "Inbox msg", Date: now}},
			}, nil
		case "Sent":
			return plugingo.IMAPOpResponse{
				OK:          true,
				UIDValidity: 200,
				Messages:    []plugingo.IMAPMessage{{UID: 20, Subject: "Sent msg", Date: now}},
			}, nil
		default:
			return plugingo.IMAPOpResponse{OK: true}, nil
		}
	}

	cfg := p.loadConfig(ctx)
	if _, err := p.sync.SyncAccount(ctx, cfg, &acct); err != nil {
		t.Fatalf("SyncAccount failed: %v", err)
	}

	if _, ok, _ := plat.KVGet(ctx, bodyKVKey(7, acct.ID, "INBOX:10")); !ok {
		t.Fatalf("expected INBOX:10 cached body to survive multi-folder full resync")
	}
	if _, ok, _ := plat.KVGet(ctx, bodyKVKey(7, acct.ID, "Sent:20")); !ok {
		t.Fatalf("expected Sent:20 cached body to survive INBOX full resync")
	}
	if _, ok, _ := plat.KVGet(ctx, rawBodyKVKey(7, acct.ID, "Sent:20")); !ok {
		t.Fatalf("expected Sent:20 cached raw body to survive INBOX full resync")
	}
	if _, ok, _ := plat.KVGet(ctx, bodyKVKey(7, acct.ID, "INBOX:999")); ok {
		t.Fatalf("expected stale INBOX:999 cached body to be purged")
	}
	if _, ok, _ := plat.KVGet(ctx, rawBodyKVKey(7, acct.ID, "INBOX:999")); ok {
		t.Fatalf("expected stale INBOX:999 cached raw body to be purged")
	}
}

func TestMCPCallerHasScopeAndAppToolScopes(t *testing.T) {
	cases := []struct {
		name     string
		req      plugingo.ProviderRequest
		accepted []string
		want     bool
	}{
		{
			name:     "legacy host omits caller scopes",
			req:      plugingo.ProviderRequest{},
			accepted: []string{"source.mail:send", "apps:write"},
			want:     true,
		},
		{
			name:     "enforced empty caller scopes denied",
			req:      plugingo.ProviderRequest{EnforceCallerScopes: true},
			accepted: []string{"source.mail:send", "apps:write"},
			want:     false,
		},
		{
			name:     "send accepts source.mail:send",
			req:      plugingo.ProviderRequest{CallerScopes: []string{"source.mail:send"}},
			accepted: []string{"source.mail:send", "apps:write"},
			want:     true,
		},
		{
			name:     "send accepts apps:write",
			req:      plugingo.ProviderRequest{CallerScopes: []string{"apps:write"}},
			accepted: []string{"source.mail:send", "apps:write"},
			want:     true,
		},
		{
			name:     "send rejects apps:read",
			req:      plugingo.ProviderRequest{CallerScopes: []string{"apps:read"}},
			accepted: []string{"source.mail:send", "apps:write"},
			want:     false,
		},
		{
			name:     "delete accepts source.mail:write",
			req:      plugingo.ProviderRequest{CallerScopes: []string{"source.mail:write"}},
			accepted: []string{"source.mail:write", "apps:destructive"},
			want:     true,
		},
		{
			name:     "delete accepts apps:destructive",
			req:      plugingo.ProviderRequest{CallerScopes: []string{"apps:destructive"}},
			accepted: []string{"source.mail:write", "apps:destructive"},
			want:     true,
		},
		{
			name:     "delete rejects apps:write",
			req:      plugingo.ProviderRequest{CallerScopes: []string{"apps:write"}},
			accepted: []string{"source.mail:write", "apps:destructive"},
			want:     false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mcpCallerHasScope(tc.req, tc.accepted...); got != tc.want {
				t.Fatalf("mcpCallerHasScope(%+v, %v) = %v, want %v", tc.req.CallerScopes, tc.accepted, got, tc.want)
			}
		})
	}

	// End-to-end check through OnMCPTool with apps:write and apps:destructive.
	ctx := context.Background()
	plat := newMockPlatform()
	p, err := NewWASMPlugin(plat)
	if err != nil {
		t.Fatal(err)
	}
	acct := LinkedAccount{
		ID:        "mcp-scope-1",
		MailboxID: 42,
		Provider:  ProviderGenericIMAPSMTP,
		Email:     "mcp@example.com",
		Enabled:   true,
		IMAPHost:  "imap.example.com",
		IMAPPort:  993,
		SMTPHost:  "smtp.example.com",
		SMTPPort:  465,
		Username:  "mcp@example.com",
		Password:  "secret",
	}
	if err := p.sync.SaveAccount(ctx, &acct); err != nil {
		t.Fatal(err)
	}
	plat.imapHandler = func(req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
		return plugingo.IMAPOpResponse{OK: true}, nil
	}
	plat.smtpHandler = func(req plugingo.SMTPSendRequest) (plugingo.SMTPSendResponse, error) {
		return plugingo.SMTPSendResponse{OK: true}, nil
	}

	sendPayload, _ := json.Marshal(map[string]any{
		"tool": "send_message",
		"arguments": map[string]any{
			"account_id": "mcp-scope-1",
			"to":         []string{"bob@example.com"},
			"subject":    "Hi",
			"text_body":  "Hello",
		},
	})
	deletePayload, _ := json.Marshal(map[string]any{
		"tool": "delete_message",
		"arguments": map[string]any{
			"account_id":  "mcp-scope-1",
			"message_ids": []string{"INBOX:1"},
		},
	})

	// send_message succeeds with apps:write, fails with apps:read.
	if res := p.OnMCPTool(ctx, plugingo.ProviderRequest{
		Contract:     plugingo.ProviderMCPTool,
		ID:           "send_message",
		Operation:    "call",
		MailboxID:    42,
		CallerScopes: []string{"apps:write"},
		Payload:      sendPayload,
	}); !res.OK {
		t.Fatalf("send_message with apps:write failed: %+v", res)
	}
	if res := p.OnMCPTool(ctx, plugingo.ProviderRequest{
		Contract:     plugingo.ProviderMCPTool,
		ID:           "send_message",
		Operation:    "call",
		MailboxID:    42,
		CallerScopes: []string{"apps:read"},
		Payload:      sendPayload,
	}); res.OK || res.Error != "FORBIDDEN" {
		t.Fatalf("send_message with apps:read = %+v, want FORBIDDEN", res)
	}

	// delete_message succeeds with apps:destructive, fails with apps:write.
	if res := p.OnMCPTool(ctx, plugingo.ProviderRequest{
		Contract:     plugingo.ProviderMCPTool,
		ID:           "delete_message",
		Operation:    "call",
		MailboxID:    42,
		CallerScopes: []string{"apps:destructive"},
		Payload:      deletePayload,
	}); !res.OK {
		t.Fatalf("delete_message with apps:destructive failed: %+v", res)
	}
	if res := p.OnMCPTool(ctx, plugingo.ProviderRequest{
		Contract:     plugingo.ProviderMCPTool,
		ID:           "delete_message",
		Operation:    "call",
		MailboxID:    42,
		CallerScopes: []string{"apps:write"},
		Payload:      deletePayload,
	}); res.OK || res.Error != "FORBIDDEN" {
		t.Fatalf("delete_message with apps:write = %+v, want FORBIDDEN", res)
	}
}
