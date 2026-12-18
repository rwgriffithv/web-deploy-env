// Package metrics holds the service's monotonic counters. The zero value is
// ready to use; construct one per process and pass it explicitly.
package metrics

import "sync/atomic"

type Counters struct {
	requests    atomic.Int64
	rateLimited atomic.Int64
}

func (c *Counters) Requests() *atomic.Int64    { return &c.requests }
func (c *Counters) RateLimited() *atomic.Int64 { return &c.rateLimited }

// CounterSnapshot is the /admin/stats counter block.
type CounterSnapshot struct {
	Requests    int64 `json:"requests"`
	RateLimited int64 `json:"rateLimited"`
}

func (c *Counters) Snapshot() CounterSnapshot {
	return CounterSnapshot{
		Requests:    c.requests.Load(),
		RateLimited: c.rateLimited.Load(),
	}
}
