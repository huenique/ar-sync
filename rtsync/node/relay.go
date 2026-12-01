package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/huenique/ar-sync/rtsync/relay"
	"github.com/huenique/ar-sync/rtsync/rt"
)

// The relay route. Each laptop seals its change batches and a small status
// (the same facts as the OneDrive ack file) with a key derived from the shared
// key, and leaves them in its outbox on the relay. The peer long-polls, pulls,
// opens and applies them. The relay only ever holds ciphertext.
//
// Route order in PullOnce: relay, then LAN if a peer address answers, then the
// OneDrive folder, but only once the relay has been unreachable for
// RelayFailoverSec. Every route applies through rt.Apply, which skips what was
// already applied by origin and seq, so switching routes cannot apply a change
// twice; the push cursor below restarts from what the peer has really applied,
// so nothing is lost when the relay drops or expires segments.

type relayState struct {
	c    *relay.Client
	wake chan struct{}

	pushMu   sync.Mutex
	box      relay.BoxState // what the relay last said it holds of ours
	boxAt    time.Time
	sent     []byte // last status sent (plaintext), to skip unchanged ones
	sentAt   time.Time
	statusAt time.Time
	final    bool

	tooBig   int64     // seq of a change too large for the relay (0: none)
	tooBigAt time.Time // when it last failed
	mu       sync.Mutex
	// peerTooBig: the peer has a change it can't push through the relay, so
	// its changes from there on come by OneDrive (or the LAN).
	peerTooBig int64
	backoff    time.Time // no calls before this (after a 401 or 429)
	downSince  time.Time
	lastErr    map[string]string
}

// errUnreachable wraps a relay failure that means the relay could not be
// reached or refused us (as opposed to bad data from a reachable relay).
type errUnreachable struct{ err error }

func (e errUnreachable) Error() string { return e.err.Error() }
func (e errUnreachable) Unwrap() error { return e.err }

func (c *Config) relayDefaults() {
	if c.RelayFailoverSec == 0 {
		c.RelayFailoverSec = 60
	}
	if c.RelayWaitSec == 0 {
		c.RelayWaitSec = 25
	}
}

func (n *Node) initRelay() error {
	n.cfg.relayDefaults()
	if n.cfg.RelayURL == "" {
		return nil
	}
	c, err := relay.NewClient(n.cfg.RelayURL, n.cfg.Key, n.cfg.Node)
	if err != nil {
		return err
	}
	n.Engine(func(e *rt.DB) error { c.Epoch = c.Keys.Epoch(e.SeedTag()); return nil })
	n.rl = &relayState{c: c, wake: make(chan struct{}, 1), lastErr: map[string]string{}}
	return nil
}

func (n *Node) relayUp() {
	r := n.rl
	r.mu.Lock()
	was := r.downSince
	r.downSince = time.Time{}
	r.mu.Unlock()
	if !was.IsZero() {
		n.log.Printf("relay reachable again after %v", n.Now().Sub(was).Round(time.Second))
		n.Engine(func(e *rt.DB) error { return e.SetMeta("relay_down_since", "") })
	}
	n.setStatus(func(s *Status) { s.RelayDownSince = time.Time{} })
}

func (n *Node) relayDown(err error) {
	r := n.rl
	r.mu.Lock()
	first := r.downSince.IsZero()
	if first {
		r.downSince = n.Now()
	}
	since := r.downSince
	r.mu.Unlock()
	if errors.Is(err, relay.ErrAuth) || errors.Is(err, relay.ErrBusy) {
		r.mu.Lock()
		r.backoff = n.Now().Add(30 * time.Second)
		r.mu.Unlock()
	}
	if first {
		n.log.Printf("relay unreachable: %v (OneDrive after %ds)", err, n.cfg.RelayFailoverSec)
		// `arsync-rt status` reads pos.db: an outage must show there too.
		n.Engine(func(e *rt.DB) error { return e.SetMeta("relay_down_since", since.Format(time.RFC3339)) })
	}
	n.setStatus(func(s *Status) { s.RelayDownSince = since })
}

// relayFailedOver: the relay has been unreachable for RelayFailoverSec.
func (n *Node) relayFailedOver() bool {
	r := n.rl
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.downSince.IsZero() && n.Now().Sub(r.downSince) >= time.Duration(n.cfg.RelayFailoverSec)*time.Second
}

// logOnce logs an error only when it differs from the last one of its kind.
func (n *Node) logOnce(kind string, err error) {
	r := n.rl
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	r.mu.Lock()
	same := r.lastErr[kind] == msg
	r.lastErr[kind] = msg
	r.mu.Unlock()
	if !same && err != nil {
		n.log.Printf("relay %s: %v", kind, err)
	}
}

var errBackoff = errors.New("waiting 30 s after the relay refused us")

// backingOff: a 401 or 429 came back less than 30 s ago; don't hammer.
func (n *Node) backingOff() bool {
	r := n.rl
	r.mu.Lock()
	defer r.mu.Unlock()
	return n.Now().Before(r.backoff)
}

func (n *Node) relayCall(err error) error {
	if err == nil {
		n.relayUp()
		return nil
	}
	n.relayDown(err)
	return errUnreachable{err}
}

func (n *Node) lastApplied() int64 {
	var last int64
	n.Engine(func(e *rt.DB) error { var err error; last, err = e.LastSeq(n.cfg.Peer); return err })
	return last
}

// raiseAck records how far the peer has applied this laptop's changes, from an
// authenticated source only (the peer's sealed status). Only moves forward.
func (n *Node) raiseAck(applied int64) {
	n.Engine(func(e *rt.DB) error {
		v, _ := e.GetMeta("ack." + n.cfg.Peer)
		cur, _ := strconv.ParseInt(v, 10, 64)
		if applied > cur {
			return e.SetMeta("ack."+n.cfg.Peer, strconv.FormatInt(applied, 10))
		}
		return nil
	})
}

// notePeerRemote records a peer status that came by the relay or OneDrive.
// Those can lag what already arrived by another route (the LAN, or segments
// pushed just before the status), so a MaxSeq below what was applied here is
// taken as stale, not as a restored database: that check needs the live
// answer over the LAN, and the restored laptop also catches itself
// (selfRewound). A stale status never replaces a newer one.
func (n *Node) notePeerRemote(h hello) {
	if h.Node != n.cfg.Peer {
		return
	}
	if !h.Killed && h.MaxSeq < n.lastApplied() {
		return
	}
	n.peer = h
}

// relayPull applies everything new in the peer's relay outbox.
func (n *Node) relayPull(ctx context.Context) (int, error) {
	r := n.rl
	total := 0
	if n.backingOff() {
		return 0, errUnreachable{errBackoff}
	}
	for page := 0; page < 10000; page++ {
		last := n.lastApplied()
		in, err := r.c.Inbox(ctx, last)
		if err := n.relayCall(err); err != nil {
			return total, err
		}
		if page == 0 && len(in.Status) > 0 {
			raw, err := r.c.Keys.Open(n.cfg.Peer, "status", 0, 0, in.Status)
			if err != nil {
				return total, fmt.Errorf("peer status: %w", err)
			}
			var af relayStatusMsg
			if err := json.Unmarshal(raw, &af); err != nil {
				return total, fmt.Errorf("peer status: %w", err)
			}
			if af.Hello.Node != n.cfg.Peer {
				return total, fmt.Errorf("peer status is from %q", af.Hello.Node)
			}
			// The epoch already separates seedings; a status from another seed
			// would also fail every segment with ErrMismatch.
			var seed string
			n.Engine(func(e *rt.DB) error { seed = e.SeedTag(); return nil })
			if af.Hello.Seed == seed {
				n.notePeerRemote(af.Hello)
				n.raiseAck(af.Applied)
				r.mu.Lock()
				r.peerTooBig = af.TooBig
				r.mu.Unlock()
			}
		}
		for _, s := range in.Segs {
			if s.To <= last {
				continue
			}
			if s.From > last+1 {
				return total, fmt.Errorf("relay is missing %s's changes %d..%d (the other laptop resends them)", n.cfg.Peer, last+1, s.From-1)
			}
			raw, err := r.c.Keys.Open(n.cfg.Peer, "seg", s.From, s.To, s.Data)
			if err != nil {
				return total, fmt.Errorf("segment %d..%d: %w", s.From, s.To, err)
			}
			var b rt.Batch
			if err := json.Unmarshal(raw, &b); err != nil {
				return total, err
			}
			if b.Origin != n.cfg.Peer || b.From != s.From || b.To != s.To {
				return total, fmt.Errorf("segment %d..%d does not match its contents", s.From, s.To)
			}
			a, err := n.apply(&b)
			total += a
			if err != nil {
				return total, err
			}
			last = b.To
			n.setStatus(func(st *Status) { st.PeerLastSeq = b.To })
		}
		if !in.More {
			break
		}
	}
	return total, nil
}

// RelayPush sends this laptop's settled changes and its status to the relay.
// The cursor is recomputed from the relay's own listing and the peer's
// authenticated ack, so a wiped relay, expired segments or a half-done push
// are resent rather than lost.
func (n *Node) RelayPush(ctx context.Context) error {
	r := n.rl
	if r == nil {
		return nil
	}
	r.pushMu.Lock()
	defer r.pushMu.Unlock()
	if r.final || n.Status().Killed || n.selfRewound() {
		return nil // a restored pos.db would resend seqs the peer already has
	}
	if n.backingOff() {
		return errBackoff
	}
	now := n.Now()
	if r.boxAt.IsZero() || now.Sub(r.boxAt) > 30*time.Second {
		st, err := r.c.Outbox(ctx)
		if err := n.relayCall(err); err != nil {
			return err
		}
		r.box, r.boxAt = st, now
	}
	var ack int64
	n.Engine(func(e *rt.DB) error {
		v, _ := e.GetMeta("ack." + n.cfg.Peer)
		ack, _ = strconv.ParseInt(v, 10, 64)
		return nil
	})
	// The relay's plaintext PeerAck only picks where to resend from (it drops
	// pushes at or below it anyway); it never feeds ack.<peer>, which drives
	// pruning and the rewound check.
	cursor := max(ack, r.box.PeerAck)
	if r.box.Count > 0 && r.box.MinFrom <= cursor+1 && r.box.Held > cursor {
		cursor = r.box.Held
	}
	if r.tooBig == cursor+1 && now.Sub(r.tooBigAt) < 10*time.Minute {
		return n.relayStatus(ctx, false) // don't re-upload it every 250 ms
	}
	if r.tooBig != 0 && r.tooBig <= cursor {
		r.tooBig = 0 // the peer got it another way
	}
	page := n.cfg.PageSize
	for i := 0; i < 1000; i++ {
		var b *rt.Batch
		err := n.Engine(func(e *rt.DB) error {
			var err error
			b, err = e.ExtractSettled(cursor, page, n.cfg.SettleMs)
			return err
		})
		if err != nil {
			return err
		}
		if b.To <= cursor {
			break
		}
		body, _ := json.Marshal(b)
		sealed, err := r.c.Keys.Seal(n.cfg.Node, "seg", b.From, b.To, body)
		if err != nil {
			return err
		}
		st, err := r.c.Push(ctx, b.From, b.To, sealed)
		if errors.Is(err, relay.ErrTooLarge) && page > 1 {
			page /= 2
			continue
		}
		if errors.Is(err, relay.ErrTooLarge) {
			// One change alone is over the relay's limit (a huge image). Don't
			// re-upload it every 250 ms; it still travels by LAN or OneDrive.
			if r.tooBig != b.From {
				n.log.Printf("relay: change %d is over the relay's size limit; it goes by LAN or OneDrive", b.From)
			}
			r.tooBig, r.tooBigAt = b.From, now
			r.statusAt = time.Time{} // tell the peer now
			n.relayStatus(ctx, false)
			return nil
		}
		if err := n.relayCall(err); err != nil {
			r.boxAt = time.Time{} // re-list before the next try
			return err
		}
		r.box, r.boxAt = st, n.Now()
		cursor = b.To
	}
	return n.relayStatus(ctx, false)
}

// relayStatus sends the sealed status when it changed (or once a minute).
// Caller holds pushMu.
func (n *Node) relayStatus(ctx context.Context, final bool) error {
	r := n.rl
	now := n.Now()
	if !final && now.Sub(r.statusAt) < time.Second {
		return nil
	}
	r.statusAt = now
	var af relayStatusMsg
	af.TooBig = r.tooBig
	if final {
		af.ackFile = ackFile{Node: n.cfg.Node, Applied: n.peer.MaxSeq, Hello: *n.final}
	} else {
		n.Engine(func(e *rt.DB) error {
			last, _ := e.LastSeq(n.cfg.Peer)
			af.ackFile = ackFile{Node: n.cfg.Node, Applied: last, Hello: n.helloLocked(e)}
			return nil
		})
	}
	raw, _ := json.Marshal(af)
	if bytes.Equal(raw, r.sent) && now.Sub(r.sentAt) < time.Minute {
		return nil
	}
	sealed, err := r.c.Keys.Seal(n.cfg.Node, "status", 0, 0, raw)
	if err != nil {
		return err
	}
	if err := n.relayCall(r.c.PutStatus(ctx, sealed)); err != nil {
		return err
	}
	r.sent, r.sentAt = raw, now
	return nil
}

// relayFinal leaves the kill switch's final state on the relay for the peer.
func (n *Node) relayFinal() {
	r := n.rl
	if r == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r.pushMu.Lock()
	defer r.pushMu.Unlock()
	r.final = true
	if err := n.relayStatus(ctx, true); err != nil {
		n.log.Printf("relay: final status: %v", err)
	}
}

// relayStatusMsg is the sealed status: the OneDrive ack file's facts, plus
// a change this laptop can't get through the relay.
type relayStatusMsg struct {
	ackFile
	TooBig int64 `json:"tooBig,omitempty"`
}

// peerNeedsShare: the peer flagged a change too large for the relay that
// hasn't been applied here yet, so OneDrive is read even with the relay up.
func (n *Node) peerNeedsShare() bool {
	r := n.rl
	r.mu.Lock()
	tb := r.peerTooBig
	r.mu.Unlock()
	return tb > 0 && tb > n.lastApplied()
}

// relayStep pushes from the main loop (tests drive Step without Run).
func (n *Node) relayStep(ctx context.Context) {
	if n.rl != nil {
		n.logOnce("push", n.RelayPush(ctx))
	}
}

// startRelay runs the push loop and the long-poll watcher. The watcher only
// wakes the main loop; fetching and applying stay in Step.
func (n *Node) startRelay(ctx context.Context) <-chan struct{} {
	r := n.rl
	if r == nil {
		return nil
	}
	go func() {
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				n.logOnce("push", n.RelayPush(ctx))
			}
		}
	}()
	go func() {
		var prev int64 = -1
		for ctx.Err() == nil {
			if n.Status().Killed {
				return
			}
			last := n.lastApplied()
			ready, err := r.c.Wait(ctx, last, time.Duration(n.cfg.RelayWaitSec)*time.Second)
			if err != nil {
				sleepCtx(ctx, 5*time.Second)
				continue
			}
			if ready {
				select {
				case r.wake <- struct{}{}:
				default:
				}
				if last == prev {
					// Not applied yet (triggers off, or a stuck change): don't spin.
					sleepCtx(ctx, time.Duration(n.cfg.PollMs)*time.Millisecond)
				}
				prev = last
			}
		}
	}()
	return r.wake
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// noteRoute records which route the last successful pull used, in the status,
// the log (on change) and pos.db's meta (for `arsync-rt status`).
func (n *Node) noteRoute(via string, err error) {
	if err != nil || via == "" || via == "deferred" {
		return
	}
	prev := n.Status().Route
	if prev == via {
		return
	}
	n.setStatus(func(s *Status) { s.Route = via })
	n.log.Printf("route: %s -> %s", orNone(prev), via)
	n.Engine(func(e *rt.DB) error { return e.SetMeta("route", via) })
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
