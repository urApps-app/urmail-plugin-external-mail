package extapp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

// Record access even if a write leaves the value unchanged or a read error
// would normally be ignored. Listing key names is the only allowed access.
type cacheLayoutProbe struct {
	*pagingFailure
	t        *testing.T
	unscoped map[string]bool
	ttls     map[string]int64
}

func (p *cacheLayoutProbe) KVGet(ctx context.Context, key string) ([]byte, bool, error) {
	if p.unscoped[key] {
		p.t.Fatalf("unscoped read: %q", key)
	}
	return p.mockPlatform.KVGet(ctx, key)
}
func (p *cacheLayoutProbe) KVPut(ctx context.Context, key string, value []byte, ttl int64) error {
	if p.unscoped[key] {
		p.t.Fatalf("unscoped write: %q", key)
	}
	p.ttls[key] = ttl
	return p.mockPlatform.KVPut(ctx, key, value, ttl)
}
func (p *cacheLayoutProbe) KVDelete(ctx context.Context, key string) error {
	if p.unscoped[key] {
		p.t.Fatalf("unscoped delete: %q", key)
	}
	return p.mockPlatform.KVDelete(ctx, key)
}

func TestMixedCacheLayoutsKeepUnscopedValuesUntouched(t *testing.T) {
	ctx := context.Background()
	platform := &cacheLayoutProbe{&pagingFailure{mockPlatform: newMockPlatform()}, t, map[string]bool{}, map[string]int64{}}
	platform.configJSON = `{"config":{"body_cache_ttl_seconds":600,"max_indexed_messages_per_folder":1}}`
	app, err := NewWASMPlugin(platform)
	if err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef"
	const folder = "Project:Asia:2026"
	account := LinkedAccount{ID: id, MailboxID: 42, Enabled: true}
	if err := app.sync.SaveAccount(ctx, &account); err != nil {
		t.Fatal(err)
	}
	// Force a second body page with current keys following legacy entries.
	for i := range 264 {
		prefix := kvBodyPrefix
		if i >= 260 {
			prefix = kvRawBodyPrefix
		}
		platform.unscoped[fmt.Sprintf("%s%s:%032x", prefix, id, i)] = true
	}
	for _, prefix := range []string{kvIndexPrefix, kvCursorPrefix, kvFolderCachePrefix} {
		platform.unscoped[prefix+id+":"+folder] = true
		platform.unscoped[prefix+"1234567890123456:INBOX"] = true
	}
	platform.unscoped[kvFoldersListPrefix+id] = true
	for k := range platform.unscoped {
		platform.kv[k] = []byte("untouched")
	}
	current := []string{bodyKVKey(42, id, "one"), rawBodyKVKey(42, id, "one")}
	for _, k := range current {
		platform.kv[k] = []byte("current")
	}
	idx := indexKVKey(42, id, folder)
	platform.kv[idx] = []byte(`[{"provider_native_id":"one"},{"provider_native_id":"two"}]`)
	platform.kv[cursorKVKey(42, id, folder)] = []byte(`{}`)
	for range 2 {
		if response := app.OnConfigChanged(ctx); !response.OK {
			t.Fatal(response.Error)
		}
		for _, key := range current {
			if platform.ttls[key] != 600 {
				t.Fatalf("missing TTL update for %q", key)
			}
		}
		inbox, err := app.sync.UnifiedInbox(ctx, 42, UnifiedInboxQuery{Folder: folder})
		if err != nil || inbox.Total != 1 || inbox.Messages[0].ProviderNativeID != "one" {
			t.Fatalf("unified inbox=%+v err=%v", inbox, err)
		}
	}
	// Resume a pending account removal on tick. No unscoped entry is owned by this mailbox.
	platform.kv[purgeKey(42, id)] = []byte("removing")
	if _, failed, _ := app.sync.RunTickSync(ctx, PluginConfig{}); failed != 0 {
		t.Fatal("tick failed")
	}
	if string(platform.kv[purgeKey(42, id)]) != "removed" {
		t.Fatal("cleanup did not complete")
	}
	for _, key := range append(current, idx) {
		if _, ok := platform.kv[key]; ok {
			t.Fatalf("scoped key remains %q", key)
		}
	}
	for k := range platform.unscoped {
		if string(platform.kv[k]) != "untouched" {
			t.Fatalf("unscoped key changed: %q", k)
		}
	}
}

func TestConfigRefreshRejectsMalformedCurrentKeys(t *testing.T) {
	digest := strings.Repeat("a", 32)
	for _, key := range []string{"body:42:missing", "raw:42:acct:truncated", "body:0:acct:" + digest, "raw:42::" + digest, "body:42:acct:" + digest + ":extra", "idx:42:missing", "idx:42::INBOX", "ix2:0123456789abcdef:INBOX", "idx:42:acct:INBOX"} {
		t.Run(key, func(t *testing.T) {
			platform := newMockPlatform()
			platform.kv[key] = []byte("broken")
			app, err := NewWASMPlugin(platform)
			if err != nil {
				t.Fatal(err)
			}
			if r := app.OnConfigChanged(context.Background()); r.OK || r.Error == "" {
				t.Fatalf("unexpected success: %+v", r)
			}
		})
	}
}

// Match the production adapter's conditional publication and inject failures
// before publication or after a commit whose acknowledgment was lost.
type retentionProbe struct {
	*cacheLayoutProbe
	bodyWrites   []string
	before       func(string)
	lostAck      bool
	rejectCursor bool
}

func newRetentionProbe(t *testing.T) *retentionProbe {
	m := newMockPlatform()
	m.configJSON = `{"config":{"body_cache_ttl_seconds":600,"max_indexed_messages_per_folder":1}}`
	return &retentionProbe{cacheLayoutProbe: &cacheLayoutProbe{&pagingFailure{mockPlatform: m}, t, map[string]bool{}, map[string]int64{}}}
}

func (p *retentionProbe) KVPage(ctx context.Context, prefix, cursor string, limit int) ([]string, string, error) {
	if cursor != "" && p.rejectCursor {
		return nil, "", fmt.Errorf("kv_list returned HTTP 400")
	}
	return p.pagingFailure.KVPage(ctx, prefix, cursor, limit)
}

func (p *retentionProbe) KVPublish(ctx context.Context, key string, raw []byte, expected, guard string, ttl int64) error {
	if p.before != nil {
		p.before(key)
	}
	old, found := p.kv[key]
	_, blocked := p.kv[guard]
	if plugingo.KVDigest(old, found) != expected || blocked {
		return fmt.Errorf("KV_CONFLICT")
	}
	if err := p.KVPut(ctx, key, raw, ttl); err != nil {
		return err
	}
	if strings.HasPrefix(key, kvBodyPrefix) || strings.HasPrefix(key, kvRawBodyPrefix) {
		if ttl <= 0 || guard == "" {
			p.t.Fatal("unfenced or permanent body write")
		}
		p.bodyWrites = append(p.bodyWrites, key)
		if p.lostAck {
			return fmt.Errorf("missing acknowledgment")
		}
	}
	return nil
}

func (p *retentionProbe) state() retentionPass {
	var state retentionPass
	if err := json.Unmarshal(p.kv[retentionKey], &state); err != nil {
		p.t.Fatal(err)
	}
	return state
}

func (p *retentionProbe) tick() plugingo.TickResponse {
	app, _ := NewWASMPlugin(p)
	return app.OnTick(context.Background(), plugingo.TickRequest{TickName: "sync_external_mail"})
}

func TestRetentionResumesMixedLayoutsAndSurvivesReload(t *testing.T) {
	m := newRetentionProbe(t)
	app, _ := NewWASMPlugin(m)
	ctx := context.Background()
	for i := range 264 {
		key := fmt.Sprintf("body:0123456789abcdef:%032x", i)
		m.unscoped[key] = true
		m.kv[key] = []byte("opaque")
	}
	for _, key := range []string{"idx:abcdef0123456789:Project:Asia", "idx:1234567890123456:INBOX"} {
		m.unscoped[key] = true
		m.kv[key] = []byte("opaque")
	}
	for i := range 66 {
		m.kv[bodyKVKey(42, "acct", fmt.Sprint(i))] = []byte("body")
	}
	m.kv[rawBodyKVKey(42, "acct", "raw")] = []byte("raw")
	m.kv[indexKVKey(42, "acct", "Project:Asia")] = []byte(`[{"provider_native_id":"one"},{"provider_native_id":"two"}]`)
	if r := app.OnConfigChanged(ctx); !r.OK || len(m.bodyWrites) != 1 || m.state().LeaseUntil != 0 {
		t.Fatalf("initial pass %v writes=%d", r, len(m.bodyWrites))
	}
	if m.ttls[m.bodyWrites[0]] != 600 {
		t.Fatal("incorrect initial TTL")
	}
	m.nowUnix += 30
	if r := m.tick(); !r.OK || len(m.bodyWrites) != 11 {
		t.Fatalf("first tick %v writes=%d", r, len(m.bodyWrites))
	}
	if m.state().Cursor == "" {
		t.Fatal("no opaque cursor checkpoint")
	}
	m.rejectCursor = true
	if r := m.tick(); r.OK || m.state().Cursor != "" || m.state().After == "" {
		t.Fatalf("cursor not reset safely: %v", r)
	}
	m.rejectCursor = false
	for n := 0; n < 15 && m.state().Stage < 4; n++ {
		if r := m.tick(); !r.OK {
			t.Fatal(r.Error)
		}
	}
	if m.state().Stage != 4 || len(m.bodyWrites) != 67 {
		t.Fatalf("pass incomplete: %+v, writes=%d", m.state(), len(m.bodyWrites))
	}
	for i, key := range m.bodyWrites {
		if i > 0 && (key <= m.bodyWrites[i-1] || m.ttls[key] != 570) {
			t.Fatalf("repeated or renewed: %q", key)
		}
	}
	if idx, err := app.sync.readIndex(ctx, 42, "acct", "Project:Asia"); err != nil || len(idx.messages) != 1 {
		t.Fatalf("index trim: %d %v", len(idx.messages), err)
	}
	m.nowUnix += 10
	if r := app.OnConfigChanged(ctx); !r.OK || len(m.bodyWrites) != 67 {
		t.Fatalf("restarted completed policy: %v", r)
	}
	m.configJSON = `{"config":{"body_cache_ttl_seconds":600,"max_indexed_messages_per_folder":2}}`
	if r := m.tick(); !r.OK || len(m.bodyWrites) != 67 || m.state().Cap != 2 {
		t.Fatalf("cap-only change: %v", r)
	}
	m.configJSON = `{"config":{"body_cache_ttl_seconds":120}}`
	if r := app.OnConfigChanged(ctx); !r.OK || len(m.bodyWrites) != 68 || m.ttls[m.bodyWrites[0]] != 120 {
		t.Fatalf("changed policy did not start: %v", r)
	}
}

func TestRetentionRecoverInterruptedPublication(t *testing.T) {
	m := newRetentionProbe(t)
	app, _ := NewWASMPlugin(m)
	ctx := context.Background()
	key := bodyKVKey(42, "acct", "one")
	m.kv[key] = []byte("body")
	m.lostAck = true
	if r := app.OnConfigChanged(ctx); r.OK || m.state().After != "" || m.ttls[key] != 600 {
		t.Fatalf("lost acknowledgment: %v", r)
	}
	m.lostAck = false
	state := m.state()
	state.LeaseUntil = m.nowUnix + 65
	m.kv[retentionKey], _ = json.Marshal(state)
	m.nowUnix += 15
	if r := m.tick(); !r.OK || len(m.bodyWrites) != 1 {
		t.Fatal("active lease ignored")
	}
	m.nowUnix += 60
	if r := m.tick(); !r.OK || m.ttls[key] != 525 || m.state().Stage != 4 {
		t.Fatalf("replay extended TTL: %v", r)
	}
	m.configJSON = `{"config":{"body_cache_ttl_seconds":60}}`
	m.lostAck = true
	if r := app.OnConfigChanged(ctx); r.OK {
		t.Fatal("ignored interrupted publication")
	}
	m.lostAck = false
	m.nowUnix += 300
	if r := m.tick(); !r.OK || m.ttls[key] != 1 {
		t.Fatalf("overdue entry became permanent: %v", r)
	}
}

func TestRetentionCASAndSyncIsolation(t *testing.T) {
	ctx := context.Background()
	m := newRetentionProbe(t)
	app, _ := NewWASMPlugin(m)
	key := bodyKVKey(42, "acct", "one")
	m.kv[key] = []byte("body")
	m.before = func(k string) {
		if k == retentionKey {
			m.kv[k], _ = json.Marshal(retentionPass{TTL: 120, Cap: 1, Started: m.nowUnix, Stage: 4})
			m.configJSON = `{"config":{"body_cache_ttl_seconds":120,"max_indexed_messages_per_folder":1}}`
		}
	}
	if r := app.OnConfigChanged(ctx); r.OK || m.state().TTL != 120 || len(m.bodyWrites) != 0 {
		t.Fatalf("stale worker overwrote policy: %v", r)
	}
	m.configJSON = `{"config":null}`
	if r := m.tick(); r.OK || m.state().TTL != 120 {
		t.Fatalf("failed config replaced policy: %v", r)
	}
	m.configJSON = `{"config":{"body_cache_ttl_seconds":300}}`
	m.before = func(k string) {
		if k == key {
			m.kv[k] = []byte("changed")
		}
	}
	if r := app.OnConfigChanged(ctx); r.OK || m.state().After != "" || string(m.kv[key]) != "changed" {
		t.Fatalf("stale data publication: %v", r)
	}
	m.before = nil
	m.kv[purgeKey(42, "acct")] = []byte("removing")
	if r := m.tick(); r.OK || string(m.kv[purgeKey(42, "acct")]) != "removed" || len(m.bodyWrites) != 0 {
		t.Fatalf("failed retention blocked sync or bypassed fence: %v", r)
	}
	if r := m.tick(); !r.OK || m.state().Stage != 4 {
		t.Fatalf("unexpected failure after removal: %v", r)
	}
	m.configJSON = `{"config":{"body_cache_ttl_seconds":60}}`
	m.kv["raw:42:acct:broken"] = []byte("bad")
	if r := m.tick(); r.OK || m.state().Stage == 4 {
		t.Fatalf("malformed current key accepted: %v", r)
	}
}

func TestRetentionSoftTimeBudget(t *testing.T) {
	m := newRetentionProbe(t)
	for i := range 5 {
		m.kv[bodyKVKey(42, "acct", fmt.Sprint(i))] = []byte("body")
	}
	m.before = func(k string) {
		if strings.HasPrefix(k, kvBodyPrefix) {
			m.nowUnix += 4
		}
	}
	if r := m.tick(); !r.OK || len(m.bodyWrites) != 1 || m.state().After == "" {
		t.Fatalf("budget not enforced: %v", r)
	}
	m.before = nil
	if r := m.tick(); !r.OK || len(m.bodyWrites) != 5 || m.state().Stage != 4 {
		t.Fatalf("incomplete after resume: %v", r)
	}
}
