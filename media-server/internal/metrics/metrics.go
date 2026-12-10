// Package metrics holds the service's monotonic counters. The zero value is
// ready to use; construct one per process and pass it explicitly.
package metrics

import "sync/atomic"

type Counters struct {
	requests         atomic.Int64
	rateLimited      atomic.Int64
	overloaded       atomic.Int64
	uploadsCompleted atomic.Int64
	transforms       atomic.Int64
}

func (c *Counters) Requests() *atomic.Int64         { return &c.requests }
func (c *Counters) RateLimited() *atomic.Int64      { return &c.rateLimited }
func (c *Counters) Overloaded() *atomic.Int64       { return &c.overloaded }
func (c *Counters) UploadsCompleted() *atomic.Int64 { return &c.uploadsCompleted }
func (c *Counters) Transforms() *atomic.Int64       { return &c.transforms }

// CounterSnapshot is the /stats counter block. It lives here rather than in
// httpapi so the metrics package stays independent of the transport layer.
type CounterSnapshot struct {
	Requests         int64 `json:"requests"`
	RateLimited      int64 `json:"rateLimited"`
	Overloaded       int64 `json:"overloaded"`
	UploadsCompleted int64 `json:"uploadsCompleted"`
	Transforms       int64 `json:"transforms"`
}

// Snapshot returns the counters in the shape the /stats endpoint exposes.
func (c *Counters) Snapshot() CounterSnapshot {
	return CounterSnapshot{
		Requests:         c.requests.Load(),
		RateLimited:      c.rateLimited.Load(),
		Overloaded:       c.overloaded.Load(),
		UploadsCompleted: c.uploadsCompleted.Load(),
		Transforms:       c.transforms.Load(),
	}
}
