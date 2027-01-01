package lifecycle

import (
	"errors"
	"sync"
)

// ErrUnavailable is returned when a resource is not installed or is changing.
var ErrUnavailable = errors.New("connection is unavailable")

// Gate coordinates active operations with connection replacement and shutdown.
// A transition blocks new operations and waits for all current operations to exit.
type Gate struct {
	mu         sync.Mutex
	cond       *sync.Cond
	active     int
	transition bool
	available  bool
}

func (g *Gate) condition() *sync.Cond {
	if g.cond == nil {
		g.cond = sync.NewCond(&g.mu)
	}
	return g.cond
}

// Acquire pins the current connection until the returned release function runs.
func (g *Gate) Acquire() (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.transition || !g.available {
		return nil, ErrUnavailable
	}
	g.active++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.active--
			if g.active == 0 {
				g.condition().Broadcast()
			}
			g.mu.Unlock()
		})
	}, nil
}

// BeginTransition serializes connection transitions, blocks new operations,
// and waits for all operations using the previous connection to finish.
func (g *Gate) BeginTransition() {
	g.mu.Lock()
	cond := g.condition()
	// Keep transition ownership until EndTransition. A second Connect/Close
	// must not pass the first transition while it is mutating the connection.
	for g.transition {
		cond.Wait()
	}
	g.transition = true
	for g.active > 0 {
		cond.Wait()
	}
	g.mu.Unlock()
}

// EndTransition publishes whether a usable connection is installed.
func (g *Gate) EndTransition(available bool) {
	g.mu.Lock()
	g.available = available
	g.transition = false
	g.condition().Broadcast()
	g.mu.Unlock()
}
