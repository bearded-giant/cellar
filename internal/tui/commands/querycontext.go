package commands

import (
	"context"
	"sync"
)

// running queries' cancels are held package-wide so the ui can cancel them
// without threading a handle through tea.Cmd signatures
type queryHandle struct {
	cancel context.CancelFunc
}

// a set, not one slot: loads in two tabs run at once, and a later one finishing must not orphan an earlier one
var (
	queryMu       sync.Mutex
	activeQueries = map[*queryHandle]struct{}{}
)

// StartQueryContext registers a cancellable context as a running query and
// returns it with a release func the command defers on completion. Releasing
// also cancels, freeing the context's resources.
func StartQueryContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	h := &queryHandle{cancel: cancel}
	queryMu.Lock()
	activeQueries[h] = struct{}{}
	queryMu.Unlock()

	release := func() {
		cancel()
		queryMu.Lock()
		delete(activeQueries, h)
		queryMu.Unlock()
	}
	return ctx, release
}

// CancelRunningQuery cancels every in-flight query context. Returns whether
// any query was running.
func CancelRunningQuery() bool {
	queryMu.Lock()
	running := activeQueries
	activeQueries = map[*queryHandle]struct{}{}
	queryMu.Unlock()

	for h := range running {
		h.cancel()
	}
	return len(running) > 0
}
