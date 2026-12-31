// Package metrics holds the service's monotonic counters. The zero value is
// ready to use; construct one per process and pass it explicitly.
package metrics

import "sync/atomic"

type Counters struct {
	requests         atomic.Int64
	rateLimited      atomic.Int64
	httpServerErrors atomic.Int64

	emailSent      atomic.Int64
	emailRetried   atomic.Int64
	emailFailed    atomic.Int64
	emailSkipped   atomic.Int64
	emailReclaimed atomic.Int64

	fanoutBatches   atomic.Int64
	fanoutCompleted atomic.Int64
	fanoutFailed    atomic.Int64

	gcStarted     atomic.Int64
	gcCompleted   atomic.Int64
	gcFailed      atomic.Int64
	gcInterrupted atomic.Int64
}

func (c *Counters) Requests() *atomic.Int64         { return &c.requests }
func (c *Counters) RateLimited() *atomic.Int64      { return &c.rateLimited }
func (c *Counters) HTTPServerErrors() *atomic.Int64 { return &c.httpServerErrors }

func (c *Counters) EmailSent() *atomic.Int64      { return &c.emailSent }
func (c *Counters) EmailRetried() *atomic.Int64   { return &c.emailRetried }
func (c *Counters) EmailFailed() *atomic.Int64    { return &c.emailFailed }
func (c *Counters) EmailSkipped() *atomic.Int64   { return &c.emailSkipped }
func (c *Counters) EmailReclaimed() *atomic.Int64 { return &c.emailReclaimed }

func (c *Counters) FanoutBatches() *atomic.Int64   { return &c.fanoutBatches }
func (c *Counters) FanoutCompleted() *atomic.Int64 { return &c.fanoutCompleted }
func (c *Counters) FanoutFailed() *atomic.Int64    { return &c.fanoutFailed }

func (c *Counters) GcStarted() *atomic.Int64     { return &c.gcStarted }
func (c *Counters) GcCompleted() *atomic.Int64   { return &c.gcCompleted }
func (c *Counters) GcFailed() *atomic.Int64      { return &c.gcFailed }
func (c *Counters) GcInterrupted() *atomic.Int64 { return &c.gcInterrupted }

// CounterSnapshot is the /admin/stats counter block. Its JSON key set is the
// exact closed public counter surface.
type CounterSnapshot struct {
	Requests         int64 `json:"requests"`
	RateLimited      int64 `json:"rateLimited"`
	HTTPServerErrors int64 `json:"httpServerErrors"`

	EmailSent      int64 `json:"emailSent"`
	EmailRetried   int64 `json:"emailRetried"`
	EmailFailed    int64 `json:"emailFailed"`
	EmailSkipped   int64 `json:"emailSkipped"`
	EmailReclaimed int64 `json:"emailReclaimed"`

	FanoutBatches   int64 `json:"fanoutBatches"`
	FanoutCompleted int64 `json:"fanoutCompleted"`
	FanoutFailed    int64 `json:"fanoutFailed"`

	GcStarted     int64 `json:"gcStarted"`
	GcCompleted   int64 `json:"gcCompleted"`
	GcFailed      int64 `json:"gcFailed"`
	GcInterrupted int64 `json:"gcInterrupted"`
}

func (c *Counters) Snapshot() CounterSnapshot {
	if c == nil {
		return CounterSnapshot{}
	}
	return CounterSnapshot{
		Requests:         c.requests.Load(),
		RateLimited:      c.rateLimited.Load(),
		HTTPServerErrors: c.httpServerErrors.Load(),
		EmailSent:        c.emailSent.Load(),
		EmailRetried:     c.emailRetried.Load(),
		EmailFailed:      c.emailFailed.Load(),
		EmailSkipped:     c.emailSkipped.Load(),
		EmailReclaimed:   c.emailReclaimed.Load(),
		FanoutBatches:    c.fanoutBatches.Load(),
		FanoutCompleted:  c.fanoutCompleted.Load(),
		FanoutFailed:     c.fanoutFailed.Load(),
		GcStarted:        c.gcStarted.Load(),
		GcCompleted:      c.gcCompleted.Load(),
		GcFailed:         c.gcFailed.Load(),
		GcInterrupted:    c.gcInterrupted.Load(),
	}
}
