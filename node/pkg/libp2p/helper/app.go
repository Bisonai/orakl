package helper

import (
	"context"
	"fmt"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/bus"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/libp2p/setup"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/rs/zerolog/log"
	"golang.org/x/sync/singleflight"
)

// defaultReconnectBackoff is the wait after each failed reconnect attempt;
// the last value repeats until the peer is back or the boot API drops it.
var defaultReconnectBackoff = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	5 * time.Second,
	10 * time.Second,
	30 * time.Second,
	60 * time.Second,
}

const (
	// floor between boot API syncs, also across separate disconnect events
	defaultMinSyncInterval = 1 * time.Second
	// successful syncs in a row not listing a pending peer before it is
	// dropped; tolerates a stale or racy boot list (sync reads before insert,
	// RefreshJob deletes)
	unlistedSyncsToDrop = 3
	// after a disconnect the node that doesn't dial first (dialsFirst) waits
	// this long and dials only if the other node hasn't: both dialing at once
	// leaves two connections, and closing one of them later can cut pubsub
	// one way (#3091)
	defaultYieldDelay = 3 * time.Second
	// longest wait before the next sync while the boot API lists no pending
	// peer: they are about to be dropped, or a restarted node is about to
	// register its new ID
	defaultUnlistedWait = 10 * time.Second
)

// pendingPeer is a peer the reconnect worker retries until it is connected.
type pendingPeer struct {
	misses int  // consecutive successful syncs not listing it
	seeded bool // queued from a boot API list, not from a disconnect event
}

type App struct {
	Host host.Host
	Bus  *bus.MessageBus

	// reconnect state; timing is injectable for tests
	reconnect       func(context.Context, host.Host) ([]peer.ID, error)
	backoff         []time.Duration
	minSyncInterval time.Duration
	yieldDelay      time.Duration
	unlistedWait    time.Duration

	// boot API syncs of the worker and the admin command: one at a time,
	// minSyncInterval apart (syncOnce)
	syncGroup singleflight.Group
	lastSync  time.Time // only used inside syncGroup

	mu      sync.Mutex
	pending map[peer.ID]pendingPeer
	lostAt  map[peer.ID]time.Time // last disconnect per peer, for mayDial
	// direction of the live direct connections per peer, kept after they
	// close: who dials first on the next reconnect (dialsFirst)
	connDir map[peer.ID]network.Direction
	newPeer bool // a not-yet-pending peer was queued since the worker last looked
	wake    chan struct{}

	// one-way link repair (WatchLinks); off when pubsub is nil
	pubsub     *pubsub.PubSub
	linkTiming linkTiming
	bootCheck  func(context.Context, host.Host) error // boot API reachable, without dialing
	onRepair   func(peer.ID)                          // tests

	// set by CloseHost; stopEvents ends the event loop, reconnect worker and link watcher
	hostClosed bool
	stopEvents context.CancelFunc
}

// New also starts recording who opened each connection (noteConn), so create
// the App before the host connects to its first peer.
func New(bus *bus.MessageBus, h host.Host) *App {
	a := &App{
		Bus:             bus,
		Host:            h,
		backoff:         defaultReconnectBackoff,
		minSyncInterval: defaultMinSyncInterval,
		yieldDelay:      defaultYieldDelay,
		unlistedWait:    defaultUnlistedWait,
		pending:         make(map[peer.ID]pendingPeer),
		lostAt:          make(map[peer.ID]time.Time),
		connDir:         make(map[peer.ID]network.Direction),
		wake:            make(chan struct{}, 1),
		linkTiming:      defaultLinkTiming,
	}
	a.reconnect = func(ctx context.Context, h host.Host) ([]peer.ID, error) {
		return setup.SyncThroughBootApi(ctx, h, setup.WithDialFilter(a.mayDial), setup.WithSingleDialAttempt())
	}
	a.bootCheck = func(ctx context.Context, h host.Host) error {
		_, err := setup.SyncThroughBootApi(ctx, h, setup.WithDialFilter(func(peer.ID) bool { return false }))
		return err
	}
	if h != nil {
		h.Network().Notify(&network.NotifyBundle{
			ConnectedF: func(_ network.Network, c network.Conn) { a.noteConn(c) },
		})
	}
	return a
}

// noteConn records, when a direct connection opens, who opened it: its
// direction, or unknown if a direct connection the other way exists too
// (both dialed at once). Several connections one way (a dial racing several
// addresses) still tell who dialed. Only opens count, which both sides see
// alike; closes don't, as each side sees parallel closes in its own order.
// Two benign windows remain: a connection opening while an opposite one is
// still closing on one side only, and hole-punched connections, which both
// ends may see as outbound. Both sides then dial (two connections, as before
// this rule) or both wait (yieldDelay dials).
func (a *App) noteConn(c network.Conn) {
	if c.Stat().Limited {
		return
	}
	p := c.RemotePeer()
	a.mu.Lock()
	defer a.mu.Unlock()
	dir := c.Stat().Direction
	for _, other := range a.Host.Network().ConnsToPeer(p) {
		if other != c && !other.Stat().Limited && other.Stat().Direction != dir {
			dir = network.DirUnknown
			break
		}
	}
	a.connDir[p] = dir
}

// dialsFirst reports whether this node, not p, dials first after they lose
// each other. Both sides decide alike without talking: the side that opened
// the last connection, which is known to reach the other, dials again (a new
// node dials the running ones at startup). Without one such connection
// (no history, or connections both ways) the lower peer ID dials. Decided per
// pair, so it holds for any number of nodes.
func (a *App) dialsFirst(p peer.ID) bool {
	a.mu.Lock()
	dir := a.connDir[p]
	a.mu.Unlock()
	switch dir {
	case network.DirOutbound:
		return true
	case network.DirInbound:
		return false
	}
	return a.Host.ID() < p
}

// mayDial reports whether this node dials p now: at once if it dials first,
// otherwise only yieldDelay after it lost p, if the other node hasn't dialed
// by then (e.g. it can no longer reach us). A pending peer never lost (e.g. a
// dial that failed at startup) is dialed at once. One listed for the first
// time is left to the next sync: it has just started and is dialing us.
func (a *App) mayDial(p peer.ID) bool {
	a.mu.Lock()
	_, met := a.connDir[p]
	_, pending := a.pending[p]
	a.mu.Unlock()
	if !met && !pending {
		return false
	}
	if a.dialsFirst(p) {
		return true
	}
	a.mu.Lock()
	lost, ok := a.lostAt[p]
	a.mu.Unlock()
	return !ok || time.Since(lost) >= a.yieldDelay
}

func (a *App) Run(ctx context.Context) error {
	defer a.subscribe(ctx)

	// the reconnect side stops on CloseHost, the bus side only with ctx
	eventsCtx, stopEvents := context.WithCancel(ctx)
	a.mu.Lock()
	closed := a.hostClosed
	a.stopEvents = stopEvents
	a.mu.Unlock()
	if closed {
		stopEvents()
		return nil
	}

	sub, err := a.Host.EventBus().Subscribe(new(event.EvtPeerConnectednessChanged))
	if err != nil {
		stopping := eventsCtx.Err() != nil // CloseHost raced this start, or ctx done
		stopEvents()
		if stopping {
			return nil
		}
		return fmt.Errorf("event subscription failed: %w", err)
	}

	a.queueDropped()
	a.subscribeLibp2pEvent(eventsCtx, sub)
	if a.pubsub != nil {
		go a.linkWatcher(eventsCtx)
	}
	return nil
}

// queueDropped queues the peers that connected since New and dropped before Run
// subscribed to events, e.g. one that dialed us after the startup sync (#2920).
func (a *App) queueDropped() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for p := range a.connDir {
		if a.hasConn(p) {
			continue
		}
		a.lostAt[p] = time.Now() // the drop time is unknown; the yield still holds
		if _, ok := a.pending[p]; !ok {
			a.pending[p] = pendingPeer{}
			a.newPeer = true
		}
	}
	a.signal()
}

// CloseHost stops the reconnect worker, then closes the host. A closed host
// can't reconnect: the disconnects its close causes would otherwise start boot
// API syncs that only fail ("host has no non-local addresses"). Safe to call
// before Run, and more than once.
func (a *App) CloseHost() error {
	a.mu.Lock()
	a.hostClosed = true
	if a.stopEvents != nil {
		a.stopEvents()
	}
	a.mu.Unlock()
	if a.Host == nil {
		return nil
	}
	return a.Host.Close()
}

func (a *App) subscribe(ctx context.Context) {
	log.Debug().Str("Player", "Libp2pHelper").Msg("subscribing to libp2pHelper topics")
	channel := a.Bus.Subscribe(bus.LIBP2P)
	go func() {
		log.Debug().Str("Player", "Libp2pHelper").Msg("starting libp2p subscription goroutine")
		for {
			select {
			case msg := <-channel:
				log.Debug().
					Str("Player", "Libp2pHelper").
					Str("from", msg.From).
					Str("to", msg.To).
					Str("command", msg.Content.Command).
					Msg("libp2p received bus message")
				go a.handleMessage(ctx, msg)
			case <-ctx.Done():
				log.Debug().Str("Player", "Libp2pHelper").Msg("stopping libp2pHelper subscription goroutine")
				return
			}
		}
	}()
}

func (a *App) handleMessage(ctx context.Context, msg bus.Message) {
	if msg.To != bus.LIBP2P {
		log.Debug().Str("Player", "Libp2pHelper").Msg("message not for libp2pHelper")
		return
	}
	if msg.From != bus.ADMIN {
		bus.HandleMessageError(errorSentinel.ErrBusNonAdmin, msg, "libp2pHelper received message from non-admin")
	}

	switch msg.Content.Command {
	case bus.GET_PEER_COUNT:
		log.Debug().Str("Player", "Libp2pHelper").Msg("get peer count msg received")
		peerCount := len(a.Host.Network().Peers())
		msg.Response <- bus.MessageResponse{Success: true, Args: map[string]any{"Count": peerCount}}
	case bus.LIBP2P_SYNC:
		log.Debug().Str("Player", "Libp2pHelper").Msg("libp2p sync msg received")
		known, err := a.syncOnce(ctx)
		if err != nil {
			bus.HandleMessageError(err, msg, "failed to sync through boot api")
			return
		}
		a.queueUnconnected(known) // the worker retries what this sync didn't connect
		msg.Response <- bus.MessageResponse{Success: true}
	default:
		bus.HandleMessageError(errorSentinel.ErrBusUnknownCommand, msg, "libp2p helper received unknown command")
		return
	}
}

func (a *App) subscribeLibp2pEvent(ctx context.Context, sub event.Subscription) {
	go a.reconnectWorker(ctx)
	go func() {
		defer sub.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case e, ok := <-sub.Out():
				if !ok {
					return
				}
				a.handleDisconnectEvent(e)
			}
		}
	}()
}

// handleDisconnectEvent only queues the peer and wakes the reconnect worker;
// it never blocks the event loop.
func (a *App) handleDisconnectEvent(e interface{}) {
	evt, ok := e.(event.EvtPeerConnectednessChanged)
	if !ok || evt.Connectedness != network.NotConnected {
		return
	}
	log.Info().Str("Player", "Libp2pHelper").Str("peer", evt.Peer.String()).Msg("Disconnect event caught, triggering resync")

	a.mu.Lock()
	a.lostAt[evt.Peer] = time.Now()
	// a seeded peer was seen connected since it was queued: it dropped again,
	// so retry it now like a new peer
	if pp, ok := a.pending[evt.Peer]; !ok || pp.seeded {
		a.pending[evt.Peer] = pendingPeer{}
		a.newPeer = true
	}
	a.mu.Unlock()
	a.signal()
}

// SeedPending queues every peer in known (a boot API sync result) for the
// reconnect worker, which retries the unconnected ones with backoff. A listed
// peer whose dial failed never emits a disconnect event, so without this it is
// never retried. Call it with the startup sync result; the worker seeds its
// own syncs. Connected peers are queued too: one that drops before Run
// subscribes to events is still retried; the worker drops connected ones.
func (a *App) SeedPending(known []peer.ID) {
	a.mu.Lock()
	queued := a.seedLocked(known, false)
	if len(queued) > 0 {
		a.newPeer = true
	}
	var unconnected []string
	for _, p := range queued {
		if !a.hasConn(p) {
			unconnected = append(unconnected, p.String())
		}
	}
	a.mu.Unlock()
	if len(unconnected) > 0 {
		log.Info().Str("Player", "Libp2pHelper").Strs("peers", unconnected).Msg("listed peers not connected, queued for reconnect")
	}
	if len(queued) > 0 {
		a.signal()
	}
}

// queueUnconnected queues the unconnected peers of a sync made outside the
// worker.
func (a *App) queueUnconnected(known []peer.ID) {
	a.mu.Lock()
	queued := a.seedLocked(known, true)
	if len(queued) > 0 {
		a.newPeer = true
	}
	a.mu.Unlock()
	if len(queued) > 0 {
		a.signal()
	}
}

// seedLocked queues listed peers that are not self and not already pending
// (with skipConnected, also not connected) and returns them. a.mu must be held.
func (a *App) seedLocked(known []peer.ID, skipConnected bool) []peer.ID {
	var queued []peer.ID
	for _, p := range known {
		if p == a.Host.ID() || (skipConnected && a.hasConn(p)) {
			continue
		}
		if _, ok := a.pending[p]; ok {
			continue
		}
		a.pending[p] = pendingPeer{seeded: true}
		queued = append(queued, p)
	}
	return queued
}

// hasConn reports whether h is fully connected to p. A Limited (relayed)
// connection does not count: pubsub does not use it, and the boot API sync
// still dials such a peer directly.
func (a *App) hasConn(p peer.ID) bool {
	return a.Host.Network().Connectedness(p) == network.Connected
}

func (a *App) signal() {
	select {
	case a.wake <- struct{}{}:
	default: // worker already signalled; event coalesced
	}
}

// reconnectWorker is the single per-process reconnect loop.
func (a *App) reconnectWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.wake:
		}
		a.reconnectUntilConnected(ctx)
	}
}

// syncOnce syncs through the boot API, at least minSyncInterval after the last
// sync. A call during another one shares its result.
func (a *App) syncOnce(ctx context.Context) ([]peer.ID, error) {
	known, err, _ := a.syncGroup.Do("", func() (any, error) {
		if wait := a.minSyncInterval - time.Since(a.lastSync); wait > 0 {
			sleepCtx(ctx, wait)
		}
		// stopped (host closed) while waking or waiting: no sync
		if ctx.Err() != nil {
			return []peer.ID(nil), ctx.Err()
		}
		known, err := a.reconnect(ctx, a.Host)
		a.lastSync = time.Now()
		return known, err
	})
	return known.([]peer.ID), err
}

// reconnectUntilConnected syncs through the boot API right away, then with
// backoff, until every pending peer is connected again or no longer listed by
// the boot API (see prunePending), or ctx is done. A newly disconnected peer restarts the backoff.
func (a *App) reconnectUntilConnected(ctx context.Context) {
	attempt := 0
	a.takeNewPeer()
	for {
		if n, _ := a.prunePending(nil, false); n == 0 {
			return
		}
		known, err := a.syncOnce(ctx)
		attempt++
		if ctx.Err() != nil {
			return // a sync cut by the host closing; its error is noise
		}
		if err != nil {
			log.Error().Err(err).Str("Player", "Libp2pHelper").Int("attempt", attempt).Msg("Error occurred on boot API sync")
		}

		n, seeded := a.prunePending(known, err == nil)
		if n == 0 {
			log.Info().Str("Player", "Libp2pHelper").Int("attempt", attempt).Msg("peers reconnected")
			return
		}
		if seeded > 0 {
			attempt = 1 // newly listed peer (e.g. new ID of a restarted node): restart backoff at its first step
		}

		wait := a.backoffAfter(attempt)
		if err == nil && a.noneListed() {
			wait = min(wait, a.unlistedWait)
		}
		reset, ok := a.waitBackoff(ctx, wait)
		if !ok {
			return
		}
		if reset {
			attempt = 0 // newly lost peer: retry now, not after backoff
		}
	}
}

// waitBackoff waits d, cut short only when a new peer is queued (reset).
// Repeat events for already pending peers keep waiting. ok is false on ctx done.
func (a *App) waitBackoff(ctx context.Context, d time.Duration) (reset, ok bool) {
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, false
		case <-t.C:
			return false, true
		case <-a.wake:
			if a.takeNewPeer() {
				return true, true
			}
		}
	}
}

// prunePending drops pending peers that are connected again and peers that
// unlistedSyncsToDrop successful syncs in a row did not list (e.g. the old ID
// of a restarted node, or a non-oracle peer). After a successful sync it also
// queues listed peers that are still not connected (e.g. a dial that failed).
// It returns how many remain and how many it queued.
func (a *App) prunePending(known []peer.ID, syncOK bool) (remaining, seeded int) {
	listed := make(map[peer.ID]struct{}, len(known))
	for _, p := range known {
		listed[p] = struct{}{}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	for p, pp := range a.pending {
		if a.hasConn(p) {
			delete(a.pending, p)
			delete(a.lostAt, p)
			continue
		}
		if !syncOK {
			continue
		}
		if _, ok := listed[p]; ok {
			pp.misses = 0
			a.pending[p] = pp
		} else if pp.misses+1 >= unlistedSyncsToDrop {
			delete(a.pending, p)
			delete(a.lostAt, p)
			delete(a.connDir, p)
		} else {
			pp.misses++
			a.pending[p] = pp
		}
	}
	if syncOK {
		queued := a.seedLocked(known, true)
		if len(queued) > 0 {
			ids := make([]string, len(queued))
			for i, p := range queued {
				ids[i] = p.String()
			}
			log.Info().Str("Player", "Libp2pHelper").Strs("peers", ids).Msg("listed peers not connected, queued for reconnect")
		}
		seeded = len(queued)
	}
	return len(a.pending), seeded
}

// noneListed reports whether the last successful sync listed no pending peer.
func (a *App) noneListed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, pp := range a.pending {
		if pp.misses == 0 {
			return false
		}
	}
	return true
}

// backoffAfter returns the wait after the given (1-based) failed attempt.
func (a *App) backoffAfter(attempt int) time.Duration {
	b := a.backoff
	if len(b) == 0 {
		b = defaultReconnectBackoff
	}
	return b[min(max(attempt-1, 0), len(b)-1)]
}

// takeNewPeer reports and clears whether a new peer was queued.
func (a *App) takeNewPeer() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := a.newPeer
	a.newPeer = false
	return n
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
