// Package errordumper contains a counter that that periodically invokes a callback if the counter is not zero.
package errordumper

import (
	"sync"
	"time"
)

const (
	callbackPeriod = 1 * time.Second

	// reportPeriod is the minimum time between two reports of one path (TetherX, see TETHERX.md).
	reportPeriod = 60 * time.Second
)

// Dumper is a counter that periodically invokes a callback if errors were added.
type Dumper struct {
	OnReport func(v uint64, last error)

	mutex      sync.Mutex
	counter    uint64
	absCounter uint64
	last       error
	lastReport time.Time

	terminate chan struct{}
	done      chan struct{}
}

// Start starts the counter.
func (c *Dumper) Start() {
	c.terminate = make(chan struct{})
	c.done = make(chan struct{})

	go c.run()
}

// Stop stops the counter. Errors not yet reported are reported first.
func (c *Dumper) Stop() {
	close(c.terminate)
	<-c.done
}

// Add adds an error to the counter.
func (c *Dumper) Add(err error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.counter++
	c.absCounter++
	c.last = err
}

// Get returns the total number of errors.
func (c *Dumper) Get() uint64 {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.absCounter
}

// report invokes the callback if errors are pending and either now is at least
// reportPeriod after the previous report, or force is set.
func (c *Dumper) report(now time.Time, force bool) {
	c.mutex.Lock()
	if c.counter == 0 || (!force && now.Sub(c.lastReport) < reportPeriod) {
		c.mutex.Unlock()
		return
	}
	var counter uint64
	counter, c.counter = c.counter, 0
	last := c.last
	c.lastReport = now
	c.mutex.Unlock()

	c.OnReport(counter, last)
}

func (c *Dumper) run() {
	defer close(c.done)

	t := time.NewTicker(callbackPeriod)
	defer t.Stop()

	for {
		select {
		case <-c.terminate:
			c.report(time.Now(), true)
			return

		case <-t.C:
			c.report(time.Now(), false)
		}
	}
}
