package handles

import (
	"sync"
	"time"
)

// subtitleQuota keeps every client together within a service's calls per
// minute. It never waits: callers are told when to come back, so a search the
// viewer has given up on costs nothing.
type subtitleQuota struct {
	perMinute int
	// Calls a search leaves free, so a download isn't held up by searches.
	reserved int

	mu    sync.Mutex
	calls []time.Time
}

// A little over a minute, as the service counts calls when they arrive.
const subtitleQuotaWindow = 62 * time.Second

// take claims a call, or returns how long until one is free.
func (q *subtitleQuota) take(now time.Time, search bool) time.Duration {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.calls) > 0 && now.Sub(q.calls[0]) >= subtitleQuotaWindow {
		q.calls = q.calls[1:]
	}
	limit := q.perMinute
	if search {
		limit -= q.reserved
	}
	if len(q.calls) < limit {
		q.calls = append(q.calls, now)
		return 0
	}
	return q.calls[len(q.calls)-limit].Add(subtitleQuotaWindow).Sub(now)
}

// subtitleReplyCache answers repeated calls without using up the quota.
type subtitleReplyCache struct {
	mu      sync.Mutex
	entries map[string]cachedSubtitleReply
}

type cachedSubtitleReply struct {
	body    string
	expires time.Time
}

const (
	subtitleCacheEntries = 100
	subtitleCacheMaxBody = 1 << 20
)

func (r *subtitleReplyCache) get(key string, now time.Time) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[key]
	if !ok || now.After(entry.expires) {
		return "", false
	}
	return entry.body, true
}

func (r *subtitleReplyCache) put(key, body string, now time.Time, ttl time.Duration) {
	if ttl <= 0 || len(body) > subtitleCacheMaxBody {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = map[string]cachedSubtitleReply{}
	}
	if len(r.entries) >= subtitleCacheEntries {
		oldest := ""
		for k, entry := range r.entries {
			if oldest == "" || entry.expires.Before(r.entries[oldest].expires) {
				oldest = k
			}
		}
		delete(r.entries, oldest)
	}
	r.entries[key] = cachedSubtitleReply{body: body, expires: now.Add(ttl)}
}
