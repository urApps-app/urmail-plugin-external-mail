package extapp

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

const retentionKey = kvMaintenancePrefix + "retention"

var retentionPrefixes = [...]string{kvBodyPrefix, kvRawBodyPrefix, kvHeadPrefix, kvIndexPrefix}

type retentionPass struct {
	TTL        int64  `json:"ttl"`
	Cap        int    `json:"cap"`
	Started    int64  `json:"started"`
	Stage      int    `json:"stage"`
	Cursor     string `json:"cursor,omitempty"`
	After      string `json:"after,omitempty"`
	LeaseUntil int64  `json:"lease_until,omitempty"`
}

// Before 1.3.2 the first component was an account ID. Legacy folder names
// may contain colons. Never infer mailbox ownership from their components.
func unscopedCacheKey(prefix, key string) bool {
	first, suffix, ok := strings.Cut(strings.TrimPrefix(key, prefix), ":")
	if !ok || !legacyAccountIDRE.MatchString(first) {
		return false
	}
	switch prefix {
	case kvBodyPrefix, kvRawBodyPrefix:
		return bodyDigestRE.MatchString(suffix)
	case kvIndexPrefix:
		return suffix != ""
	}
	return false
}

func (p *WASMPlugin) applyRetention(ctx context.Context, tick bool) (err error) {
	pager, paged := p.platform.(pageStore)
	_, conditional := p.platform.(conditionalStore)
	resumable := paged && conditional
	if tick && !resumable {
		return nil
	}
	var pass retentionPass
	var digest string
	if resumable {
		// Observe the checkpoint before fetching settings. An older invocation
		// cannot replace a newer checkpoint with settings it read earlier.
		raw, found, e := p.platform.KVGet(ctx, retentionKey)
		if e != nil {
			return e
		}
		digest = plugingo.KVDigest(raw, found)
		if found && (json.Unmarshal(raw, &pass) != nil || pass.Stage < 0 || pass.Stage > len(retentionPrefixes) || pass.Started <= 0) {
			return errors.New("invalid retention checkpoint")
		}
	}
	cfg, ok := p.readConfig(ctx)
	if !ok {
		return errors.New("retention configuration unavailable")
	}
	now := p.platform.NowUnix()
	if pass.LeaseUntil > now {
		return nil
	}
	ttl, limit := effectiveBodyTTL(cfg), cfg.EffectiveMaxIndexedMessagesPerFolder()
	if pass.TTL != ttl {
		pass = retentionPass{TTL: ttl, Cap: limit, Started: now}
	} else if pass.Cap != limit {
		pass.Cap = limit
		// A cap-only change must not restart body expiration.
		if pass.Stage >= 2 {
			pass.Stage, pass.Cursor, pass.After = 2, "", ""
		}
	}
	if pass.Stage == len(retentionPrefixes) {
		return nil
	}

	save := func() error {
		if !resumable {
			return nil
		}
		data, e := json.Marshal(pass)
		if e != nil {
			return e
		}
		if e = p.sync.publish(ctx, retentionKey, data, digest, "", 0); e != nil {
			return e
		}
		digest = plugingo.KVDigest(data, true)
		return nil
	}
	// The data digest does not cover TTL. Serialize maintenance for longer
	// than the host's invocation limit, including across overlapping reloads.
	if resumable {
		pass.LeaseUntil = now + 65
		if err = save(); err != nil {
			return err
		}
		defer func() {
			pass.LeaseUntil = 0
			err = errors.Join(err, save())
		}()
	}

	budget, deadline := 1, now+1
	if tick {
		budget, deadline = 10, now+3
	}
	for pages := 0; pass.Stage < len(retentionPrefixes); pages++ {
		if resumable && (pages >= 6 || p.platform.NowUnix() > deadline) {
			return nil
		}
		prefix := retentionPrefixes[pass.Stage]
		var keys []string
		var next string
		if resumable {
			keys, next, err = pager.KVPage(ctx, prefix, pass.Cursor, 50)
		} else {
			keys, err = p.sync.keys(ctx, prefix)
		}
		if err != nil || (next != "" && (next == pass.Cursor || len(keys) == 0)) {
			// Restart the current prefix on a rejected opaque cursor. The
			// lexical checkpoint still excludes already committed values.
			pass.Cursor = ""
			if err != nil {
				return err
			}
			return errors.New("invalid KV continuation")
		}
		for i, key := range keys {
			if !strings.HasPrefix(key, prefix) || (resumable && i > 0 && key <= keys[i-1]) {
				pass.Cursor = ""
				return errors.New("invalid KV page order")
			}
		}
		for _, key := range keys {
			if (resumable && key <= pass.After) || unscopedCacheKey(prefix, key) {
				continue
			}
			if resumable && (budget <= 0 || p.platform.NowUnix() > deadline) {
				return nil
			}
			if err = p.applyRetentionKey(ctx, pass, prefix, key); err != nil {
				return err
			}
			pass.After = key
			if err = save(); err != nil {
				return err
			}
			budget--
		}
		pass.Cursor = next
		if next == "" {
			pass.Stage++
			pass.After = ""
		}
		if err = save(); err != nil {
			return err
		}
	}
	return nil
}

func (p *WASMPlugin) applyRetentionKey(ctx context.Context, pass retentionPass, prefix, key string) error {
	suffix := strings.TrimPrefix(key, prefix)
	if prefix == kvBodyPrefix || prefix == kvRawBodyPrefix {
		parts := strings.SplitN(suffix, ":", 3)
		mb, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || mb <= 0 || strconv.FormatInt(mb, 10) != parts[0] || len(parts) != 3 || !validAccountID(parts[1]) || !bodyDigestRE.MatchString(parts[2]) {
			return errors.New("invalid cache key")
		}
		raw, found, err := p.platform.KVGet(ctx, key)
		if err != nil || !found {
			return err
		}
		// A lost acknowledgment can replay a write. Anchor all retries to
		// the same deadline. Zero would turn an expired entry permanent.
		remaining := max(int64(1), pass.TTL-max(int64(0), p.platform.NowUnix()-pass.Started))
		return p.sync.publish(ctx, key, raw, plugingo.KVDigest(raw, true), purgeKey(mb, parts[1]), remaining)
	}

	if prefix == kvIndexPrefix {
		// The current manifest already had its turn. Leave the scoped
		// rollback snapshot alone, including during a resumed pass.
		if _, found, err := p.platform.KVGet(ctx, kvHeadPrefix+suffix); err != nil || found {
			return err
		}
	}
	idx, err := p.sync.readIndexKey(ctx, suffix)
	if err != nil {
		return err
	}
	if len(idx.messages) > pass.Cap {
		return p.sync.writeIndex(ctx, idx, idx.messages[:pass.Cap], idx.head.Cursor, idx.head.Window, pass.Cap)
	}
	return nil
}
