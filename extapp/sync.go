package extapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

const (
	secretAccountPrefix     = "secret:acct:"
	kvAccountPrefix         = "acct:"
	kvMailboxAccountsPrefix = "mb_accts:"
	kvCursorPrefix          = "cursor:"
	kvIndexPrefix           = "idx:"
	kvBodyPrefix            = "body:"
	kvRawBodyPrefix         = "raw:"
	kvFolderCachePrefix     = "fcache:"
	kvFoldersListPrefix     = "flist:"
	folderCacheTTLSec       = 180
)

// StoreAndSync manages KV-persisted linked accounts, incremental sync state,
// indexed message summaries, body cache, and unified inbox aggregation.
type StoreAndSync struct {
	platform Platform
	oauth    *BYOOAuthManager

	// acctMu serializes account create/delete/index/quota accounting so
	// concurrent requests cannot interleave the read-modify-write of the
	// mailbox account index or slip past the binding quota
	// (X-2f316cf3da / X-3bf74ce52b / X-3b7921b254 / X-97d097a8d8).
	acctMu sync.Mutex
}

// lockAccountIndex / unlockAccountIndex guard the whole quota-check → save
// sequence in the HTTP and OAuth handlers.
func (s *StoreAndSync) lockAccountIndex()   { s.acctMu.Lock() }
func (s *StoreAndSync) unlockAccountIndex() { s.acctMu.Unlock() }

func NewStoreAndSync(platform Platform, oauth *BYOOAuthManager) *StoreAndSync {
	return &StoreAndSync{platform: platform, oauth: oauth}
}

func secretAccountKVKey(id string) string {
	return secretAccountPrefix + id
}

func accountKVKey(id string) string {
	return kvAccountPrefix + id
}

func mailboxAccountsKVKey(mailboxID int64) string {
	return fmt.Sprintf("%s%d", kvMailboxAccountsPrefix, mailboxID)
}

func cursorKVKey(mailboxID int64, id, folder string) string {
	return fmt.Sprintf("%s%d:%s:%s", kvCursorPrefix, mailboxID, id, folder)
}

func indexKVKey(mailboxID int64, id, folder string) string {
	return fmt.Sprintf("%s%d:%s:%s", kvIndexPrefix, mailboxID, id, folder)
}

func bodyKVKey(mailboxID int64, id, nativeID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s", mailboxID, id, nativeID)))
	return fmt.Sprintf("%s%d:%s:%s", kvBodyPrefix, mailboxID, id, hex.EncodeToString(sum[:16]))
}

func rawBodyKVKey(mailboxID int64, id, nativeID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s", mailboxID, id, nativeID)))
	return fmt.Sprintf("%s%d:%s:%s", kvRawBodyPrefix, mailboxID, id, hex.EncodeToString(sum[:16]))
}

func folderCacheKVKey(mailboxID int64, id, folder string) string {
	return fmt.Sprintf("%s%d:%s:%s", kvFolderCachePrefix, mailboxID, id, folder)
}

func foldersListKVKey(mailboxID int64, id string) string {
	return fmt.Sprintf("%s%d:%s", kvFoldersListPrefix, mailboxID, id)
}

type cachedFolderPage struct {
	Messages   []MessageSummary `json:"messages"`
	NextCursor string           `json:"next_cursor,omitempty"`
	Total      int              `json:"total"`
}

func (s *StoreAndSync) GetCachedFolders(ctx context.Context, mailboxID int64, accountID string) ([]Folder, bool) {
	raw, ok, err := s.platform.KVGet(ctx, foldersListKVKey(mailboxID, accountID))
	if err != nil || !ok || len(raw) == 0 {
		return nil, false
	}
	var folders []Folder
	if err := json.Unmarshal(raw, &folders); err != nil {
		return nil, false
	}
	for i := range folders {
		if strings.Contains(folders[i].Name, "&") {
			folders[i].Name = decodeIMAPModifiedUTF7(folders[i].Name)
		}
		if folders[i].SpecialUse == "" {
			folders[i].SpecialUse = extractIMAPSpecialUse(folders[i].Flags)
		}
	}
	return folders, true
}

func (s *StoreAndSync) PutCachedFolders(ctx context.Context, mailboxID int64, accountID string, folders []Folder) {
	if len(folders) == 0 {
		return
	}
	if raw, err := json.Marshal(folders); err == nil {
		_ = s.platform.KVPut(ctx, foldersListKVKey(mailboxID, accountID), raw, folderCacheTTLSec)
	}
}

func (s *StoreAndSync) GetCachedFolderPage(ctx context.Context, mailboxID int64, accountID, folder string) ([]MessageSummary, string, int, bool) {
	raw, ok, err := s.platform.KVGet(ctx, folderCacheKVKey(mailboxID, accountID, folder))
	if err != nil || !ok || len(raw) == 0 {
		return nil, "", 0, false
	}
	var page cachedFolderPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, "", 0, false
	}
	for i := range page.Messages {
		normalizeMessageSummary(&page.Messages[i])
	}
	return page.Messages, page.NextCursor, page.Total, true
}

func (s *StoreAndSync) PutCachedFolderPage(ctx context.Context, mailboxID int64, accountID, folder string, msgs []MessageSummary, nextCursor string, total int) {
	raw, err := json.Marshal(cachedFolderPage{
		Messages:   msgs,
		NextCursor: nextCursor,
		Total:      total,
	})
	if err != nil {
		return
	}
	_ = s.platform.KVPut(ctx, folderCacheKVKey(mailboxID, accountID, folder), raw, folderCacheTTLSec)
}

func (s *StoreAndSync) InvalidateAccountFolderCaches(ctx context.Context, mailboxID int64, accountID string, includeFolders bool) {
	if includeFolders {
		_ = s.platform.KVDelete(ctx, foldersListKVKey(mailboxID, accountID))
	}
	keys, err := s.platform.KVList(ctx, fmt.Sprintf("%s%d:%s:", kvFolderCachePrefix, mailboxID, accountID), 200)
	if err != nil {
		return
	}
	for _, k := range keys {
		_ = s.platform.KVDelete(ctx, k)
	}
}

func (s *StoreAndSync) SaveAccount(ctx context.Context, acct *LinkedAccount) error {
	if acct.ID == "" {
		acct.ID = hex.EncodeToString(s.platform.RandomBytes(8))
	}
	if acct.AuthStatus == "" {
		acct.AuthStatus = AuthStatusOK
	}
	raw, err := json.Marshal(acct)
	if err != nil {
		return err
	}
	if err := s.platform.KVPut(ctx, secretAccountKVKey(acct.ID), raw, 0); err != nil {
		return err
	}
	_ = s.platform.KVDelete(ctx, accountKVKey(acct.ID))
	if acct.MailboxID > 0 {
		return s.addAccountToMailboxIndex(ctx, acct.MailboxID, acct.ID)
	}
	return nil
}

func (s *StoreAndSync) loadMailboxAccountIndex(ctx context.Context, mailboxID int64) ([]string, bool, error) {
	raw, ok, err := s.platform.KVGet(ctx, mailboxAccountsKVKey(mailboxID))
	if err != nil || !ok {
		return nil, ok, err
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, false, err
	}
	return ids, true, nil
}

func (s *StoreAndSync) saveMailboxAccountIndex(ctx context.Context, mailboxID int64, ids []string) error {
	if ids == nil {
		ids = []string{}
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return s.platform.KVPut(ctx, mailboxAccountsKVKey(mailboxID), raw, 0)
}

func (s *StoreAndSync) addAccountToMailboxIndex(ctx context.Context, mailboxID int64, id string) error {
	s.acctMu.Lock()
	defer s.acctMu.Unlock()
	ids, ok, err := s.loadMailboxAccountIndex(ctx, mailboxID)
	if err != nil {
		return err
	}
	if !ok {
		// Migrate any existing accounts for this mailbox before adding the new ID.
		existing, err := s.scanAccountsForMailbox(ctx, mailboxID)
		if err == nil {
			for _, a := range existing {
				ids = append(ids, a.ID)
			}
		}
	}
	for _, existingID := range ids {
		if existingID == id {
			return s.saveMailboxAccountIndex(ctx, mailboxID, ids)
		}
	}
	ids = append(ids, id)
	return s.saveMailboxAccountIndex(ctx, mailboxID, ids)
}

func (s *StoreAndSync) removeAccountFromMailboxIndex(ctx context.Context, mailboxID int64, id string) error {
	s.acctMu.Lock()
	defer s.acctMu.Unlock()
	ids, ok, err := s.loadMailboxAccountIndex(ctx, mailboxID)
	if err != nil || !ok {
		return err
	}
	filtered := make([]string, 0, len(ids))
	for _, existingID := range ids {
		if existingID != id {
			filtered = append(filtered, existingID)
		}
	}
	return s.saveMailboxAccountIndex(ctx, mailboxID, filtered)
}

func (s *StoreAndSync) GetAccount(ctx context.Context, id string) (*LinkedAccount, error) {
	return s.getAccountForMailbox(ctx, 0, id)
}

func (s *StoreAndSync) getAccountForMailbox(ctx context.Context, mailboxID int64, id string) (*LinkedAccount, error) {
	raw, ok, err := s.platform.KVGet(ctx, secretAccountKVKey(id))
	if err != nil || !ok || len(raw) == 0 {
		// Graceful fallback for legacy acct:<id> entries.
		raw, ok, err = s.platform.KVGet(ctx, accountKVKey(id))
		if err != nil {
			return nil, err
		}
		if !ok || len(raw) == 0 {
			return nil, fmt.Errorf("account %q not found", id)
		}
	}
	var acct LinkedAccount
	if err := json.Unmarshal(raw, &acct); err != nil {
		return nil, err
	}
	if mailboxID > 0 && acct.MailboxID != mailboxID {
		return nil, fmt.Errorf("account not found")
	}
	if err := decryptAccountCredentials(ctx, s.platform, &acct); err != nil {
		return nil, err
	}
	return &acct, nil
}

// accountRecordExists reports whether the account record (secret or legacy
// plaintext) is still stored.
func (s *StoreAndSync) accountRecordExists(ctx context.Context, id string) (bool, error) {
	if _, ok, err := s.platform.KVGet(ctx, secretAccountKVKey(id)); err != nil {
		return false, err
	} else if ok {
		return true, nil
	}
	if _, ok, err := s.platform.KVGet(ctx, accountKVKey(id)); err != nil {
		return false, err
	} else if ok {
		return true, nil
	}
	return false, nil
}

// saveAccountWriteBack persists sync/token-refresh state for an existing
// account, refusing to resurrect an account deleted concurrently
// (F-fd8aa0ec3c).
func (s *StoreAndSync) saveAccountWriteBack(ctx context.Context, acct *LinkedAccount) error {
	exists, err := s.accountRecordExists(ctx, acct.ID)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("account %q was deleted; refusing to resurrect", acct.ID)
	}
	return s.SaveAccount(ctx, acct)
}

// deleteKeysByPrefixDrained loops KVList/KVDelete until a page returns fewer
// keys than the limit or a pass deletes zero keys (preventing infinite loops
// when KVDelete fails on a full page) (X-f20a381d03 / X-74d2121d07).
func (s *StoreAndSync) deleteKeysByPrefixDrained(ctx context.Context, prefix string) error {
	const listLimit = 500
	var firstErr error
	for {
		keys, err := s.platform.KVList(ctx, prefix, listLimit)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		deletedCount := 0
		for _, k := range keys {
			if err := s.platform.KVDelete(ctx, k); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			deletedCount++
		}
		if deletedCount == 0 || len(keys) < listLimit {
			break
		}
	}
	return firstErr
}

func (s *StoreAndSync) DeleteAccount(ctx context.Context, mailboxID int64, id string) error {
	acct, err := s.getAccountForMailbox(ctx, mailboxID, id)
	if err != nil {
		return err
	}
	if acct.MailboxID != mailboxID {
		return fmt.Errorf("forbidden account access")
	}
	if err := s.platform.KVDelete(ctx, secretAccountKVKey(id)); err != nil {
		return err
	}
	// A legacy plaintext record left behind keeps the account half-alive:
	// report the failure instead of claiming success (X-80e76e73d6).
	if err := s.platform.KVDelete(ctx, accountKVKey(id)); err != nil {
		return err
	}
	if err := s.removeAccountFromMailboxIndex(ctx, mailboxID, id); err != nil {
		return err
	}
	_ = s.platform.KVDelete(ctx, foldersListKVKey(mailboxID, id))
	for _, prefix := range []string{kvFolderCachePrefix, kvIndexPrefix, kvCursorPrefix, kvBodyPrefix, kvRawBodyPrefix} {
		if err := s.deleteKeysByPrefixDrained(ctx, fmt.Sprintf("%s%d:%s:", prefix, mailboxID, id)); err != nil {
			return err
		}
	}
	return nil
}

func (s *StoreAndSync) scanAccountsForMailbox(ctx context.Context, mailboxID int64) ([]LinkedAccount, error) {
	secretKeys, err := s.platform.KVList(ctx, secretAccountPrefix, 5000)
	if err != nil {
		return nil, err
	}
	legacyKeys, legacyErr := s.platform.KVList(ctx, kvAccountPrefix, 5000)
	if legacyErr != nil && len(secretKeys) == 0 {
		return nil, legacyErr
	}
	seen := make(map[string]struct{}, len(secretKeys)+len(legacyKeys))
	var out []LinkedAccount
	for _, k := range append(secretKeys, legacyKeys...) {
		raw, ok, err := s.platform.KVGet(ctx, k)
		if err != nil || !ok {
			continue
		}
		var acct LinkedAccount
		if err := json.Unmarshal(raw, &acct); err != nil {
			continue
		}
		if _, exists := seen[acct.ID]; exists {
			continue
		}
		seen[acct.ID] = struct{}{}
		if mailboxID != 0 && acct.MailboxID != mailboxID {
			continue
		}
		if err := decryptAccountCredentials(ctx, s.platform, &acct); err != nil {
			continue
		}
		out = append(out, acct)
	}
	return out, nil
}

func (s *StoreAndSync) ListAccounts(ctx context.Context, mailboxID int64) ([]LinkedAccount, error) {
	if mailboxID == 0 {
		// The index exposes only mailbox IDs. Read credentials only after checking
		// current access for that owner; a revoked owner's rows stay untouched.
		keys, err := s.platform.KVList(ctx, kvMailboxAccountsPrefix, 5000)
		if err != nil {
			return nil, err
		}
		var accounts []LinkedAccount
		for _, key := range keys {
			owner, err := strconv.ParseInt(strings.TrimPrefix(key, kvMailboxAccountsPrefix), 10, 64)
			if err != nil || owner <= 0 || !s.mailboxSourceEnabled(ctx, owner) {
				continue
			}
			items, err := s.ListAccounts(ctx, owner)
			if err != nil {
				return nil, err
			}
			accounts = append(accounts, items...)
		}
		return accounts, nil
	}
	ids, ok, err := s.loadMailboxAccountIndex(ctx, mailboxID)
	if err != nil {
		return nil, err
	}
	if !ok {
		out, err := s.scanAccountsForMailbox(ctx, mailboxID)
		if err != nil {
			return nil, err
		}
		migratedIDs := make([]string, 0, len(out))
		for _, acct := range out {
			migratedIDs = append(migratedIDs, acct.ID)
		}
		_ = s.saveMailboxAccountIndex(ctx, mailboxID, migratedIDs)
		return out, nil
	}
	var out []LinkedAccount
	for _, id := range ids {
		acct, err := s.getAccountForMailbox(ctx, mailboxID, id)
		if err != nil {
			continue
		}
		if acct.MailboxID == mailboxID {
			out = append(out, *acct)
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
	// Token-refresh write-back must not resurrect a deleted account
	// (F-fd8aa0ec3c).
	return s.saveAccountWriteBack(ctx, acct)
}

func (s *StoreAndSync) GetCachedBody(ctx context.Context, mailboxID int64, accountID, nativeID string) (*MessageDetail, bool) {
	raw, ok, err := s.platform.KVGet(ctx, bodyKVKey(mailboxID, accountID, nativeID))
	if err != nil || !ok || len(raw) == 0 {
		return nil, false
	}
	var detail MessageDetail
	if err := json.Unmarshal(raw, &detail); err != nil {
		return nil, false
	}
	normalizeMessageSummary(&detail.MessageSummary)
	return &detail, true
}

// isMessageIndexed reports whether nativeID is still present in any folder
// index of the account. Unknown state (listing errors) fails closed.
// Uses a single bounded KVList call because KVList has no pagination cursor.
func (s *StoreAndSync) isMessageIndexed(ctx context.Context, mailboxID int64, accountID, nativeID string) bool {
	const listLimit = 500
	prefix := fmt.Sprintf("%s%d:%s:", kvIndexPrefix, mailboxID, accountID)
	keys, err := s.platform.KVList(ctx, prefix, listLimit)
	if err != nil {
		return false
	}
	for _, k := range keys {
		raw, ok, getErr := s.platform.KVGet(ctx, k)
		if getErr != nil || !ok {
			continue
		}
		var msgs []MessageSummary
		if json.Unmarshal(raw, &msgs) != nil {
			continue
		}
		for _, m := range msgs {
			if m.ProviderNativeID == nativeID {
				return true
			}
		}
	}
	return false
}

func (s *StoreAndSync) PutCachedBody(ctx context.Context, cfg PluginConfig, mailboxID int64, accountID, nativeID string, detail *MessageDetail) {
	if detail == nil {
		return
	}
	// Resurrection guard: an in-flight detail fetch must not re-create a
	// cache entry for a message that DeleteLocalIndexedMessages (or a sync
	// deletion) has removed from the index (X-101510ecd1).
	if !s.isMessageIndexed(ctx, mailboxID, accountID, nativeID) {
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
	_ = s.platform.KVPut(ctx, bodyKVKey(mailboxID, accountID, nativeID), raw, ttl)
}

func (s *StoreAndSync) GetCachedRawBody(ctx context.Context, mailboxID int64, accountID, nativeID string) ([]byte, bool) {
	raw, ok, err := s.platform.KVGet(ctx, rawBodyKVKey(mailboxID, accountID, nativeID))
	if err != nil || !ok || len(raw) == 0 {
		return nil, false
	}
	return raw, true
}

func (s *StoreAndSync) PutCachedRawBody(ctx context.Context, cfg PluginConfig, mailboxID int64, accountID, nativeID string, raw []byte) {
	if len(raw) == 0 || len(raw) > MaxAttachmentBytes {
		return
	}
	// Resurrection guard, same as PutCachedBody (X-101510ecd1).
	if !s.isMessageIndexed(ctx, mailboxID, accountID, nativeID) {
		return
	}
	ttl := cfg.BodyCacheTTLSeconds
	if ttl <= 0 {
		ttl = DefaultBodyCacheTTLSec
	}
	_ = s.platform.KVPut(ctx, rawBodyKVKey(mailboxID, accountID, nativeID), raw, ttl)
}

// effectiveBodyTTL resolves the configured body-cache TTL so flag updates
// cannot silently rewrite a reduced retention policy back to the 14-day
// default (X-eb6a1b4a9a).
func effectiveBodyTTL(cfg PluginConfig) int64 {
	if cfg.BodyCacheTTLSeconds > 0 {
		return cfg.BodyCacheTTLSeconds
	}
	return DefaultBodyCacheTTLSec
}

func (s *StoreAndSync) UpdateLocalReadState(ctx context.Context, cfg PluginConfig, mailboxID int64, accountID string, ids []string, read bool) {
	idSet := toStringSet(ids)
	if len(idSet) == 0 {
		return
	}
	s.mutateAccountIndexes(ctx, mailboxID, accountID, func(msgs []MessageSummary) []MessageSummary {
		for i := range msgs {
			if _, ok := idSet[msgs[i].ProviderNativeID]; ok {
				msgs[i].Read = read
			}
		}
		return msgs
	})
	for id := range idSet {
		if detail, ok := s.GetCachedBody(ctx, mailboxID, accountID, id); ok {
			detail.Read = read
			if raw, err := json.Marshal(detail); err == nil {
				_ = s.platform.KVPut(ctx, bodyKVKey(mailboxID, accountID, id), raw, effectiveBodyTTL(cfg))
			}
		}
	}
	s.InvalidateAccountFolderCaches(ctx, mailboxID, accountID, true)
}

func (s *StoreAndSync) UpdateLocalStarredState(ctx context.Context, cfg PluginConfig, mailboxID int64, accountID string, ids []string, starred bool) {
	idSet := toStringSet(ids)
	if len(idSet) == 0 {
		return
	}
	s.mutateAccountIndexes(ctx, mailboxID, accountID, func(msgs []MessageSummary) []MessageSummary {
		for i := range msgs {
			if _, ok := idSet[msgs[i].ProviderNativeID]; ok {
				msgs[i].Starred = starred
			}
		}
		return msgs
	})
	for id := range idSet {
		if detail, ok := s.GetCachedBody(ctx, mailboxID, accountID, id); ok {
			detail.Starred = starred
			if raw, err := json.Marshal(detail); err == nil {
				_ = s.platform.KVPut(ctx, bodyKVKey(mailboxID, accountID, id), raw, effectiveBodyTTL(cfg))
			}
		}
	}
	s.InvalidateAccountFolderCaches(ctx, mailboxID, accountID, false)
}

func (s *StoreAndSync) DeleteLocalIndexedMessages(ctx context.Context, mailboxID int64, accountID string, ids []string) {
	idSet := toStringSet(ids)
	if len(idSet) == 0 {
		return
	}
	s.mutateAccountIndexes(ctx, mailboxID, accountID, func(msgs []MessageSummary) []MessageSummary {
		out := msgs[:0]
		for _, m := range msgs {
			if _, del := idSet[m.ProviderNativeID]; !del {
				out = append(out, m)
			}
		}
		return out
	})
	for id := range idSet {
		_ = s.platform.KVDelete(ctx, bodyKVKey(mailboxID, accountID, id))
		_ = s.platform.KVDelete(ctx, rawBodyKVKey(mailboxID, accountID, id))
	}
	s.InvalidateAccountFolderCaches(ctx, mailboxID, accountID, true)
}

func (s *StoreAndSync) mutateAccountIndexes(ctx context.Context, mailboxID int64, accountID string, fn func([]MessageSummary) []MessageSummary) {
	keys, err := s.platform.KVList(ctx, fmt.Sprintf("%s%d:%s:", kvIndexPrefix, mailboxID, accountID), 100)
	if err != nil {
		return
	}
	for _, k := range keys {
		raw, ok, err := s.platform.KVGet(ctx, k)
		if err != nil || !ok || len(raw) == 0 {
			continue
		}
		var msgs []MessageSummary
		if err := json.Unmarshal(raw, &msgs); err != nil {
			continue
		}
		updated := fn(msgs)
		if encoded, err := json.Marshal(updated); err == nil {
			_ = s.platform.KVPut(ctx, k, encoded, 0)
		}
	}
}

func toStringSet(items []string) map[string]struct{} {
	out := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item != "" {
			out[item] = struct{}{}
		}
	}
	return out
}

func (s *StoreAndSync) SyncAccount(ctx context.Context, cfg PluginConfig, acct *LinkedAccount) (int, error) {
	if !acct.Enabled {
		return 0, nil
	}
	// Revoked source.mail access must immediately stop every sync path
	// (manual, tick, OAuth callback) before any provider data is read
	// (X-bf8ff3b10c).
	if !s.mailboxSourceEnabled(ctx, acct.MailboxID) {
		return 0, fmt.Errorf("source mail access revoked")
	}
	if err := s.ensureFreshToken(ctx, cfg, acct); err != nil {
		s.recordSyncFailure(ctx, acct, err)
		return 0, err
	}

	folders := collectSyncFolders(acct.SyncFolders)
	maxIndexed := cfg.EffectiveMaxIndexedMessagesPerFolder()
	windowDays := cfg.EffectiveSyncWindowDays(acct)
	sinceUnix := s.platform.NowUnix() - int64(windowDays)*86400
	if sinceUnix < 0 {
		sinceUnix = 0
	}
	totalSynced := 0
	anyFullResync := false
	keepIDs := make(map[string]struct{})

	for _, folder := range folders {
		var cur SyncCursorState
		if rawCur, ok, err := s.platform.KVGet(ctx, cursorKVKey(acct.MailboxID, acct.ID, folder)); err == nil && ok {
			_ = json.Unmarshal(rawCur, &cur)
		}

		var (
			newMsgs    []MessageSummary
			deletedID  []string
			nextCur    SyncCursorState
			fullResync bool
			syncErr    error
		)
		switch acct.Provider {
		case ProviderGmail:
			gc := NewGmailClient(s.platform, "", acct.AccessToken)
			var nextHist string
			newMsgs, deletedID, nextHist, fullResync, syncErr = gc.SyncDelta(ctx, folder, cur.Cursor, 50, sinceUnix)
			nextCur = SyncCursorState{Folder: folder, Cursor: nextHist, UpdatedUnix: s.platform.NowUnix()}
		case ProviderMSGraph:
			mc := NewMSGraphClient(s.platform, "", acct.AccessToken)
			msFolder := folder
			if strings.EqualFold(folder, "INBOX") {
				msFolder = "Inbox"
			}
			var nextLink string
			newMsgs, deletedID, nextLink, syncErr = mc.SyncDelta(ctx, msFolder, cur.Cursor, 50, sinceUnix)
			nextCur = SyncCursorState{Folder: folder, Cursor: nextLink, UpdatedUnix: s.platform.NowUnix()}
		case ProviderGenericIMAPSMTP:
			ic := NewIMAPSMTPClient(s.platform, *acct)
			var imapFullResync bool
			newMsgs, nextCur, imapFullResync, syncErr = ic.SyncDelta(ctx, folder, cur, 50, sinceUnix)
			fullResync = imapFullResync
		default:
			return 0, fmt.Errorf("unsupported provider %q", acct.Provider)
		}

		if syncErr != nil {
			s.recordSyncFailure(ctx, acct, syncErr)
			return totalSynced, syncErr
		}

		// Merge into indexed summaries in KV (replace on full resync).
		var existing []MessageSummary
		if !fullResync {
			existing = s.loadIndexedMessages(ctx, acct.MailboxID, acct.ID, folder)
		}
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
		// Provider-reported deletions must also drop cached bodies and raw
		// RFC822 entries, not just index summaries (X-17fe585f0b).
		for _, delID := range deletedID {
			_ = s.platform.KVDelete(ctx, bodyKVKey(acct.MailboxID, acct.ID, delID))
			_ = s.platform.KVDelete(ctx, rawBodyKVKey(acct.MailboxID, acct.ID, delID))
		}

		merged := make([]MessageSummary, 0, len(byID))
		for _, m := range byID {
			merged = append(merged, m)
		}
		sort.Slice(merged, func(i, j int) bool {
			a, b := msgSortUnix(merged[i]), msgSortUnix(merged[j])
			if a != b {
				return a > b
			}
			return merged[i].ProviderNativeID < merged[j].ProviderNativeID
		})
		if len(merged) > maxIndexed {
			merged = merged[:maxIndexed]
		}

		rawIdx, _ := json.Marshal(merged)
		_ = s.platform.KVPut(ctx, indexKVKey(acct.MailboxID, acct.ID, folder), rawIdx, 0)
		rawCur, _ := json.Marshal(nextCur)
		_ = s.platform.KVPut(ctx, cursorKVKey(acct.MailboxID, acct.ID, folder), rawCur, 0)
		for _, m := range merged {
			keepIDs[m.ProviderNativeID] = struct{}{}
		}
		if fullResync {
			anyFullResync = true
		}
		totalSynced += len(newMsgs)
	}
	// After all synced folders succeed, if at least one folder performed a full
	// resync (UIDVALIDITY rotation, expired cursor, or empty cursor), purge
	// cached bodies whose native IDs are absent from the union of all synced
	// folders so old-generation content cannot linger without wiping other
	// folders' cached bodies (X-d2ff665cd6).
	if anyFullResync {
		s.purgeStaleFolderCaches(ctx, acct.MailboxID, acct.ID, keepIDs)
	}

	acct.LastSyncUnix = s.platform.NowUnix()
	acct.LastError = ""
	acct.AuthStatus = AuthStatusOK
	acct.ConsecutiveFailures = 0
	acct.NextRetryUnix = 0
	// Sync write-back must not resurrect a deleted account (F-fd8aa0ec3c).
	_ = s.saveAccountWriteBack(ctx, acct)
	s.InvalidateAccountFolderCaches(ctx, acct.MailboxID, acct.ID, true)
	return totalSynced, nil
}

// purgeStaleFolderCaches deletes cached body/raw-body entries for native ids
// not present in keepSet (the union of all synced folder indexes), so provider
// deletions and full resyncs cannot leave orphaned message content behind
// without wiping other folders' caches (X-17fe585f0b / X-d2ff665cd6).
// Stops as soon as a pass deletes zero keys (or hits a bounded pass cap) so
// KVList without a pagination cursor can never spin on kept keys.
func (s *StoreAndSync) purgeStaleFolderCaches(ctx context.Context, mailboxID int64, accountID string, keepSet map[string]struct{}) {
	const (
		listLimit = 1000
		maxPasses = 50
	)
	keepKeys := make(map[string]struct{}, len(keepSet)*2)
	for nativeID := range keepSet {
		keepKeys[bodyKVKey(mailboxID, accountID, nativeID)] = struct{}{}
		keepKeys[rawBodyKVKey(mailboxID, accountID, nativeID)] = struct{}{}
	}
	for _, prefix := range []string{kvBodyPrefix, kvRawBodyPrefix} {
		accountPrefix := fmt.Sprintf("%s%d:%s:", prefix, mailboxID, accountID)
		for pass := 0; pass < maxPasses; pass++ {
			keys, err := s.platform.KVList(ctx, accountPrefix, listLimit)
			if err != nil || len(keys) == 0 {
				break
			}
			deletedCount := 0
			for _, k := range keys {
				if _, ok := keepKeys[k]; !ok {
					if delErr := s.platform.KVDelete(ctx, k); delErr == nil {
						deletedCount++
					}
				}
			}
			if deletedCount == 0 || len(keys) < listLimit {
				break
			}
		}
	}
}

func collectSyncFolders(extra []string) []string {
	seen := map[string]struct{}{"INBOX": {}}
	out := []string{"INBOX"}
	for _, f := range extra {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if _, ok := seen[f]; ok {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	return out
}

func (s *StoreAndSync) recordSyncFailure(ctx context.Context, acct *LinkedAccount, err error) {
	acct.LastError = safeErr(err)
	acct.ConsecutiveFailures++
	if isAuthError(err) {
		acct.AuthStatus = AuthStatusReauthRequired
		acct.NextRetryUnix = 0
	} else {
		acct.AuthStatus = AuthStatusError
		shift := acct.ConsecutiveFailures - 1
		if shift < 0 {
			shift = 0
		} else if shift > 10 {
			shift = 10
		}
		backoff := int64(300) << shift
		if backoff > 6*3600 {
			backoff = 6 * 3600
		}
		acct.NextRetryUnix = s.platform.NowUnix() + backoff
	}
	// Failure-state write-back must not resurrect a deleted account
	// (F-fd8aa0ec3c).
	_ = s.saveAccountWriteBack(ctx, acct)
}

func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"status 401",
		"status 403",
		"401 unauthorized",
		"403 forbidden",
		"invalid_grant",
		"invalid_token",
		"oauth token exchange failed (400)",
		"oauth token exchange failed (401)",
		"token has been expired or revoked",
		"authenticationfailed",
		"login failed",
		"invalid credentials",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (s *StoreAndSync) AccountUnreadCount(ctx context.Context, mailboxID int64, accountID string) int {
	if cachedFolders, ok := s.GetCachedFolders(ctx, mailboxID, accountID); ok {
		for _, f := range cachedFolders {
			if (f.SpecialUse == `\Inbox` || strings.EqualFold(f.ID, "INBOX")) && f.UnreadCount > 0 {
				return f.UnreadCount
			}
		}
	}
	cached := s.loadIndexedMessages(ctx, mailboxID, accountID, "INBOX")
	unread := 0
	for _, m := range cached {
		if !m.Read {
			unread++
		}
	}
	return unread
}

func (s *StoreAndSync) loadIndexedMessages(ctx context.Context, mailboxID int64, accountID, folder string) []MessageSummary {
	raw, ok, err := s.platform.KVGet(ctx, indexKVKey(mailboxID, accountID, folder))
	if err != nil || !ok || len(raw) == 0 {
		return nil
	}
	var out []MessageSummary
	_ = json.Unmarshal(raw, &out)
	for i := range out {
		normalizeMessageSummary(&out[i])
	}
	return out
}

func normalizeMessageSummary(m *MessageSummary) {
	if m == nil {
		return
	}
	if m.Snippet != "" {
		m.Snippet = html.UnescapeString(m.Snippet)
	}
	if strings.Contains(m.Subject, "=?") || !utf8.ValidString(m.Subject) {
		m.Subject = decodeMIMEWord(m.Subject)
	}
	normalizeAddressSlice(m.From)
	normalizeAddressSlice(m.To)
}

// tickIntervalSec mirrors manifest ticks[].interval ("5m"); tickJitterSec keeps
// an account due when its previous sync landed slightly inside the window.
const (
	tickIntervalSec       = int64(300)
	tickJitterSec         = int64(60)
	sourceDeniedBackoff   = int64(6 * 3600)
)

func (s *StoreAndSync) mailboxSourceAccess(ctx context.Context, mailboxID int64) (allowed bool, denied bool) {
	if mailboxID <= 0 {
		return false, true
	}
	resp, err := s.platform.HostAPICall(ctx, plugingo.HostAPICallRequest{Method: "GET", Path: fmt.Sprintf("/api/plugin/v1/mailboxes/%d/source-mail-access", mailboxID)})
	if err != nil {
		return false, false
	}
	if resp.Status == 204 {
		return true, false
	}
	if resp.Status == 403 || resp.Status == 404 {
		return false, true
	}
	return false, false
}

func (s *StoreAndSync) mailboxSourceEnabled(ctx context.Context, mailboxID int64) bool {
	allowed, _ := s.mailboxSourceAccess(ctx, mailboxID)
	return allowed
}

func (s *StoreAndSync) RunTickSync(ctx context.Context, cfg PluginConfig) (synced, failed, skipped int) {
	accts, err := s.ListAccounts(ctx, 0)
	if err != nil {
		return 0, 1, 0
	}
	sort.SliceStable(accts, func(i, j int) bool {
		return accts[i].LastSyncUnix < accts[j].LastSyncUnix
	})
	const (
		maxTickSyncBatch  = 10
		tickSoftBudgetSec = 20
	)
	now := s.platform.NowUnix()
	deadline := now + tickSoftBudgetSec
	processed := 0
	type accessResult struct {
		allowed bool
		denied  bool
	}
	accessCache := make(map[int64]accessResult)
	// sync_interval_seconds is the minimum gap between automatic syncs of one
	// account. The scheduler itself ticks every tickIntervalSec, so smaller
	// values are no-ops; 0 (manual "sync now") disables throttling.
	minGap := int64(cfg.SyncIntervalSeconds)
	if minGap <= tickIntervalSec {
		minGap = 0
	} else {
		minGap -= tickJitterSec
	}
	for i := range accts {
		if !accts[i].Enabled {
			skipped++
			continue
		}
		if minGap > 0 && accts[i].LastSyncUnix > 0 && now-accts[i].LastSyncUnix < minGap {
			skipped++
			continue
		}
		if accts[i].AuthStatus == AuthStatusReauthRequired {
			skipped++
			continue
		}
		if accts[i].NextRetryUnix > 0 && now < accts[i].NextRetryUnix {
			skipped++
			continue
		}
		if processed >= maxTickSyncBatch || s.platform.NowUnix() >= deadline {
			skipped++
			continue
		}
		access, cached := accessCache[accts[i].MailboxID]
		if !cached {
			allowed, denied := s.mailboxSourceAccess(ctx, accts[i].MailboxID)
			access = accessResult{allowed: allowed, denied: denied}
			accessCache[accts[i].MailboxID] = access
		}
		if !access.allowed {
			if access.denied {
				accts[i].NextRetryUnix = now + sourceDeniedBackoff
				_ = s.saveAccountWriteBack(ctx, &accts[i])
			}
			skipped++
			continue
		}
		processed++
		if _, err := s.SyncAccount(ctx, cfg, &accts[i]); err != nil {
			failed++
			continue
		}
		synced++
	}
	return synced, failed, skipped
}

func (s *StoreAndSync) UnifiedInbox(ctx context.Context, mailboxID int64, opts UnifiedInboxQuery) (*UnifiedInboxResult, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultUnifiedInboxLimit
	}
	if limit > MaxUnifiedInboxLimit {
		limit = MaxUnifiedInboxLimit
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}
	folder := opts.Folder
	if folder == "" {
		folder = "INBOX"
	}
	q := strings.ToLower(strings.TrimSpace(opts.Query))

	accts, err := s.ListAccounts(ctx, mailboxID)
	if err != nil {
		return nil, err
	}
	var all []UnifiedMessage
	for _, acct := range accts {
		if !acct.Enabled {
			continue
		}
		if opts.AccountID != "" && acct.ID != opts.AccountID {
			continue
		}
		msgs := s.loadIndexedMessages(ctx, acct.MailboxID, acct.ID, folder)
		for _, m := range msgs {
			if opts.UnreadOnly && m.Read {
				continue
			}
			if opts.StarredOnly && !m.Starred {
				continue
			}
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
		if all[i].SortUnix != all[j].SortUnix {
			return all[i].SortUnix > all[j].SortUnix
		}
		if all[i].AccountID != all[j].AccountID {
			return all[i].AccountID < all[j].AccountID
		}
		return all[i].ProviderNativeID < all[j].ProviderNativeID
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
