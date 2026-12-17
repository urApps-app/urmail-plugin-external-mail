package extapp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

const (
	kvHeadPrefix        = "ix2:"
	kvBlockPrefix       = "ixblock:"
	kvPurgePrefix       = "purge:"
	kvDeniedPrefix      = "access:"
	kvMaintenancePrefix = "maintenance:"
	blockBytes          = 192 << 10
)

type pageStore interface {
	KVPage(context.Context, string, string, int) ([]string, string, error)
}
type conditionalStore interface {
	KVPublish(context.Context, string, []byte, string, string, int64) error
}

// The WASM adapter negotiates paging with the host; it never infers EOF
// from the number of keys in a page. In-process stores expose a full list.
func (s *StoreAndSync) keys(ctx context.Context, prefix string) ([]string, error) {
	pager, paged := s.platform.(pageStore)
	if !paged {
		return s.platform.KVList(ctx, prefix, 0)
	}
	var keys []string
	for cursor := ""; ; {
		page, next, err := pager.KVPage(ctx, prefix, cursor, 250)
		if err != nil {
			return nil, err
		}
		for _, key := range page {
			if !strings.HasPrefix(key, prefix) || (len(keys) > 0 && keys[len(keys)-1] >= key) {
				return nil, errors.New("invalid KV page order")
			}
			keys = append(keys, key)
		}
		if next == "" {
			return keys, nil
		}
		if next == cursor || len(page) == 0 {
			return nil, errors.New("invalid KV continuation")
		}
		cursor = next
	}
}
func (s *StoreAndSync) publish(ctx context.Context, key string, value []byte, digest, guard string, ttl int64) error {
	if cas, ok := s.platform.(conditionalStore); ok {
		return cas.KVPublish(ctx, key, value, digest, guard, ttl)
	}
	old, found, err := s.platform.KVGet(ctx, key)
	if err != nil {
		return err
	}
	if plugingo.KVDigest(old, found) != digest {
		return errors.New("KV_CONFLICT")
	}
	if guard != "" {
		if err = s.ensureLive(ctx, guard); err != nil {
			return err
		}
	}
	return s.platform.KVPut(ctx, key, value, ttl)
}
func purgeKey(mb int64, id string) string { return fmt.Sprintf("%s%d:%s", kvPurgePrefix, mb, id) }
func (s *StoreAndSync) ensureLive(ctx context.Context, guard string) error {
	_, blocked, err := s.platform.KVGet(ctx, guard)
	if err != nil {
		return err
	}
	if blocked {
		return errors.New("account removed")
	}
	return nil
}

type indexHead struct {
	Generation string          `json:"generation"`
	Cursor     SyncCursorState `json:"cursor"`
	Blocks     []string        `json:"blocks"`
	Window     int             `json:"window"`
	Cap        int             `json:"cap"`
}
type folderIndex struct {
	head                              indexHead
	key, blockPrefix, guard, expected string
	messages                          []MessageSummary
}

func (s *StoreAndSync) readIndex(ctx context.Context, mb int64, id, folder string) (folderIndex, error) {
	var idx folderIndex
	idx.key = fmt.Sprintf("%s%d:%s:%s", kvHeadPrefix, mb, id, folder)
	idx.head.Cursor.Folder = folder
	idx.guard = purgeKey(mb, id)
	idx.blockPrefix = fmt.Sprintf("%s%d:%s:", kvBlockPrefix, mb, id)
	raw, ok, err := s.platform.KVGet(ctx, idx.key)
	if err != nil {
		return idx, err
	}
	idx.expected = plugingo.KVDigest(raw, ok)
	if ok {
		return s.decodeHead(ctx, idx, raw)
	} else {
		// Legacy snapshots stay untouched for rollback. A cursor on its own never
		// proves that all earlier pages survived the old single-value quota.
		data, found, err := s.platform.KVGet(ctx, indexKVKey(mb, id, folder))
		if err != nil {
			return idx, err
		}
		if found && (json.Unmarshal(data, &idx.messages) != nil || idx.messages == nil) {
			return idx, errors.New("invalid legacy index")
		}
		cur, found, err := s.platform.KVGet(ctx, cursorKVKey(mb, id, folder))
		if err != nil {
			return idx, err
		}
		if found && (json.Unmarshal(cur, &idx.head.Cursor) != nil || string(cur) == "null") {
			return idx, errors.New("invalid legacy cursor")
		}
		idx.head.Cursor.Folder = folder
	}
	for i := range idx.messages {
		normalizeMessageSummary(&idx.messages[i])
	}
	return idx, nil
}

func (idx folderIndex) blockKey(generation string, n int) string {
	return idx.blockPrefix + generation + ":" + strconv.Itoa(n)
}

func (s *StoreAndSync) writeIndex(ctx context.Context, idx folderIndex, msgs []MessageSummary, cur SyncCursorState, window, capacity int) error {
	if msgs == nil {
		msgs = []MessageSummary{}
	}
	data, err := json.Marshal(msgs)
	if err != nil {
		return err
	}
	next := indexHead{Generation: hex.EncodeToString(s.platform.RandomBytes(16)), Cursor: cur, Window: window, Cap: capacity}
	if len(next.Generation) != 32 {
		return errors.New("index generation unavailable")
	}
	var ttl int64
	if strings.HasPrefix(idx.key, kvRebuildPrefix) {
		ttl = 86400 * 7
	}
	cleanup := func(head indexHead) {
		for i := range head.Blocks {
			_ = s.platform.KVDelete(ctx, idx.blockKey(head.Generation, i))
		}
	}
	for len(data) > 0 {
		n := min(len(data), blockBytes)
		block := data[:n]
		data = data[n:]
		key := idx.blockKey(next.Generation, len(next.Blocks))
		digest := plugingo.KVDigest(block, true)
		if err := s.publish(ctx, key, block, "absent", idx.guard, ttl); err != nil {
			cleanup(next)
			return fmt.Errorf("index block write failed (check KV quota): %w", err)
		}
		next.Blocks = append(next.Blocks, digest)
		check, found, e := s.platform.KVGet(ctx, key)
		if e != nil || !found || plugingo.KVDigest(check, found) != digest {
			cleanup(next)
			return errors.New("index block verification failed")
		}
	}
	head, err := json.Marshal(next)
	if err != nil {
		cleanup(next)
		return err
	}
	if err = s.publish(ctx, idx.key, head, idx.expected, idx.guard, ttl); err != nil {
		// A missing response may follow a successful commit. Never discard
		// referenced blocks merely because the acknowledgement was lost.
		raw, found, e := s.platform.KVGet(ctx, idx.key)
		if e == nil && (!found || string(raw) != string(head)) {
			cleanup(next)
		}
		return fmt.Errorf("index publication failed: %w", err)
	}
	cleanup(idx.head)
	return nil
}

func (s *StoreAndSync) indexKeys(ctx context.Context, suffix string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, prefix := range []string{kvHeadPrefix, kvIndexPrefix} {
		keys, err := s.keys(ctx, prefix+suffix)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			rest := strings.TrimPrefix(key, prefix)
			if !seen[rest] {
				out = append(out, rest)
				seen[rest] = true
			}
		}
	}
	return out, nil
}
func (s *StoreAndSync) readIndexKey(ctx context.Context, key string) (folderIndex, error) {
	fields := strings.SplitN(key, ":", 3)
	if len(fields) != 3 {
		return folderIndex{}, errors.New("invalid index key")
	}
	mb, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || mb <= 0 || strconv.FormatInt(mb, 10) != fields[0] || !validAccountID(fields[1]) || fields[2] == "" {
		return folderIndex{}, errors.New("invalid index key")
	}
	return s.readIndex(ctx, mb, fields[1], fields[2])
}

func (s *StoreAndSync) decodeHead(ctx context.Context, idx folderIndex, raw []byte) (folderIndex, error) {
	folder := idx.head.Cursor.Folder
	if json.Unmarshal(raw, &idx.head) != nil || idx.head.Cursor.Folder != folder || len(idx.head.Generation) != 32 {
		return idx, errors.New("invalid index manifest")
	}
	var data []byte
	for n, check := range idx.head.Blocks {
		part, ok, err := s.platform.KVGet(ctx, idx.blockKey(idx.head.Generation, n))
		if err != nil {
			return idx, err
		}
		if !ok || plugingo.KVDigest(part, true) != check {
			return idx, errors.New("missing or damaged index block")
		}
		data = append(data, part...)
	}
	if json.Unmarshal(data, &idx.messages) != nil || idx.messages == nil {
		return idx, errors.New("invalid index data")
	}

	for i := range idx.messages {
		normalizeMessageSummary(&idx.messages[i])
	}
	return idx, nil
}
