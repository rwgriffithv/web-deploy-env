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

// Snapshot returns the counters in the shape the /stats endpoint exposes.
func (c *Counters) Snapshot() map[string]int64 {
	return map[string]int64{
		"requests":         c.requests.Load(),
		"rateLimited":      c.rateLimited.Load(),
		"overloaded":       c.overloaded.Load(),
		"uploadsCompleted": c.uploadsCompleted.Load(),
		"transforms":       c.transforms.Load(),
	}
}
