package modelrouter

import (
	"container/list"
	"sync"
	"time"
)

// ttlCache is a bounded LRU whose entries also expire. It is per process:
// replicas each warm their own, which costs at most one extra classifier call
// per replica per conversation turn.
type ttlCache[K comparable, V any] struct {
	mu  sync.Mutex
	ttl time.Duration
	// maxAge, when set, makes the TTL sliding: a hit extends the entry to
	// ttl from now, but never past maxAge after it was stored.
	maxAge   time.Duration
	max      int
	now      func() time.Time
	order    *list.List
	entries  map[K]*list.Element
	group    func(K) string
	groupMax int
	groups   map[string]*list.List
}

type ttlEntry[K comparable, V any] struct {
	key          K
	value        V
	stored       time.Time
	expires      time.Time
	groupElement *list.Element
}

func newTTLCache[K comparable, V any](max int, ttl time.Duration, now func() time.Time) *ttlCache[K, V] {
	if now == nil {
		now = time.Now
	}
	return &ttlCache[K, V]{ttl: ttl, max: max, now: now, order: list.New(), entries: map[K]*list.Element{}}
}

func (c *ttlCache[K, V]) get(key K) (V, bool) {
	var zero V
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return zero, false
	}
	e := el.Value.(*ttlEntry[K, V])
	now := c.now()
	if !now.Before(e.expires) {
		c.remove(el)
		return zero, false
	}
	if c.maxAge > 0 {
		e.expires = now.Add(c.ttl)
		if limit := e.stored.Add(c.maxAge); e.expires.After(limit) {
			e.expires = limit
		}
	}
	c.order.MoveToFront(el)
	c.touchGroup(e)
	return e.value, true
}

func (c *ttlCache[K, V]) put(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		e := el.Value.(*ttlEntry[K, V])
		now := c.now()
		e.value, e.stored, e.expires = value, now, now.Add(c.ttl)
		c.order.MoveToFront(el)
		c.touchGroup(e)
		return
	}
	now := c.now()
	c.entries[key] = c.order.PushFront(&ttlEntry[K, V]{key: key, value: value, stored: now, expires: now.Add(c.ttl)})
	if c.group != nil {
		groupID := c.group(key)
		groupOrder := c.groups[groupID]
		if groupOrder == nil {
			groupOrder = list.New()
			c.groups[groupID] = groupOrder
		}
		entry := c.entries[key].Value.(*ttlEntry[K, V])
		entry.groupElement = groupOrder.PushFront(c.entries[key])
		if groupOrder.Len() > c.groupMax {
			c.remove(groupOrder.Back().Value.(*list.Element))
		}
	}
	for c.order.Len() > c.max {
		c.remove(c.order.Back())
	}
}

// newSlidingTTLCache is a ttlCache whose hits extend an entry's life to ttl
// from the hit, up to maxAge after it was stored.
func newSlidingTTLCache[K comparable, V any](max int, ttl, maxAge time.Duration, now func() time.Time) *ttlCache[K, V] {
	cache := newTTLCache[K, V](max, ttl, now)
	cache.maxAge = maxAge
	return cache
}

func newGroupedTTLCache[K comparable, V any](max, groupMax int, ttl time.Duration, now func() time.Time, group func(K) string) *ttlCache[K, V] {
	if groupMax < 1 {
		groupMax = 1
	}
	cache := newTTLCache[K, V](max, ttl, now)
	cache.group, cache.groupMax, cache.groups = group, groupMax, map[string]*list.List{}
	return cache
}

func (c *ttlCache[K, V]) touchGroup(entry *ttlEntry[K, V]) {
	if c.group != nil {
		c.groups[c.group(entry.key)].MoveToFront(entry.groupElement)
	}
}

func (c *ttlCache[K, V]) remove(element *list.Element) {
	entry := element.Value.(*ttlEntry[K, V])
	c.order.Remove(element)
	delete(c.entries, entry.key)
	if c.group != nil {
		groupID := c.group(entry.key)
		groupOrder := c.groups[groupID]
		groupOrder.Remove(entry.groupElement)
		if groupOrder.Len() == 0 {
			delete(c.groups, groupID)
		}
	}
}

// purge drops every entry, for writes that change what the cache answers.
func (c *ttlCache[K, V]) purge() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order.Init()
	c.entries = map[K]*list.Element{}
	if c.group != nil {
		c.groups = map[string]*list.List{}
	}
}
