package bootnode

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/p2p/enode"
	"go.uber.org/zap"
)

const (
	// bootReadStaleGrace is how long the socket may go unread before it counts as
	// undrained. A live boot node reads far more often: inbound queries, plus
	// pongs from revalidating its table every few seconds.
	bootReadStaleGrace = 3 * time.Minute

	// bootEmptyTableGrace tolerates the empty table of a cold start, before peers
	// reach the boot node.
	bootEmptyTableGrace = 10 * time.Minute

	// bootHealthSamplePeriod is how often the routing table is sampled (see
	// sample).
	bootHealthSamplePeriod = time.Second

	// bootHealthLogInterval rate-limits each health log line: /healthz is
	// public, so its probe rate must not set the log volume.
	bootHealthLogInterval = time.Minute
)

// nodeLister is the slice of discovery.Listener that /healthz and /p2p need.
type nodeLister interface {
	AllNodes() []*enode.Node
}

// socketDrainState reports how long the discv5 socket has gone unread and
// whether it has ever been read; satisfied by *discovery.TimedConn.
type socketDrainState interface {
	ReadStaleness() (time.Duration, bool)
}

// bootNodeHealth backs /healthz. A boot node's whole job is discovery, so it is
// broken when its socket has wedged or its routing table has been empty past
// cold start; both fail /healthz closed so a liveness probe restarts the pod.
// The one exception, an empty table while the socket is still drained, is
// logged instead (see check).
type bootNodeHealth struct {
	logger          *zap.Logger
	lister          nodeLister
	socket          socketDrainState
	readStaleGrace  time.Duration
	emptyTableGrace time.Duration
	samplePeriod    time.Duration
	now             func() time.Time

	// Table state as of the last sample; written by sample, read by check.
	tablePopulated atomic.Bool
	lastNonEmpty   atomic.Int64 // unix nanos of the last sample with a non-empty table

	unhealthyLog    logLimiter // handler's failed-probe warning
	emptyDrainedLog logLimiter // check's empty-but-drained error
}

func newBootNodeHealth(logger *zap.Logger, lister nodeLister, socket socketDrainState) *bootNodeHealth {
	h := &bootNodeHealth{
		logger:          logger,
		lister:          lister,
		socket:          socket,
		readStaleGrace:  bootReadStaleGrace,
		emptyTableGrace: bootEmptyTableGrace,
		samplePeriod:    bootHealthSamplePeriod,
		now:             time.Now,
	}
	h.lastNonEmpty.Store(h.now().UnixNano())
	return h
}

// start launches the table sampler; it stops when ctx is canceled.
func (h *bootNodeHealth) start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(h.samplePeriod)
		defer ticker.Stop()
		h.sample()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.sample()
			}
		}
	}()
}

// sample records whether the routing table is populated. It is the only place
// the table is consulted (AllNodes takes the table mutex and allocates), so
// /healthz stays cheap and the empty-table clock advances with the table, not
// with probe cadence.
func (h *bootNodeHealth) sample() {
	populated := len(h.lister.AllNodes()) > 0
	h.tablePopulated.Store(populated)
	if populated {
		h.lastNonEmpty.Store(h.now().UnixNano())
	}
}

// check returns why discovery looks broken, or nil when healthy.
//
// With a populated table, a stale socket is a wedge: discv5 revalidates those
// peers and should be reading their responses. An empty table generates no
// such traffic, so stale reads are expected there (cold start, quiet node)
// until it has been empty past the grace; then the socket decides:
//   - undrained (never read, or read then gone stale): fail closed. Nothing
//     arrives or the read path is dead, and a restart may recover it; this is
//     the definitional boot-node failure (#2979).
//   - drained: healthy, with a rate-limited error log. Packets arrive and are
//     read, yet none completes a handshake into the table: a config mismatch
//     (e.g. DiscoveryProtocolID) a restart can't fix, and failing would
//     crash-loop the pod and take /p2p down with it.
//
// Accepted blind spot: a table populated from persistent-DB seeds while the
// socket has never been read. Revalidation normally ages such seeds out,
// emptying the table so the rules above apply, but a dispatch loop wedged
// before the first read stalls it with the seeds in place and check stays
// green. No known cause produces that since #2980.
func (h *bootNodeHealth) check() error {
	if h.tablePopulated.Load() {
		if age, everRead := h.socket.ReadStaleness(); everRead && age > h.readStaleGrace {
			return fmt.Errorf("discv5 socket not drained for >%s while routing table is populated", h.readStaleGrace)
		}
		return nil
	}
	now := h.now()
	emptyFor := now.Sub(time.Unix(0, h.lastNonEmpty.Load()))
	if emptyFor <= h.emptyTableGrace {
		return nil
	}
	if age, everRead := h.socket.ReadStaleness(); everRead && age <= h.readStaleGrace {
		if notLogged, ok := h.emptyDrainedLog.allow(now); ok {
			h.logger.Error("discv5 routing table empty past grace while socket is drained: a restart cannot fix this, check DiscoveryProtocolID/network config against the fleet",
				zap.Duration("empty_for", emptyFor), zap.Duration("read_age", age), zap.Uint64("probes_not_logged", notLogged))
		}
		return nil
	}
	return fmt.Errorf("discv5 routing table empty for >%s and socket undrained", h.emptyTableGrace)
}

// handler serves /healthz. It is reachable on the ENR-advertised TCP port, so it
// stays cheap and opaque: it reads sampled state only and returns a fixed body,
// logging the reason instead, at most once per bootHealthLogInterval.
func (h *bootNodeHealth) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if err := h.check(); err != nil {
			if notLogged, ok := h.unhealthyLog.allow(h.now()); ok {
				h.logger.Warn("healthz check failed", zap.Error(err), zap.Uint64("probes_not_logged", notLogged))
			}
			http.Error(w, "unhealthy", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}
}

// logLimiter lets a log line through at most once per bootHealthLogInterval,
// counting the occurrences it holds back in between.
type logLimiter struct {
	mu        sync.Mutex
	last      time.Time
	notLogged uint64
}

// allow reports whether to log at now and, if so, how many occurrences were
// held back since the previous line.
func (l *logLimiter) allow(now time.Time) (notLogged uint64, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.last) < bootHealthLogInterval {
		l.notLogged++
		return 0, false
	}
	l.last = now
	notLogged, l.notLogged = l.notLogged, 0
	return notLogged, true
}
