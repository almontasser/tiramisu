package usenet

import (
	"container/list"
	"context"
	"sync"
)

// Cache keeps decoded articles, least recently used out first, and lets concurrent reads of one
// article share a single fetch: the pump, a read-ahead fill and the warmup often want the same.
type Cache struct {
	max int64

	mu       sync.Mutex
	size     int64
	order    *list.List // of *cached, most recent first
	byID     map[string]*list.Element
	inflight map[string]*flight
}

type cached struct {
	id   string
	part Part
}

type flight struct {
	done chan struct{}
	part Part
	err  error
}

// NewCache keeps up to max bytes of article data.
func NewCache(max int64) *Cache {
	return &Cache{max: max, order: list.New(), byID: map[string]*list.Element{}, inflight: map[string]*flight{}}
}

func (c *Cache) wrap(fetch fetcher) fetcher {
	if c == nil {
		return fetch
	}
	return func(ctx context.Context, id string) (Part, error) {
		c.mu.Lock()
		if el, ok := c.byID[id]; ok {
			c.order.MoveToFront(el)
			p := el.Value.(*cached).part
			c.mu.Unlock()
			return p, nil
		}
		if f, ok := c.inflight[id]; ok {
			c.mu.Unlock()
			select {
			case <-f.done:
				if f.err == nil {
					return f.part, nil
				}
			case <-ctx.Done():
				return Part{}, ctx.Err()
			}
			return fetch(ctx, id) // its fetch failed, maybe only its context: try for this caller
		}
		f := &flight{done: make(chan struct{})}
		c.inflight[id] = f
		c.mu.Unlock()

		f.part, f.err = fetch(ctx, id)
		c.mu.Lock()
		delete(c.inflight, id)
		if f.err == nil {
			c.addLocked(id, f.part)
		}
		c.mu.Unlock()
		close(f.done)
		return f.part, f.err
	}
}

func (c *Cache) addLocked(id string, p Part) {
	if _, ok := c.byID[id]; ok {
		return
	}
	c.byID[id] = c.order.PushFront(&cached{id: id, part: p})
	c.size += int64(len(p.Data))
	for c.size > c.max && c.order.Len() > 1 {
		old := c.order.Back()
		ce := old.Value.(*cached)
		c.order.Remove(old)
		delete(c.byID, ce.id)
		c.size -= int64(len(ce.part.Data))
	}
}
