package extapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const (
	kvAccountPrefix = "acct:"
	kvCursorPrefix  = "cursor:"
	kvIndexPrefix   = "idx:"
	kvBodyPrefix    = "body:"
)

// StoreAndSync manages KV-persisted linked accounts, incremental sync state,
// indexed message summaries, body cache, and unified inbox aggregation.
type StoreAndSync struct {
	platform Platform
	oauth    *BYOOAuthManager
}

func NewStoreAndSync(platform Platform, oauth *BYOOAuthManager) *StoreAndSync {
	return &StoreAndSync{platform: platform, oauth: oauth}
}

func accountKVKey(id string) string {
	return kvAccountPrefix + id
}

func cursorKVKey(id, folder string) string {
	return kvCursorPrefix + id + ":" + folder
}

func indexKVKey(id, folder string) string {
	return kvIndexPrefix + id + ":" + folder
}

func bodyKVKey(id, nativeID string) string {
	sum := sha256.Sum256([]byte(id + "\x00" + nativeID))
	return kvBodyPrefix + id + ":" + hex.EncodeToString(sum[:16])
}

func (s *StoreAndSync) SaveAccount(ctx context.Context, acct *LinkedAccount) error {
	if acct.ID == "" {
		acct.ID = hex.EncodeToString(s.platform.RandomBytes(8))
	}
	raw, err := json.Marshal(acct)
	if err != nil {
		return err
	}
	return s.platform.KVPut(ctx, accountKVKey(acct.ID), raw, 0)
}

func (s *StoreAndSync) GetAccount(ctx context.Context, id string) (*LinkedAccount, error) {
	raw, ok, err := s.platform.KVGet(ctx, accountKVKey(id))
	if err != nil {
		return nil, err
	}
	if !ok || len(raw) == 0 {
		return nil, fmt.Errorf("account %q not found", id)
	}
	var acct LinkedAccount
	if err := json.Unmarshal(raw, &acct); err != nil {
		return nil, err
	}
	return &acct, nil
}

func (s *StoreAndSync) DeleteAccount(ctx context.Context, mailboxID int64, id string) error {
	acct, err := s.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	if acct.MailboxID != mailboxID {
		return fmt.Errorf("forbidden account access")
	}
	return s.platform.KVDelete(ctx, accountKVKey(id))
}

func (s *StoreAndSync) ListAccounts(ctx context.Context, mailboxID int64) ([]LinkedAccount, error) {
	keys, err := s.platform.KVList(ctx, kvAccountPrefix, 500)
	if err != nil {
		return nil, err
	}
	var out []LinkedAccount
	for _, k := range keys {
		raw, ok, err := s.platform.KVGet(ctx, k)
		if err != nil || !ok {
			continue
		}
		var acct LinkedAccount
		if err := json.Unmarshal(raw, &acct); err != nil {
			continue
		}
		if mailboxID == 0 || acct.MailboxID == mailboxID {
			out = append(out, acct)
		}
	}
	return out, nil
}

func (s *StoreAndSync) ensureFreshToken(ctx context.Context, cfg PluginConfig, acct *LinkedAccount) error {
	if acct.Provider != ProviderGmail && acct.Provider != ProviderMSGraph {
		return nil
	}
	now := s.platform.NowUnix()
	if acct.AccessToken != "" && (acct.TokenExpiresUnix == 0 || acct.TokenExpiresUnix > now+60) {
		return nil
	}
	if acct.RefreshToken == "" {
		return nil
	}
	tok, err := s.oauth.RefreshToken(ctx, cfg, acct.Provider, acct.RefreshToken)
	if err != nil {
		return err
	}
	acct.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		acct.RefreshToken = tok.RefreshToken
	}
	if tok.ExpiresIn > 0 {
		acct.TokenExpiresUnix = now + tok.ExpiresIn
	}
	return s.SaveAccount(ctx, acct)
}

func (s *StoreAndSync) GetCachedBody(ctx context.Context, accountID, nativeID string) (*MessageDetail, bool) {
	raw, ok, err := s.platform.KVGet(ctx, bodyKVKey(accountID, nativeID))
	if err != nil || !ok || len(raw) == 0 {
		return nil, false
	}
	var detail MessageDetail
	if err := json.Unmarshal(raw, &detail); err != nil {
		return nil, false
	}
	return &detail, true
}

func (s *StoreAndSync) PutCachedBody(ctx context.Context, cfg PluginConfig, accountID, nativeID string, detail *MessageDetail) {
	if detail == nil {
		return
	}
	ttl := cfg.BodyCacheTTLSeconds
	if ttl <= 0 {
		ttl = DefaultBodyCacheTTLSec
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return
	}
	_ = s.platform.KVPut(ctx, bodyKVKey(accountID, nativeID), raw, ttl)
}

func (s *StoreAndSync) SyncAccount(ctx context.Context, cfg PluginConfig, acct *LinkedAccount) (int, error) {
	if !acct.Enabled {
		return 0, nil
	}
	if err := s.ensureFreshToken(ctx, cfg, acct); err != nil {
		acct.LastError = err.Error()
		_ = s.SaveAccount(ctx, acct)
		return 0, err
	}

	folder := "INBOX"
	var cur SyncCursorState
	if rawCur, ok, err := s.platform.KVGet(ctx, cursorKVKey(acct.ID, folder)); err == nil && ok {
		_ = json.Unmarshal(rawCur, &cur)
	}

	var (
		newMsgs   []MessageSummary
		deletedID []string
		nextCur   SyncCursorState
		syncErr   error
	)
	switch acct.Provider {
	case ProviderGmail:
		gc := NewGmailClient(s.platform, "", acct.AccessToken)
		var nextHist string
		newMsgs, deletedID, nextHist, syncErr = gc.SyncDelta(ctx, cur.Cursor, 50)
		nextCur = SyncCursorState{Folder: folder, Cursor: nextHist, UpdatedUnix: s.platform.NowUnix()}
	case ProviderMSGraph:
		mc := NewMSGraphClient(s.platform, "", acct.AccessToken)
		var nextLink string
		newMsgs, deletedID, nextLink, syncErr = mc.SyncDelta(ctx, "Inbox", cur.Cursor, 50)
		nextCur = SyncCursorState{Folder: folder, Cursor: nextLink, UpdatedUnix: s.platform.NowUnix()}
	case ProviderGenericIMAPSMTP:
		ic := NewIMAPSMTPClient(s.platform, *acct)
		newMsgs, nextCur, syncErr = ic.SyncDelta(ctx, folder, cur, 50)
	default:
		return 0, fmt.Errorf("unsupported provider %q", acct.Provider)
	}

	if syncErr != nil {
		acct.LastError = syncErr.Error()
		_ = s.SaveAccount(ctx, acct)
		return 0, syncErr
	}

	// Merge into indexed summaries in KV.
	existing := s.loadIndexedMessages(ctx, acct.ID, folder)
	byID := make(map[string]MessageSummary, len(existing)+len(newMsgs))
	for _, m := range existing {
		byID[m.ProviderNativeID] = m
	}
	for _, delID := range deletedID {
		delete(byID, delID)
	}
	for _, m := range newMsgs {
		byID[m.ProviderNativeID] = m
	}

	merged := make([]MessageSummary, 0, len(byID))
	for _, m := range byID {
		merged = append(merged, m)
	}
	sort.Slice(merged, func(i, j int) bool {
		return msgSortUnix(merged[i]) > msgSortUnix(merged[j])
	})
	if len(merged) > 200 {
		merged = merged[:200]
	}

	rawIdx, _ := json.Marshal(merged)
	_ = s.platform.KVPut(ctx, indexKVKey(acct.ID, folder), rawIdx, 0)
	rawCur, _ := json.Marshal(nextCur)
	_ = s.platform.KVPut(ctx, cursorKVKey(acct.ID, folder), rawCur, 0)

	acct.LastSyncUnix = s.platform.NowUnix()
	acct.LastError = ""
	_ = s.SaveAccount(ctx, acct)
	return len(newMsgs), nil
}

func (s *StoreAndSync) loadIndexedMessages(ctx context.Context, accountID, folder string) []MessageSummary {
	raw, ok, err := s.platform.KVGet(ctx, indexKVKey(accountID, folder))
	if err != nil || !ok || len(raw) == 0 {
		return nil
	}
	var out []MessageSummary
	_ = json.Unmarshal(raw, &out)
	return out
}

func (s *StoreAndSync) RunTickSync(ctx context.Context, cfg PluginConfig) (int, int) {
	accts, err := s.ListAccounts(ctx, 0)
	if err != nil {
		return 0, 1
	}
	synced := 0
	failed := 0
	for i := range accts {
		if !accts[i].Enabled {
			continue
		}
		if _, err := s.SyncAccount(ctx, cfg, &accts[i]); err != nil {
			failed++
			continue
		}
		synced++
	}
	return synced, failed
}

func (s *StoreAndSync) UnifiedInbox(ctx context.Context, mailboxID int64, folder, query string, limit, offset int) (*UnifiedInboxResult, error) {
	if limit <= 0 {
		limit = DefaultUnifiedInboxLimit
	}
	if limit > MaxUnifiedInboxLimit {
		limit = MaxUnifiedInboxLimit
	}
	if offset < 0 {
		offset = 0
	}
	if folder == "" {
		folder = "INBOX"
	}
	q := strings.ToLower(strings.TrimSpace(query))

	accts, err := s.ListAccounts(ctx, mailboxID)
	if err != nil {
		return nil, err
	}
	var all []UnifiedMessage
	for _, acct := range accts {
		if !acct.Enabled {
			continue
		}
		msgs := s.loadIndexedMessages(ctx, acct.ID, folder)
		for _, m := range msgs {
			if q != "" && !matchesQuery(m, q) {
				continue
			}
			all = append(all, UnifiedMessage{
				MessageSummary: m,
				AccountID:      acct.ID,
				Provider:       acct.Provider,
				AccountEmail:   acct.Email,
				SortUnix:       msgSortUnix(m),
			})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].SortUnix > all[j].SortUnix
	})

	total := len(all)
	if offset >= total {
		return &UnifiedInboxResult{Messages: []UnifiedMessage{}, Total: total, HasMore: false}, nil
	}
	end := min(offset+limit, total)
	return &UnifiedInboxResult{
		Messages: all[offset:end],
		Total:    total,
		HasMore:  end < total,
	}, nil
}

func msgSortUnix(m MessageSummary) int64 {
	if m.Date != nil {
		return m.Date.Unix()
	}
	if m.InternalDate != nil {
		return m.InternalDate.Unix()
	}
	return 0
}

func matchesQuery(m MessageSummary, q string) bool {
	if strings.Contains(strings.ToLower(m.Subject), q) || strings.Contains(strings.ToLower(m.Snippet), q) {
		return true
	}
	for _, f := range m.From {
		if strings.Contains(strings.ToLower(f.Email), q) || strings.Contains(strings.ToLower(f.Name), q) {
			return true
		}
	}
	return false
}
