package bot

import (
	"context"
	"sync"
)

// runKey identifies a single logical script: a given user pressing a given
// button. A second press of the same button replaces (stops) the first run.
type runKey struct {
	userID   int64
	buttonID string
}

// runLease is one active execution. seq disambiguates a reused key so a stale
// run can tell that it has been superseded and skip its result delivery.
type runLease struct {
	seq      uint64
	cancel   context.CancelFunc
	label    string
	chatID   int64
	statusID int
}

// runGuard tracks the newest run per key and cancels the previous one.
type runGuard struct {
	mu  sync.Mutex
	seq map[runKey]uint64
	cur map[runKey]*runLease
}

func newRunGuard() *runGuard {
	return &runGuard{
		seq: make(map[runKey]uint64),
		cur: make(map[runKey]*runLease),
	}
}

// start cancels any in-flight run for key and returns a lease plus the
// context the new run must use. The superseded lease (if any) is returned so
// the caller can mark its "Running …" message as canceled.
func (g *runGuard) start(parent context.Context, key runKey, label string) (*runLease, context.Context, *runLease) {
	g.mu.Lock()
	defer g.mu.Unlock()

	n := g.seq[key] + 1
	g.seq[key] = n
	previous := g.cur[key]
	if previous != nil {
		previous.cancel() // kills the previous script's process
	}

	ctx, cancel := context.WithCancel(parent)
	lease := &runLease{seq: n, cancel: cancel, label: label}
	g.cur[key] = lease
	return lease, ctx, previous
}

// setStatus records the "Running …" message so a superseding run can remove it.
func (g *runGuard) setStatus(lease *runLease, key runKey, chatID int64, statusID int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if cur := g.cur[key]; cur != nil && cur.seq == lease.seq {
		lease.chatID = chatID
		lease.statusID = statusID
	}
}

// current reports whether lease is still the newest run for its key.
func (g *runGuard) current(lease *runLease, key runKey) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	cur := g.cur[key]
	return cur != nil && cur.seq == lease.seq
}

// done releases a lease. It never removes a newer run that replaced it.
func (g *runGuard) done(lease *runLease, key runKey) {
	g.mu.Lock()
	if cur := g.cur[key]; cur != nil && cur.seq == lease.seq {
		delete(g.cur, key)
	}
	g.mu.Unlock()
	lease.cancel()
}
