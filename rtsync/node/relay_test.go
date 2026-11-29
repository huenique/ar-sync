package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huenique/ar-sync/rtsync/relay"
	"github.com/huenique/ar-sync/rtsync/rt"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// relayRig is an in-process relay server the two test laptops reach over HTTP.
type relayRig struct {
	srv  *relay.Server
	ts   *httptest.Server
	dir  string
	cfg  string
	logs *bytes.Buffer
	down atomic.Bool
	clk  *fakeClock
	opt  relay.Options
}

func newRelayRig(t *testing.T, opt relay.Options, keys ...string) *relayRig {
	t.Helper()
	r := &relayRig{dir: t.TempDir(), logs: &bytes.Buffer{}, clk: &fakeClock{t: time.Now()}}
	r.cfg = filepath.Join(t.TempDir(), "stores.json")
	c := relay.ServerConfig{Stores: map[string]map[string]string{}}
	for _, key := range keys {
		k, _ := relay.Derive(key)
		c.Stores[k.StoreID] = map[string]string{"A": relay.TokenHash(k.Token("A")), "B": relay.TokenHash(k.Token("B"))}
	}
	raw, _ := json.Marshal(c)
	os.WriteFile(r.cfg, raw, 0o600)
	if opt.Now == nil {
		opt.Now = r.clk.now
	}
	opt.Dir, opt.ConfigPath, opt.Log = r.dir, r.cfg, log.New(r.logs, "", 0)
	r.opt = opt
	r.start(t)
	r.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.down.Load() {
			http.Error(w, "relay down", http.StatusBadGateway)
			return
		}
		r.srv.Handler().ServeHTTP(w, req)
	}))
	t.Cleanup(r.ts.Close)
	return r
}

// start (re)creates the server over the same data dir, or a wiped one.
func (r *relayRig) start(t *testing.T) {
	s, err := relay.NewServer(r.opt)
	if err != nil {
		t.Fatal(err)
	}
	r.srv = s
}

// relayPair: two laptops whose only route is the relay (no LAN, and a
// shared folder only when share != "").
func relayPair(t *testing.T, share string, opt relay.Options) (*side, *side, *relayRig) {
	t.Helper()
	rr := newRelayRig(t, opt, testKey)
	a, b := pair(t, share)
	for _, s := range []*side{a, b} {
		s.n.cfg.PeerURLs = nil
		s.n.cfg.RelayURL = rr.ts.URL
		if err := s.n.initRelay(); err != nil {
			t.Fatal(err)
		}
		s.n.Now = rr.clk.now
	}
	return a, b, rr
}

// push: the laptop sends what it has to the relay (status is rate limited to
// once a second, so the clock moves on first).
func push(t *testing.T, rr *relayRig, s *side) {
	t.Helper()
	rr.clk.add(2 * time.Second)
	settle()
	if err := s.n.RelayPush(context.Background()); err != nil {
		t.Fatalf("%s push: %v", s.n.cfg.Node, err)
	}
}

func pullVia(t *testing.T, s *side, want string) int {
	t.Helper()
	n, via, err := s.n.PullOnce(context.Background())
	if err != nil || via != want {
		t.Fatalf("%s pull: n=%d via=%q err=%v (want %s)", s.n.cfg.Node, n, via, err, want)
	}
	return n
}

func stock(t *testing.T, s *side, pid int) string {
	return scalar(t, s.aro, fmt.Sprintf("SELECT Quantity FROM Stock WHERE ProductId=%d", pid))
}

// The relay route both ways, and the relay holding nothing readable: no
// product name, sale number, key or token in its files or its log.
func TestRelayBothWaysRelaySeesNoPlaintext(t *testing.T) {
	a, b, rr := relayPair(t, "", relay.Options{})
	sale(t, a.aro, "SALE-ZQX-0001", 1, 2)
	sale(t, b.aro, "SALE-ZQX-0002", 2, 3)
	execSQL(t, b.aro, "UPDATE Product SET Name='Quartzite Pipe 3in', Price=160 WHERE Id=2")
	push(t, rr, a)
	push(t, rr, b)
	if pullVia(t, b, "relay") == 0 || pullVia(t, a, "relay") == 0 {
		t.Fatal("nothing applied over the relay")
	}
	if sa, sb := state(t, a.aro), state(t, b.aro); sa != sb {
		t.Fatalf("differ:\nA %s\nB %s", sa, sb)
	}
	if !strings.Contains(state(t, a.aro), "Quartzite") {
		t.Fatal("rename did not arrive")
	}
	// The route shows in the status and in pos.db for `arsync-rt status`.
	if a.n.Status().Route != "relay" {
		t.Fatalf("route %q", a.n.Status().Route)
	}
	var route string
	a.n.Engine(func(e *rt.DB) error { route, _ = e.GetMeta("route"); return nil })
	if route != "relay" {
		t.Fatalf("route meta %q", route)
	}
	// Each side's sealed status carried the ack: A knows B applied its changes.
	push(t, rr, b)
	pullVia(t, a, "relay")
	var ack string
	a.n.Engine(func(e *rt.DB) error { ack, _ = e.GetMeta("ack.B"); return nil })
	var mx int64
	a.n.Engine(func(e *rt.DB) error { mx, _ = e.LogMaxSeq(); return nil })
	if ack != fmt.Sprint(mx) {
		t.Fatalf("A's ack.B = %s, want %d", ack, mx)
	}
	k, _ := relay.Derive(testKey)
	needles := []string{"Quartzite", "SALE-ZQX", "Nail", "Rebar", testKey, k.Token("A"), k.Token("B")}
	files := 0
	filepath.Walk(rr.dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		files++
		raw, _ := os.ReadFile(p)
		for _, s := range needles {
			if bytes.Contains(raw, []byte(s)) {
				t.Errorf("relay file %s holds %q", filepath.Base(p), s)
			}
		}
		return nil
	})
	if files == 0 {
		t.Fatal("relay stored nothing")
	}
	for _, s := range append(needles, k.StoreID) {
		if strings.Contains(rr.logs.String(), s) {
			t.Errorf("relay log holds %q", s)
		}
	}
	// Acknowledged segments are gone from the relay.
	pullVia(t, b, "relay")
	pullVia(t, a, "relay")
	if segs, _ := filepath.Glob(filepath.Join(rr.dir, "*", "*", "seg-*")); len(segs) != 0 {
		t.Fatalf("%d acknowledged segments still on the relay", len(segs))
	}
}

func TestRelayWrongKeyOrForgedSegmentRejected(t *testing.T) {
	a, b, rr := relayPair(t, "", relay.Options{})
	sale(t, a.aro, "A1", 1, 1)
	push(t, rr, a)
	// B with another key: different store id and token, the relay refuses it.
	b.n.cfg.Key = "ffffffffffffffffffffffffffffffff"
	b.n.initRelay()
	if _, _, err := b.n.PullOnce(context.Background()); err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("wrong key: %v", err)
	}
	if got := scalar(t, b.aro, "SELECT count(*) FROM Document"); got != "0" {
		t.Fatalf("B received %s documents with a wrong key", got)
	}
	// A valid token but a segment sealed with another key (what a relay or
	// anyone with only the token could make) is refused by B.
	b.n.cfg.Key = testKey
	b.n.initRelay()
	forger, _ := relay.NewClient(rr.ts.URL, testKey, "A")
	forger.Epoch = b.n.rl.c.Epoch
	wrong, _ := relay.Derive("ffffffffffffffffffffffffffffffff")
	body, _ := json.Marshal(rt.Batch{Origin: "A", From: 1, To: 1})
	sealed, _ := wrong.Seal("A", "seg", 1, 1, body)
	// replace A's real segment with the forgery
	os.RemoveAll(filepath.Join(rr.dir))
	rr.start(t)
	if _, err := forger.Push(context.Background(), 1, 1, sealed); err != nil {
		t.Fatal(err)
	}
	_, _, err := b.n.PullOnce(context.Background())
	if err == nil || !strings.Contains(err.Error(), "authenticate") {
		t.Fatalf("forged segment: %v", err)
	}
	if got := scalar(t, b.aro, "SELECT count(*) FROM Document"); got != "0" {
		t.Fatal("forged segment applied")
	}
}

// Relay down: OneDrive only after RelayFailoverSec, then back to the relay,
// with every change applied exactly once.
func TestRelayDownFailsOverToOneDriveAndBack(t *testing.T) {
	share := t.TempDir()
	a, b, rr := relayPair(t, share, relay.Options{})
	sale(t, a.aro, "A1", 1, 1)
	push(t, rr, a)
	pullVia(t, b, "relay")

	rr.down.Store(true)
	sale(t, a.aro, "A2", 1, 1)
	settle()
	if err := a.n.RelayPush(context.Background()); err == nil {
		t.Fatal("push to a down relay succeeded")
	}
	if err := a.n.PublishShare(); err != nil { // the backup route stays current
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, wait := range []time.Duration{0, 30 * time.Second, 29 * time.Second} {
		rr.clk.add(wait)
		if n, via, err := b.n.PullOnce(ctx); err == nil || n != 0 || via == "share" {
			t.Fatalf("read OneDrive before the failover time: n=%d via=%s err=%v", n, via, err)
		}
	}
	if b.n.Status().RelayDownSince.IsZero() {
		t.Fatal("status does not show the relay down")
	}
	rr.clk.add(2 * time.Second) // 61 s down
	if pullVia(t, b, "share") == 0 {
		t.Fatal("nothing from OneDrive")
	}
	if b.n.Status().Route != "share" || stock(t, b, 1) != "998" {
		t.Fatalf("route %s stock %s", b.n.Status().Route, stock(t, b, 1))
	}

	rr.down.Store(false) // the relay is back
	sale(t, a.aro, "A3", 1, 1)
	push(t, rr, a) // resends A2 (the relay never got it) with A3
	pullVia(t, b, "relay")
	if b.n.Status().Route != "relay" || !b.n.Status().RelayDownSince.IsZero() {
		t.Fatalf("not back on the relay: %+v", b.n.Status())
	}
	if got := stock(t, b, 1); got != "997" {
		t.Fatalf("stock %s, want 997 (each of 3 sales once)", got)
	}
	if got := scalar(t, b.aro, "SELECT count(*) FROM Document"); got != "3" {
		t.Fatalf("%s documents, want 3", got)
	}
	// OneDrive still holds A2; reading it again changes nothing.
	if n, err := b.n.ReadShare(); err != nil || n != 0 {
		t.Fatalf("re-read share: n=%d err=%v", n, err)
	}
}

// A laptop away longer than the relay keeps segments: the relay expires them,
// the sender sees the hole and resends from what the peer really applied.
func TestRelayLongOfflineCatchUp(t *testing.T) {
	a, b, rr := relayPair(t, "", relay.Options{TTL: 14 * 24 * time.Hour, MaxBody: 24 << 10})
	day := 24 * time.Hour
	for i := 0; i < 130; i++ {
		sale(t, a.aro, fmt.Sprintf("A%03d", i), 1, 1)
	}
	push(t, rr, a)
	rr.clk.add(10 * day)
	for i := 130; i < 200; i++ {
		sale(t, a.aro, fmt.Sprintf("A%03d", i), 1, 1)
	}
	push(t, rr, a)
	rr.clk.add(5 * day) // the first push is 15 days old
	rr.srv.Sweep()
	if !strings.Contains(rr.logs.String(), "expired unacknowledged") {
		t.Fatal("nothing expired")
	}
	// B comes back first: the relay has a hole, so B can't apply yet.
	if _, _, err := b.n.PullOnce(context.Background()); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("pull over a hole: %v", err)
	}
	// A's next push notices the hole and resends from B's last applied seq.
	push(t, rr, a)
	pullVia(t, b, "relay")
	if got := stock(t, b, 1); got != "800" {
		t.Fatalf("stock %s, want 800", got)
	}
	if got := scalar(t, b.aro, "SELECT count(*) FROM Document"); got != "200" {
		t.Fatalf("%s documents, want 200", got)
	}
	// Everything expired too: the relay is empty and A resends it all.
	a2, b2, rr2 := relayPair(t, "", relay.Options{TTL: 14 * 24 * time.Hour})
	for i := 0; i < 120; i++ {
		sale(t, a2.aro, fmt.Sprintf("A%03d", i), 2, 1)
	}
	push(t, rr2, a2)
	rr2.clk.add(15 * day)
	rr2.srv.Sweep()
	push(t, rr2, a2)
	pullVia(t, b2, "relay")
	if got := stock(t, b2, 2); got != "880" {
		t.Fatalf("after full expiry: stock %s, want 880", got)
	}
}

// The same changes arriving over the relay, the LAN, OneDrive and again over
// a relay that lost its state are applied once.
func TestRelayDuplicateDeliveryAppliedOnce(t *testing.T) {
	share := t.TempDir()
	a, b, rr := relayPair(t, share, relay.Options{})
	for i := 0; i < 10; i++ {
		sale(t, a.aro, fmt.Sprintf("A%02d", i), 1, 3)
	}
	execSQL(t, a.aro, "UPDATE Product SET Price=Price+7 WHERE Id=1")
	push(t, rr, a)
	if err := a.n.PublishShare(); err != nil {
		t.Fatal(err)
	}
	pullVia(t, b, "relay")
	want := state(t, b.aro)
	ctx := context.Background()
	if n, err := b.n.pullFrom(ctx, a.srv.URL); err != nil || n != 0 {
		t.Fatalf("again over LAN: n=%d err=%v", n, err)
	}
	if n, err := b.n.ReadShare(); err != nil || n != 0 {
		t.Fatalf("again from OneDrive: n=%d err=%v", n, err)
	}
	// The relay is wiped and A forgets B's ack: A resends everything, as one
	// segment overlapping what B has, plus two new sales.
	os.RemoveAll(rr.dir)
	rr.start(t)
	a.n.Engine(func(e *rt.DB) error { return e.SetMeta("ack.B", "0") })
	a.n.rl.boxAt = time.Time{}
	sale(t, a.aro, "A10", 1, 3)
	sale(t, a.aro, "A11", 1, 3)
	push(t, rr, a)
	pullVia(t, b, "relay")
	if got := stock(t, b, 1); got != "964" {
		t.Fatalf("stock %s, want 964 (12 sales of 3, once each)", got)
	}
	if sa, sb := state(t, a.aro), state(t, b.aro); sa != sb || sb == want {
		t.Fatalf("differ:\nA %s\nB %s", sa, sb)
	}
	// And the same sealed batch straight into Apply twice.
	var batch *rt.Batch
	a.n.Engine(func(e *rt.DB) error { var err error; batch, err = e.Extract(0, 1000); return err })
	if n, err := b.n.apply(batch); err != nil || n != 0 {
		t.Fatalf("replayed batch: n=%d err=%v", n, err)
	}
	if got := stock(t, b, 1); got != "964" {
		t.Fatalf("stock after replay %s", got)
	}
}

// The kill switch drains over the relay alone (no LAN, no OneDrive).
func TestRelayKillSwitchDrains(t *testing.T) {
	a, b, rr := relayPair(t, "", relay.Options{})
	sale(t, a.aro, "A1", 1, 1)
	sale(t, b.aro, "B1", 2, 1)
	for _, s := range []*side{a, b} {
		s.n.AroniumRunning = func() bool { return false }
		os.WriteFile(KillPaths(s.n.cfg)[0], []byte("x"), 0o644)
	}
	ctx := context.Background()
	for i := 0; i < 20 && !(a.n.Status().Killed && b.n.Status().Killed); i++ {
		rr.clk.add(2 * time.Second)
		settle()
		a.n.Step(ctx)
		b.n.Step(ctx)
	}
	if !a.n.Status().Killed || !b.n.Status().Killed {
		t.Fatalf("not drained: A %+v B %+v", a.n.Status(), b.n.Status())
	}
	if stock(t, a, 2) != "999" || stock(t, b, 1) != "999" {
		t.Fatal("a change was lost in the drain")
	}
}

// A laptop whose pos.db was restored from an older copy stops itself over the
// relay too, and pushes nothing (its seqs would repeat).
func TestRelayRestoredLaptopStopsItself(t *testing.T) {
	a, b, rr := relayPair(t, "", relay.Options{})
	var seen notices
	b.n.Notify = seen.fn
	sale(t, b.aro, "B1", 1, 1)
	sale(t, b.aro, "B2", 1, 1)
	push(t, rr, b)
	pullVia(t, a, "relay")
	push(t, rr, a) // A's status says it applied B's changes
	pullVia(t, b, "relay")
	execSQL(t, b.aro, "UPDATE sqlite_sequence SET seq=1 WHERE name='_rt_log'")
	execSQL(t, b.aro, "DELETE FROM _rt_log WHERE seq > 1")
	sale(t, b.aro, "B-after-restore", 2, 1)
	settle()
	rr.clk.add(2 * time.Second)
	b.n.Step(context.Background())
	if seen.count("rewound") != 1 {
		t.Fatalf("restored laptop did not notice itself: %+v", b.n.Status())
	}
	if err := b.n.RelayPush(context.Background()); err != nil {
		t.Fatal(err)
	}
	pullVia(t, a, "relay")
	if n := scalar(t, a.aro, "SELECT count(*) FROM Document WHERE Number='B-after-restore'"); n != "0" {
		t.Fatal("restored laptop pushed repeated seqs")
	}
}

// A change too large for the relay (a big product image) is not re-uploaded
// every 250 ms; the peer is told and takes it from OneDrive, and later
// changes go by the relay again.
func TestRelayOversizeChangeGoesByOneDrive(t *testing.T) {
	share := t.TempDir()
	a, b, rr := relayPair(t, share, relay.Options{MaxBody: 8 << 10})
	execSQL(t, a.aro, "UPDATE Product SET Image=randomblob(40000) WHERE Id=1")
	push(t, rr, a)
	if a.n.rl.tooBig == 0 {
		t.Fatal("oversize change not noticed")
	}
	pushes := strings.Count(rr.logs.String(), "pushed")
	push(t, rr, a)
	if strings.Count(rr.logs.String(), "pushed") != pushes {
		t.Fatal("oversize change pushed again")
	}
	if err := a.n.PublishShare(); err != nil {
		t.Fatal(err)
	}
	pullVia(t, b, "relay") // relay up, but B reads OneDrive for it
	if got := scalar(t, b.aro, "SELECT length(Image) FROM Product WHERE Id=1"); got != "40000" {
		t.Fatalf("image length on B %s", got)
	}
	push(t, rr, b)
	pullVia(t, a, "relay") // A learns B applied it
	sale(t, a.aro, "A-after", 1, 1)
	push(t, rr, a)
	if a.n.rl.tooBig != 0 {
		t.Fatal("oversize flag not cleared")
	}
	pullVia(t, b, "relay")
	if n := scalar(t, b.aro, "SELECT count(*) FROM Document WHERE Number='A-after'"); n != "1" {
		t.Fatal("later change did not come by the relay")
	}
}

// The real loops (push ticker, long-poll watcher, wake) on the real clock.
func TestRelayRunLoops(t *testing.T) {
	rr := newRelayRig(t, relay.Options{Now: time.Now}, testKey)
	a, b := pair(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	for _, s := range []*side{a, b} {
		s.n.cfg.PeerURLs = nil
		s.n.cfg.Listen = "127.0.0.1:0"
		s.n.cfg.RelayURL = rr.ts.URL
		s.n.cfg.RelayWaitSec = 2
		if err := s.n.initRelay(); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []*side{a, b} {
		go func(n *Node) { n.Run(ctx); done <- struct{}{} }(s.n)
	}
	defer func() { cancel(); <-done; <-done }()
	sale(t, a.aro, "RUN-A", 1, 1)
	sale(t, b.aro, "RUN-B", 2, 1)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if scalar(t, b.aro, "SELECT count(*) FROM Document WHERE Number='RUN-A'") == "1" &&
			scalar(t, a.aro, "SELECT count(*) FROM Document WHERE Number='RUN-B'") == "1" {
			if a.n.Status().Route != "relay" || b.n.Status().Route != "relay" {
				t.Fatalf("routes %q %q", a.n.Status().Route, b.n.Status().Route)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("sales did not cross in 15 s: A %+v B %+v", a.n.Status(), b.n.Status())
}
