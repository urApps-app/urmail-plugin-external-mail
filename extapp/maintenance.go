package extapp

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

func (s *StoreAndSync) drainAccount(ctx context.Context, mb int64, id string) error {
	guard := purgeKey(mb, id)
	for _, key := range []string{secretAccountKVKey(id), accountKVKey(id), foldersListKVKey(mb, id)} {
		if err := s.platform.KVDelete(ctx, key); err != nil {
			return err
		}
	}
	if err := s.removeAccountFromMailboxIndex(ctx, mb, id); err != nil {
		return err
	}
	for _, prefix := range accountCachePrefixes {
		if err := s.deleteKeysByPrefixDrained(ctx, fmt.Sprintf("%s%d:%s:", prefix, mb, id)); err != nil {
			return err
		}
	}
	// Retain a short fence beyond the longest invocation. No credentials or
	// external addresses are retained in either maintenance state.
	return s.platform.KVPut(ctx, guard, []byte("removed"), 86400)
}

func (s *StoreAndSync) resumeRemovals(ctx context.Context) error {
	keys, err := s.keys(ctx, kvPurgePrefix)
	if err != nil {
		return err
	}
	var first error
	for _, key := range keys {
		raw, ok, err := s.platform.KVGet(ctx, key)
		if err != nil {
			return err
		}
		if !ok || (string(raw) != "removing" && string(raw) != "removed") {
			continue
		}
		owner, id, found := strings.Cut(strings.TrimPrefix(key, kvPurgePrefix), ":")
		mb, err := strconv.ParseInt(owner, 10, 64)
		if !found || err != nil || mb <= 0 || id == "" || strings.Contains(id, ":") {
			continue
		}
		if string(raw) == "removed" {
			// An interrupted legacy secret write can finish after the initial
			// purge. The ownership fence remains valid throughout this pass.
			exists, e := s.accountRecordExists(ctx, id)
			if e != nil {
				return e
			}
			if !exists {
				continue
			}
		}
		if err = s.drainAccount(ctx, mb, id); err != nil && first == nil {
			first = err
		}
	}
	return first
}

var accountCachePrefixes = []string{kvFolderCachePrefix, kvIndexPrefix, kvCursorPrefix, kvBodyPrefix, kvRawBodyPrefix, kvHeadPrefix, kvBlockPrefix, kvRebuildPrefix}

func accessKey(mb int64) string { return kvDeniedPrefix + strconv.FormatInt(mb, 10) }

func (s *StoreAndSync) tickAccess(ctx context.Context, mb int64) (bool, error) {
	raw, found, err := s.platform.KVGet(ctx, accessKey(mb))
	if err != nil {
		return false, err
	}
	if found {
		until, e := strconv.ParseInt(string(raw), 10, 64)
		if e == nil && s.platform.NowUnix() < until {
			return false, nil
		}
	}
	allowed, _ := s.mailboxSourceAccess(ctx, mb)
	return allowed, nil
}

// Read a bounded page of owner IDs before opening any credentials. A denied
// owner cannot monopolize the first page across restarts.
func (s *StoreAndSync) tickAccounts(ctx context.Context) ([]LinkedAccount, error) {
	const key = kvMaintenancePrefix + "owners"
	var keys []string
	var next string
	var err error
	if pager, ok := s.platform.(pageStore); ok {
		raw, _, e := s.platform.KVGet(ctx, key)
		if e != nil {
			return nil, e
		}
		keys, next, err = pager.KVPage(ctx, kvMailboxAccountsPrefix, string(raw), 10)
	} else {
		keys, err = s.keys(ctx, kvMailboxAccountsPrefix)
	}
	if err != nil {
		return nil, err
	}
	var accts []LinkedAccount
	for _, key := range keys {
		mb, err := strconv.ParseInt(strings.TrimPrefix(key, kvMailboxAccountsPrefix), 10, 64)
		if err != nil || mb <= 0 {
			continue
		}
		ok, err := s.tickAccess(ctx, mb)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		items, err := s.ListAccounts(ctx, mb)
		if err != nil {
			return nil, err
		}
		accts = append(accts, items...)
	}
	if next == "" {
		err = s.platform.KVDelete(ctx, key)
	} else {
		err = s.platform.KVPut(ctx, key, []byte(next), 0)
	}
	return accts, err
}
