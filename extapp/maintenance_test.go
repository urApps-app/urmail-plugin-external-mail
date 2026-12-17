package extapp

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
)

type gatewayLimit struct{ *mockPlatform }

func (g *gatewayLimit) KVList(ctx context.Context, prefix string, _ int) ([]string, error) {
	keys, err := g.mockPlatform.KVList(ctx, prefix, 0)
	sort.Strings(keys)
	return keys[:min(len(keys), 100)], err
}
func TestDeleteAccountRechecksShortPage(t *testing.T) {
	ctx := context.Background()
	plat := &gatewayLimit{newMockPlatform()}
	p, _ := NewWASMPlugin(plat)
	acct := LinkedAccount{ID: "bound-42", MailboxID: 42, Email: "member@example.org", Provider: ProviderGenericIMAPSMTP, Enabled: true}
	if err := p.sync.SaveAccount(ctx, &acct); err != nil {
		t.Fatal(err)
	}
	for i := range 105 {
		plat.kv[bodyKVKey(42, "bound-42", fmt.Sprint(i))] = []byte("review")
	}
	err := p.sync.DeleteAccount(ctx, 42, "bound-42")
	keys, _ := plat.KVList(ctx, "body:", 0)
	t.Logf("deleteErr=%v leftoverBodies=%d", err, len(keys))
	if len(keys) > 0 {
		t.Error("account data not fully cleared")
	}
}
func TestDeniedMailboxBackoffAcrossRestarts(t *testing.T) {
	ctx := context.Background()
	plat := newMockPlatform()
	p, _ := NewWASMPlugin(plat)
	acct := LinkedAccount{ID: "bound-42", MailboxID: 42, Email: "member@example.org", Provider: ProviderGenericIMAPSMTP, Enabled: true}
	if err := p.sync.SaveAccount(ctx, &acct); err != nil {
		t.Fatal(err)
	}
	n := 0
	plat.sourceAccess = func() int { n++; return 403 }
	for range 3 {
		p, _ = NewWASMPlugin(plat)
		p.sync.RunTickSync(ctx, PluginConfig{})
		plat.nowUnix += 300
	}
	updated, _ := p.sync.GetAccount(ctx, "bound-42")
	t.Logf("accessChecks=%d nextRetry=%d", n, updated.NextRetryUnix)
	if n != 1 {
		t.Error("denied mailbox requested every tick")
	}
}

type pagingFailure struct {
	*mockPlatform
	deleteBudget int
}

func (p *pagingFailure) KVPage(ctx context.Context, prefix, cursor string, limit int) ([]string, string, error) {
	all, err := p.KVList(ctx, prefix, 0)
	sort.Strings(all)
	if cursor != "" {
		all = all[sort.Search(len(all), func(n int) bool { return all[n] > cursor }):]
	}
	if len(all) > limit {
		return all[:limit], all[limit-1], err
	}
	return all, "", err
}
func (p *pagingFailure) KVDelete(ctx context.Context, key string) error {
	if strings.HasPrefix(key, kvBodyPrefix) {
		if p.deleteBudget == 0 {
			return fmt.Errorf("interrupted")
		}
		p.deleteBudget--
	}
	return p.mockPlatform.KVDelete(ctx, key)
}

func TestInterruptedRemovalFencesWritesAndResumesAcrossPages(t *testing.T) {
	ctx := context.Background()
	plat := &pagingFailure{newMockPlatform(), 132}
	p, _ := NewWASMPlugin(plat)
	acct := LinkedAccount{ID: "bound_42", MailboxID: 42, Enabled: true}
	if err := p.sync.SaveAccount(ctx, &acct); err != nil {
		t.Fatal(err)
	}
	for i := range 1001 {
		plat.kv[bodyKVKey(42, acct.ID, fmt.Sprint(i))] = []byte("body")
	}
	sibling := bodyKVKey(42, "boundX42", "1")
	plat.kv[sibling] = []byte("keep")
	if keys, err := p.sync.keys(ctx, kvBodyPrefix); err != nil || len(keys) != 1002 {
		t.Fatalf("keys=%d err=%v", len(keys), err)
	}
	if err := p.sync.DeleteAccount(ctx, 42, acct.ID); err == nil {
		t.Fatal("reported success despite interrupted deletion")
	}
	if _, present := plat.kv[secretAccountKVKey(acct.ID)]; present {
		t.Fatal("secret not removed first")
	}
	if err := p.sync.SaveAccount(ctx, &acct); err == nil {
		t.Fatal("removed account was restored")
	}
	p.sync.PutCachedFolders(ctx, 42, acct.ID, []Folder{{Name: "INBOX"}})
	if _, ok := plat.kv[foldersListKVKey(42, acct.ID)]; ok {
		t.Fatal("late cache write")
	}
	plat.deleteBudget = 1100
	p, _ = NewWASMPlugin(plat)
	if err := p.sync.resumeRemovals(ctx); err != nil {
		t.Fatal(err)
	}
	if keys, err := p.sync.keys(ctx, kvBodyPrefix); err != nil || len(keys) != 1 || keys[0] != sibling {
		t.Fatalf("remaining=%v err=%v", len(keys), err)
	}
	if string(plat.kv[purgeKey(42, acct.ID)]) != "removed" {
		t.Fatal("cleanup did not finish")
	}
}
