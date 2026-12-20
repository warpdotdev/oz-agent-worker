package worker

import (
	"context"
	"sync"

	tasklogs "github.com/warpdotdev/oz-agent-worker/internal/tasktelemetry/log"
)

// maxConcurrentLogDrains bounds concurrent background OTLP log flushes so a
// stalled collector cannot accumulate unbounded goroutines or buffered reporters.
const maxConcurrentLogDrains = 32

type taskLogDrainer struct {
	mu     sync.Mutex
	sem    chan struct{}
	active int
	idle   chan struct{}
}

// DrainAsync shuts down reporter on a background goroutine with its own
// ShutdownTimeout. It returns immediately unless maxConcurrentLogDrains flushes
// are already in flight, in which case it waits for a slot to bound memory and
// goroutine growth.
func (d *taskLogDrainer) DrainAsync(reporter *tasklogs.Reporter) {
	if reporter == nil {
		return
	}
	d.mu.Lock()
	if d.sem == nil {
		d.sem = make(chan struct{}, maxConcurrentLogDrains)
	}
	sem := d.sem
	d.active++
	if d.active == 1 {
		d.idle = make(chan struct{})
	}
	d.mu.Unlock()

	sem <- struct{}{}
	go func() {
		defer func() {
			<-sem
			d.mu.Lock()
			d.active--
			if d.active == 0 && d.idle != nil {
				close(d.idle)
				d.idle = nil
			}
			d.mu.Unlock()
		}()
		flushCtx, cancel := context.WithTimeout(context.Background(), tasklogs.ShutdownTimeout)
		defer cancel()
		reporter.Shutdown(flushCtx)
	}()
}

// Wait blocks until all in-flight background log drains finish or ctx expires.
func (d *taskLogDrainer) Wait(ctx context.Context) {
	for {
		d.mu.Lock()
		if d.active == 0 {
			d.mu.Unlock()
			return
		}
		idle := d.idle
		d.mu.Unlock()

		select {
		case <-idle:
		case <-ctx.Done():
			return
		}
	}
}
