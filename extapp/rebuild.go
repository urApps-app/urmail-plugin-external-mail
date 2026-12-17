package extapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
	"net/http"
	"sort"
	"strings"
)

const kvRebuildPrefix = "ixwork:"

var errRebuildPending = errors.New("index rebuild in progress")
var errHistoryRestart = errors.New("Gmail history requires a new baseline")

// A restart never consumes an unfinished list as a committed provider cursor.
type rebuildProgress struct {
	Base    string
	Next    string
	History string
	Since   int64
	Full    bool
}

func mergeSummaries(previous, upserts []MessageSummary, removed []string, capacity int) []MessageSummary {
	byID := make(map[string]MessageSummary, len(previous)+len(upserts))
	for _, m := range previous {
		byID[m.ProviderNativeID] = m
	}
	for _, id := range removed {
		delete(byID, id)
	}
	for _, m := range upserts {
		byID[m.ProviderNativeID] = m
	}
	out := make([]MessageSummary, 0, len(byID))
	for _, m := range byID {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := msgSortUnix(out[i]), msgSortUnix(out[j])
		if a != b {
			return a > b
		}
		return out[i].ProviderNativeID < out[j].ProviderNativeID
	})
	return out[:min(len(out), capacity)]
}

func (s *StoreAndSync) workIndex(ctx context.Context, idx folderIndex) (folderIndex, error) {
	idx.key = kvRebuildPrefix + strings.TrimPrefix(idx.key, kvHeadPrefix)
	idx.messages = nil
	idx.head = indexHead{Cursor: SyncCursorState{Folder: idx.head.Cursor.Folder}}
	raw, found, err := s.platform.KVGet(ctx, idx.key)
	if err != nil {
		return idx, err
	}
	idx.expected = plugingo.KVDigest(raw, found)
	if !found || string(raw) == "done" {
		return idx, nil
	}
	return s.decodeHead(ctx, idx, raw)
}

func (s *StoreAndSync) readChanges(ctx context.Context, acct *LinkedAccount, idx folderIndex, capacity, window int, since int64) ([]MessageSummary, []string, SyncCursorState, bool, error) {
	cur := idx.head.Cursor
	folder := cur.Folder
	rebuild := idx.head.Generation == "" || idx.head.Window != window || idx.head.Cap < capacity
	if rebuild {
		cur = SyncCursorState{Folder: folder}
	}
	work, err := s.workIndex(ctx, idx)
	if err != nil {
		return nil, nil, cur, false, err
	}
	var progress rebuildProgress
	var list []MessageSummary
	if work.head.Generation != "" && work.head.Window == window && work.head.Cap == capacity && json.Unmarshal([]byte(work.head.Cursor.Cursor), &progress) == nil && progress.Base == idx.expected {
		list = work.messages
		cur = work.head.Cursor
		cur.Cursor = ""
		since = progress.Since
	} else {
		progress = rebuildProgress{Base: idx.expected, Since: since, Full: rebuild}
	}
	gc := NewGmailClient(s.platform, "", acct.AccessToken)
	ic := NewIMAPSMTPClient(s.platform, *acct)
	mc := NewMSGraphClient(s.platform, "", acct.AccessToken)
	if progress.Next == "" {
		switch acct.Provider {
		case ProviderGenericIMAPSMTP:
			msgs, next, full, e := ic.SyncDelta(ctx, folder, cur, 50, since)
			if e != nil || len(msgs) < 50 || capacity <= 50 {
				return msgs, nil, next, full, e
			}
			if !full && cur.LastUID > 0 {
				for _, msg := range msgs {
					_, uid, e := parseIMAPNativeID(msg.ProviderNativeID)
					if e == nil && uid <= cur.LastUID {
						return msgs, nil, next, false, nil
					}
				}
			}
			// The recent tail can hide a gap after a long outage. Read a stable
			// date/UID window, including the old generation's deletion boundary.
			progress.Full = true
			cur = SyncCursorState{Folder: folder, UIDValidity: next.UIDValidity}
		case ProviderGmail:
			if cur.Cursor != "" {
				msgs, deleted, next, full, e := gc.SyncDelta(ctx, folder, cur.Cursor, 50, since)
				if e != nil && !errors.Is(e, errHistoryRestart) {
					return nil, nil, cur, false, e
				}
				if e == nil && !full && next != "" {
					cur.Cursor = next
					cur.UpdatedUnix = s.platform.NowUnix()
					return msgs, deleted, cur, false, nil
				}
			}
			var profile struct {
				History string `json:"historyId"`
			}
			if e := gc.doJSON(ctx, http.MethodGet, "/users/me/profile", nil, &profile); e != nil {
				return nil, nil, cur, false, e
			}
			if profile.History == "" {
				return nil, nil, cur, false, errors.New("missing Gmail history baseline")
			}
			progress.History = profile.History
			progress.Full = true
		case ProviderMSGraph:
			progress.Next = cur.Cursor
			if !rebuild {
				list = idx.messages
			}
		default:
			return nil, nil, cur, false, fmt.Errorf("unsupported provider %q", acct.Provider)
		}
	}
	for page := 0; page < 4; page++ {
		var messages []MessageSummary
		var next string
		var removed []string
		var final bool
		switch acct.Provider {
		case ProviderGenericIMAPSMTP:
			messages, next, _, err = ic.ListMessages(ctx, folder, progress.Next, 50, 0)
			if err == nil {
				if len(messages) == 50 && next == "" {
					return nil, nil, cur, false, errors.New("incomplete IMAP continuation")
				}
				for _, m := range messages {
					generation, uid, e := parseIMAPNativeID(m.ProviderNativeID)
					if e != nil || (generation.validity != 0 && cur.UIDValidity != generation.validity) {
						return nil, nil, cur, false, errors.New("IMAP generation changed")
					}
					cur.LastUID = max(cur.LastUID, uid)
				}
				kept := messages[:0]
				for _, m := range messages {
					ts := msgSortUnix(m)
					if m.InternalDate != nil {
						ts = m.InternalDate.Unix()
					}
					if ts > 0 && ts < since {
						next = ""
						continue
					}
					kept = append(kept, m)
				}
				messages = kept
			}
		case ProviderGmail:
			query := ""
			if since > 0 {
				query = fmt.Sprintf("after:%d", since)
			}
			messages, next, err = gc.ListMessages(ctx, folder, query, progress.Next, 50)
		case ProviderMSGraph:
			msFolder := folder
			if strings.EqualFold(folder, "INBOX") {
				msFolder = "Inbox"
			}
			messages, removed, next, final, err = mc.deltaPage(ctx, msFolder, progress.Next, 50, since)
		}
		if err != nil {
			return nil, nil, cur, false, err
		}
		list = mergeSummaries(list, messages, removed, capacity)
		if acct.Provider == ProviderMSGraph {
			if final {
				cur.Cursor = next
				next = ""
			}
		} else if len(list) >= capacity {
			next = ""
		}
		if next == "" {
			if acct.Provider == ProviderGmail {
				changed, deleted, history, full, e := gc.SyncDelta(ctx, folder, progress.History, 50, since)
				if e != nil {
					return nil, nil, cur, false, e
				}
				if full || history == "" {
					return nil, nil, cur, false, errHistoryRestart
				}
				list = mergeSummaries(list, changed, deleted, capacity)
				cur.Cursor = history
			}
			cur.UpdatedUnix = s.platform.NowUnix()
			// A completed checkpoint no longer owns the working blocks. The live
			// index remains unchanged if the subsequent publication fails.
			if work.head.Generation != "" && s.publish(ctx, work.key, []byte("done"), work.expected, work.guard, 1) == nil {
				for i := range work.head.Blocks {
					_ = s.platform.KVDelete(ctx, work.blockKey(work.head.Generation, i))
				}
			}
			// Graph's accumulated list already includes all surviving prior records.
			return list, nil, cur, true, nil
		}
		if progress.Next == next {
			return nil, nil, cur, false, errors.New("non-advancing provider cursor")
		}
		progress.Next = next
	}
	raw, err := json.Marshal(progress)
	if err != nil {
		return nil, nil, cur, false, err
	}
	cur.Cursor = string(raw)
	if err = s.writeIndex(ctx, work, list, cur, window, capacity); err != nil {
		return nil, nil, cur, false, err
	}
	return nil, nil, cur, false, errRebuildPending
}
