package extapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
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
}

func NewStoreAndSync(platform Platform, oauth *BYOOAuthManager) *StoreAndSync {
	return &StoreAndSync{platform: platform, oauth: oauth}
}

func accountKVKey(id string) string {
	return kvAccountPrefix + id
}

func mailboxAccountsKVKey(mailboxID int64) string {
	return fmt.Sprintf("%s%d", kvMailboxAccountsPrefix, mailboxID)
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

func rawBodyKVKey(id, nativeID string) string {
	sum := sha256.Sum256([]byte(id + "\x00" + nativeID))
	return kvRawBodyPrefix + id + ":" + hex.EncodeToString(sum[:16])
}

func folderCacheKVKey(id, folder string) string {
	return kvFolderCachePrefix + id + ":" + folder
}

func foldersListKVKey(id string) string {
	return kvFoldersListPrefix + id
}

type cachedFolderPage struct {
	Messages   []MessageSummary `json:"messages"`
	NextCursor string           `json:"next_cursor,omitempty"`
	Total      int              `json:"total"`
}

func (s *StoreAndSync) GetCachedFolders(ctx context.Context, accountID string) ([]Folder, bool) {
	raw, ok, err := s.platform.KVGet(ctx, foldersListKVKey(accountID))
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

func (s *StoreAndSync) PutCachedFolders(ctx context.Context, accountID string, folders []Folder) {
	if len(folders) == 0 {
		return
	}
	if raw, err := json.Marshal(folders); err == nil {
		_ = s.platform.KVPut(ctx, foldersListKVKey(accountID), raw, folderCacheTTLSec)
	}
}

func (s *StoreAndSync) GetCachedFolderPage(ctx context.Context, accountID, folder string) ([]MessageSummary, string, int, bool) {
	raw, ok, err := s.platform.KVGet(ctx, folderCacheKVKey(accountID, folder))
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

func (s *StoreAndSync) PutCachedFolderPage(ctx context.Context, accountID, folder string, msgs []MessageSummary, nextCursor string, total int) {
	raw, err := json.Marshal(cachedFolderPage{
		Messages:   msgs,
		NextCursor: nextCursor,
		Total:      total,
	})
	if err != nil {
		return
	}
	_ = s.platform.KVPut(ctx, folderCacheKVKey(accountID, folder), raw, folderCacheTTLSec)
}

func (s *StoreAndSync) InvalidateAccountFolderCaches(ctx context.Context, accountID string, includeFolders bool) {
	if includeFolders {
		_ = s.platform.KVDelete(ctx, foldersListKVKey(accountID))
	}
	keys, err := s.platform.KVList(ctx, kvFolderCachePrefix+accountID+":", 200)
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
	toSave, err := encryptAccountCredentials(ctx, s.platform, *acct)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(&toSave)
	if err != nil {
		return err
	}
	if err := s.platform.KVPut(ctx, accountKVKey(acct.ID), raw, 0); err != nil {
		return err
	}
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

func (s *StoreAndSync) deleteKeysByPrefix(ctx context.Context, prefix string, limit int) {
	keys, err := s.platform.KVList(ctx, prefix, limit)
	if err != nil {
		return
	}
	for _, k := range keys {
		_ = s.platform.KVDelete(ctx, k)
	}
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
	if err := decryptAccountCredentials(ctx, s.platform, &acct); err != nil {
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
	if err := s.platform.KVDelete(ctx, accountKVKey(id)); err != nil {
		return err
	}
	_ = s.removeAccountFromMailboxIndex(ctx, mailboxID, id)
	_ = s.platform.KVDelete(ctx, foldersListKVKey(id))
	s.deleteKeysByPrefix(ctx, kvFolderCachePrefix+id+":", 1000)
	s.deleteKeysByPrefix(ctx, kvIndexPrefix+id+":", 1000)
	s.deleteKeysByPrefix(ctx, kvCursorPrefix+id+":", 1000)
	s.deleteKeysByPrefix(ctx, kvBodyPrefix+id+":", 5000)
	s.deleteKeysByPrefix(ctx, kvRawBodyPrefix+id+":", 5000)
	return nil
}

func (s *StoreAndSync) scanAccountsForMailbox(ctx context.Context, mailboxID int64) ([]LinkedAccount, error) {
	keys, err := s.platform.KVList(ctx, kvAccountPrefix, 5000)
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
		if err := decryptAccountCredentials(ctx, s.platform, &acct); err != nil {
			continue
		}
		if mailboxID == 0 || acct.MailboxID == mailboxID {
			out = append(out, acct)
		}
	}
	return out, nil
}

func (s *StoreAndSync) ListAccounts(ctx context.Context, mailboxID int64) ([]LinkedAccount, error) {
	if mailboxID == 0 {
		return s.scanAccountsForMailbox(ctx, 0)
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
		acct, err := s.GetAccount(ctx, id)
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
	normalizeMessageSummary(&detail.MessageSummary)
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

func (s *StoreAndSync) GetCachedRawBody(ctx context.Context, accountID, nativeID string) ([]byte, bool) {
	raw, ok, err := s.platform.KVGet(ctx, rawBodyKVKey(accountID, nativeID))
	if err != nil || !ok || len(raw) == 0 {
		return nil, false
	}
	return raw, true
}

func (s *StoreAndSync) PutCachedRawBody(ctx context.Context, cfg PluginConfig, accountID, nativeID string, raw []byte) {
	if len(raw) == 0 || len(raw) > MaxAttachmentBytes {
		return
	}
	ttl := cfg.BodyCacheTTLSeconds
	if ttl <= 0 {
		ttl = DefaultBodyCacheTTLSec
	}
	_ = s.platform.KVPut(ctx, rawBodyKVKey(accountID, nativeID), raw, ttl)
}

func (s *StoreAndSync) UpdateLocalReadState(ctx context.Context, accountID string, ids []string, read bool) {
	idSet := toStringSet(ids)
	if len(idSet) == 0 {
		return
	}
	s.mutateAccountIndexes(ctx, accountID, func(msgs []MessageSummary) []MessageSummary {
		for i := range msgs {
			if _, ok := idSet[msgs[i].ProviderNativeID]; ok {
				msgs[i].Read = read
			}
		}
		return msgs
	})
	for id := range idSet {
		if detail, ok := s.GetCachedBody(ctx, accountID, id); ok {
			detail.Read = read
			if raw, err := json.Marshal(detail); err == nil {
				_ = s.platform.KVPut(ctx, bodyKVKey(accountID, id), raw, DefaultBodyCacheTTLSec)
			}
		}
	}
	s.InvalidateAccountFolderCaches(ctx, accountID, true)
}

func (s *StoreAndSync) UpdateLocalStarredState(ctx context.Context, accountID string, ids []string, starred bool) {
	idSet := toStringSet(ids)
	if len(idSet) == 0 {
		return
	}
	s.mutateAccountIndexes(ctx, accountID, func(msgs []MessageSummary) []MessageSummary {
		for i := range msgs {
			if _, ok := idSet[msgs[i].ProviderNativeID]; ok {
				msgs[i].Starred = starred
			}
		}
		return msgs
	})
	for id := range idSet {
		if detail, ok := s.GetCachedBody(ctx, accountID, id); ok {
			detail.Starred = starred
			if raw, err := json.Marshal(detail); err == nil {
				_ = s.platform.KVPut(ctx, bodyKVKey(accountID, id), raw, DefaultBodyCacheTTLSec)
			}
		}
	}
	s.InvalidateAccountFolderCaches(ctx, accountID, false)
}

func (s *StoreAndSync) DeleteLocalIndexedMessages(ctx context.Context, accountID string, ids []string) {
	idSet := toStringSet(ids)
	if len(idSet) == 0 {
		return
	}
	s.mutateAccountIndexes(ctx, accountID, func(msgs []MessageSummary) []MessageSummary {
		out := msgs[:0]
		for _, m := range msgs {
			if _, del := idSet[m.ProviderNativeID]; !del {
				out = append(out, m)
			}
		}
		return out
	})
	for id := range idSet {
		_ = s.platform.KVDelete(ctx, bodyKVKey(accountID, id))
		_ = s.platform.KVDelete(ctx, rawBodyKVKey(accountID, id))
	}
	s.InvalidateAccountFolderCaches(ctx, accountID, true)
}

func (s *StoreAndSync) mutateAccountIndexes(ctx context.Context, accountID string, fn func([]MessageSummary) []MessageSummary) {
	keys, err := s.platform.KVList(ctx, kvIndexPrefix+accountID+":", 100)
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
	if err := s.ensureFreshToken(ctx, cfg, acct); err != nil {
		s.recordSyncFailure(ctx, acct, err)
		return 0, err
	}

	folders := collectSyncFolders(acct.SyncFolders)
	maxIndexed := cfg.EffectiveMaxIndexedMessagesPerFolder()
	totalSynced := 0

	for _, folder := range folders {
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
			newMsgs, deletedID, nextHist, syncErr = gc.SyncDelta(ctx, folder, cur.Cursor, 50)
			nextCur = SyncCursorState{Folder: folder, Cursor: nextHist, UpdatedUnix: s.platform.NowUnix()}
		case ProviderMSGraph:
			mc := NewMSGraphClient(s.platform, "", acct.AccessToken)
			msFolder := folder
			if strings.EqualFold(folder, "INBOX") {
				msFolder = "Inbox"
			}
			var nextLink string
			newMsgs, deletedID, nextLink, syncErr = mc.SyncDelta(ctx, msFolder, cur.Cursor, 50)
			nextCur = SyncCursorState{Folder: folder, Cursor: nextLink, UpdatedUnix: s.platform.NowUnix()}
		case ProviderGenericIMAPSMTP:
			ic := NewIMAPSMTPClient(s.platform, *acct)
			newMsgs, nextCur, syncErr = ic.SyncDelta(ctx, folder, cur, 50)
		default:
			return 0, fmt.Errorf("unsupported provider %q", acct.Provider)
		}

		if syncErr != nil {
			s.recordSyncFailure(ctx, acct, syncErr)
			return totalSynced, syncErr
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
		if len(merged) > maxIndexed {
			merged = merged[:maxIndexed]
		}

		rawIdx, _ := json.Marshal(merged)
		_ = s.platform.KVPut(ctx, indexKVKey(acct.ID, folder), rawIdx, 0)
		rawCur, _ := json.Marshal(nextCur)
		_ = s.platform.KVPut(ctx, cursorKVKey(acct.ID, folder), rawCur, 0)
		totalSynced += len(newMsgs)
	}

	acct.LastSyncUnix = s.platform.NowUnix()
	acct.LastError = ""
	acct.AuthStatus = AuthStatusOK
	acct.ConsecutiveFailures = 0
	acct.NextRetryUnix = 0
	_ = s.SaveAccount(ctx, acct)
	s.InvalidateAccountFolderCaches(ctx, acct.ID, true)
	return totalSynced, nil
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
	acct.LastError = err.Error()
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
	_ = s.SaveAccount(ctx, acct)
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

func (s *StoreAndSync) loadIndexedMessages(ctx context.Context, accountID, folder string) []MessageSummary {
	raw, ok, err := s.platform.KVGet(ctx, indexKVKey(accountID, folder))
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

func (s *StoreAndSync) RunTickSync(ctx context.Context, cfg PluginConfig) (synced, failed, skipped int) {
	accts, err := s.ListAccounts(ctx, 0)
	if err != nil {
		return 0, 1, 0
	}
	now := s.platform.NowUnix()
	for i := range accts {
		if !accts[i].Enabled {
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
		msgs := s.loadIndexedMessages(ctx, acct.ID, folder)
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
