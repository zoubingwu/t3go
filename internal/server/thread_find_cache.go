package server

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type findRendered struct {
	entry    string
	run      any
	segments []string
	length   int
}
type findRevision struct {
	key      string
	sequence int64
	sources  []string
}
type findScan struct {
	findRevision
	documents []findDocument
}
type findRendering struct {
	findRevision
	documents []findRendered
}
type threadFindCache struct {
	// The release SQLite reader caches prepared statements independently of Find sessions.
	activeRead, revisionRead, indexRead, payloadRead atomic.Bool
	mu                                               sync.Mutex
	scans                                            []findScan
	rendered                                         *findRendering
	users                                            int
	timer                                            *time.Timer
	generation                                       uint64
}

func (c *threadFindCache) borrow() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.users++
	c.generation++
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}
func (c *threadFindCache) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.users--
	if c.users > 0 {
		return
	}
	epoch := c.generation
	c.timer = time.AfterFunc(time.Minute, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if epoch == c.generation && c.users == 0 {
			c.scans = nil
			c.rendered = nil
			c.timer = nil
		}
	})
}
func (c *threadFindCache) lookup(queryKey, docKey string) (*findScan, *findRendering) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var scan *findScan
	for i, d := range c.scans {
		if d.key == queryKey {
			scan = &d
			copy(c.scans[i:], c.scans[i+1:])
			c.scans[len(c.scans)-1] = d
			break
		}
	}
	if c.rendered != nil && c.rendered.key == docKey {
		return scan, c.rendered
	}
	return scan, nil
}
func (c *threadFindCache) save(s findSnapshot, docs []findDocument, rows []findRendered) {
	size := 0
	for _, r := range rows {
		size += r.length
		for _, seg := range r.segments {
			size += jsLength(seg)
		}
		if size > 2097152 {
			break
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rendered = nil
	if len(rows) <= 8192 && size <= 2097152 {
		c.rendered = &findRendering{findRevision{s.docKey, s.sequence, s.sources}, rows}
	}
	c.scans = slices.DeleteFunc(c.scans, func(scan findScan) bool { return scan.key == s.key })
	if len(c.scans) >= 8 {
		c.scans = slices.Delete(c.scans, 0, 1)
	}
	c.scans = append(c.scans, findScan{findRevision{s.key, s.sequence, s.sources}, docs})
}
