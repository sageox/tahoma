package tahoma

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

type subKey struct{ channel, payload string }

// pgNotifier listens on a single dedicated Postgres connection and fans out
// LISTEN/NOTIFY wake-ups to in-process subscribers. It starts lazily on the first
// Subscribe call, reconnects automatically on error, and exits when ctx is cancelled.
type pgNotifier struct {
	url string
	ctx context.Context
	log *slog.Logger

	mu           sync.Mutex
	started      bool
	channels     map[string]bool
	channelReady map[string]chan struct{}
	subs         map[subKey]map[chan struct{}]struct{}
	payloadSubs  map[string]map[chan string]struct{}
	done         chan struct{}
	ready        chan struct{}
	readyOnce    sync.Once
}

const (
	eventsNotifyChannel         = "tahoma_events"
	runsNotifyChannel           = "tahoma_runs"
	goalEventsNotifyChannel     = "tahoma_goal_events"
	goalMCPControlNotifyChannel = "tahoma_goal_mcp"

	// notifyReconnectSentinel and notifyOverflowSentinel are delivered to SubscribePayload
	// consumers when pgNotifier re-establishes LISTEN after a disconnect or drops a remote
	// notification because a consumer buffer filled up. Postgres NOTIFY payloads cannot
	// contain NUL bytes, so these sentinels never collide with real payloads.
	notifyReconnectSentinel = "\x00reconnect"
	notifyOverflowSentinel  = "\x00overflow"
)

func newPGNotifier(ctx context.Context, url string, log *slog.Logger) *pgNotifier {
	return &pgNotifier{
		url: url,
		ctx: ctx,
		log: log,
		channels: map[string]bool{
			eventsNotifyChannel: true,
			runsNotifyChannel:   true,
		},
		channelReady: map[string]chan struct{}{},
		subs:         map[subKey]map[chan struct{}]struct{}{},
		payloadSubs:  map[string]map[chan string]struct{}{},
		ready:        make(chan struct{}),
	}
}

func (n *pgNotifier) channelReadyChLocked(channel string) chan struct{} {
	if n.channelReady == nil {
		n.channelReady = map[string]chan struct{}{}
	}
	ch := n.channelReady[channel]
	if ch == nil {
		ch = make(chan struct{})
		n.channelReady[channel] = ch
	}
	return ch
}

func (n *pgNotifier) markChannelReady(channel string) {
	n.mu.Lock()
	ch := n.channelReadyChLocked(channel)
	select {
	case <-ch:
	default:
		close(ch)
	}
	n.mu.Unlock()
}

// resetChannelReady replaces already-closed per-channel readiness signals with fresh
// open channels when a Postgres connection drops so new WaitChannelReady callers wait
// until LISTEN succeeds on the reconnected connection. Still-open channels are kept so
// waiters already blocked on them wake on reconnect.
func (n *pgNotifier) resetChannelReady() {
	n.mu.Lock()
	for ch, ready := range n.channelReady {
		select {
		case <-ready:
			n.channelReady[ch] = make(chan struct{})
		default:
		}
	}
	n.mu.Unlock()
}

// Subscribe returns a channel signaled whenever Postgres delivers NOTIFY on channel
// with payload (or any payload if payload == ""). Call the returned cancel func when done.
func (n *pgNotifier) Subscribe(channel, payload string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	if n == nil || n.url == "" {
		return ch, func() {}
	}
	key := subKey{channel: channel, payload: payload}
	n.mu.Lock()
	if n.subs[key] == nil {
		n.subs[key] = map[chan struct{}]struct{}{}
	}
	n.subs[key][ch] = struct{}{}
	n.channels[channel] = true
	n.channelReadyChLocked(channel)
	if !n.started {
		n.started = true
		n.done = make(chan struct{})
		go n.run()
	}
	n.mu.Unlock()
	return ch, func() {
		n.mu.Lock()
		if m := n.subs[key]; m != nil {
			delete(m, ch)
			if len(m) == 0 {
				delete(n.subs, key)
			}
		}
		n.mu.Unlock()
	}
}

// SubscribePayload returns a channel receiving every Postgres NOTIFY payload delivered on
// channel. Slow consumers drop payloads instead of blocking dispatch. Call the returned
// cancel func when done.
func (n *pgNotifier) SubscribePayload(channel string) (<-chan string, func()) {
	ch := make(chan string, 256)
	if n == nil || n.url == "" {
		return ch, func() {}
	}
	n.mu.Lock()
	if n.payloadSubs[channel] == nil {
		n.payloadSubs[channel] = map[chan string]struct{}{}
	}
	n.payloadSubs[channel][ch] = struct{}{}
	n.channels[channel] = true
	n.channelReadyChLocked(channel)
	if !n.started {
		n.started = true
		n.done = make(chan struct{})
		go n.run()
	}
	n.mu.Unlock()
	return ch, func() {
		n.mu.Lock()
		if m := n.payloadSubs[channel]; m != nil {
			delete(m, ch)
			if len(m) == 0 {
				delete(n.payloadSubs, channel)
			}
		}
		n.mu.Unlock()
	}
}

// WaitReady blocks until the background listener has completed its initial LISTEN setup,
// or until ctx or the notifier's lifetime context is cancelled.
func (n *pgNotifier) WaitReady(ctx context.Context) error {
	if n == nil || n.url == "" {
		return nil
	}
	n.mu.Lock()
	if !n.started {
		n.started = true
		n.done = make(chan struct{})
		go n.run()
	}
	ready := n.ready
	n.mu.Unlock()
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-n.ctx.Done():
		return n.ctx.Err()
	}
}

// WaitChannelReady blocks until the background listener has executed LISTEN for channel
// on its active Postgres connection (not merely completed boot setup for other channels),
// or until ctx or the notifier's lifetime context is cancelled.
func (n *pgNotifier) WaitChannelReady(ctx context.Context, channel string) error {
	if n == nil || n.url == "" || channel == "" {
		return nil
	}
	n.mu.Lock()
	n.channels[channel] = true
	chReady := n.channelReadyChLocked(channel)
	if !n.started {
		n.started = true
		n.done = make(chan struct{})
		go n.run()
	}
	n.mu.Unlock()
	select {
	case <-chReady:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-n.ctx.Done():
		return n.ctx.Err()
	}
}

// Wait blocks until the background listener goroutine has closed its connection.
func (n *pgNotifier) Wait() {
	if n == nil {
		return
	}
	n.mu.Lock()
	done := n.done
	n.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (n *pgNotifier) run() {
	defer close(n.done)
	backoff := 200 * time.Millisecond
	reconnected := false
	for n.ctx.Err() == nil {
		conn, err := pgx.Connect(n.ctx, n.url)
		if err != nil {
			if n.ctx.Err() != nil {
				return
			}
			reconnected = true
			select {
			case <-n.ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 2*time.Second)
			continue
		}
		connectedAt := time.Now()
		err = n.listenLoop(conn, reconnected)
		reconnected = true
		cctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = conn.Close(cctx)
		cancel()
		if err != nil && n.ctx.Err() == nil && n.log != nil {
			n.log.Debug("postgres notifier reconnecting", "err", err)
		}
		if time.Since(connectedAt) >= 5*time.Second {
			backoff = 200 * time.Millisecond
			continue
		}
		select {
		case <-n.ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 2*time.Second)
	}
}

func (n *pgNotifier) listenLoop(conn *pgx.Conn, reconnected bool) error {
	defer n.resetChannelReady()
	listened := map[string]bool{}
	syncChannels := func() error {
		n.mu.Lock()
		var toAdd []string
		for ch := range n.channels {
			if !listened[ch] {
				toAdd = append(toAdd, ch)
			}
		}
		n.mu.Unlock()
		for _, ch := range toAdd {
			if _, err := conn.Exec(n.ctx, "LISTEN "+pgx.Identifier{ch}.Sanitize()); err != nil {
				return err
			}
			listened[ch] = true
			n.markChannelReady(ch)
		}
		return nil
	}
	if err := syncChannels(); err != nil {
		return err
	}
	n.readyOnce.Do(func() { close(n.ready) })
	if reconnected {
		// Wake all subscribers once LISTEN is re-established so no notifications missed
		// while disconnected are lost.
		n.broadcastAll()
	}
	for n.ctx.Err() == nil {
		// Short wait timeout lets us pick up newly registered channels without cancelling conn.
		wctx, cancel := context.WithTimeout(n.ctx, 2*time.Second)
		notif, err := conn.WaitForNotification(wctx)
		cancel()
		if err != nil {
			if n.ctx.Err() != nil {
				return nil
			}
			if wctx.Err() == context.DeadlineExceeded {
				if err := syncChannels(); err != nil {
					return err
				}
				continue
			}
			return err
		}
		n.dispatch(notif.Channel, notif.Payload)
		if err := syncChannels(); err != nil {
			return err
		}
	}
	return nil
}

func (n *pgNotifier) broadcastAll() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, m := range n.subs {
		for ch := range m {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
	for _, m := range n.payloadSubs {
		for ch := range m {
			select {
			case ch <- notifyReconnectSentinel:
			default:
				// Drain one buffered payload under n.mu so a reconnect resync sentinel is
				// never dropped under burst traffic.
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- notifyReconnectSentinel:
				default:
				}
			}
		}
	}
}

func (n *pgNotifier) dispatch(channel, payload string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, key := range []subKey{{channel, payload}, {channel, ""}} {
		for ch := range n.subs[key] {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
	for ch := range n.payloadSubs[channel] {
		select {
		case ch <- payload:
		default:
			// Evict one buffered payload under n.mu and enqueue an overflow sentinel so
			// remote notification bursts never silently drop updates.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- notifyOverflowSentinel:
			default:
			}
		}
	}
}
