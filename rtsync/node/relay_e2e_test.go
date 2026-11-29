package node

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/huenique/ar-sync/rtsync/relay"
)

// TestRelayEndToEnd runs two synthetic laptops (databases built from
// schema-1.52.sql, no shop data) through a deployed relay and measures how
// long a sale takes to show up on the other laptop. It needs a throwaway key
// whose relay-creds are in the relay's stores.json:
//
//	RTSYNC_RELAY_URL=https://mesh.silongstrategies.com/rtsync
//	RTSYNC_RELAY_KEY=<throwaway hex key>
//	go test ./node -run TestRelayEndToEnd -v
func TestRelayEndToEnd(t *testing.T) {
	url, key := os.Getenv("RTSYNC_RELAY_URL"), os.Getenv("RTSYNC_RELAY_KEY")
	if url == "" || key == "" {
		t.Skip("set RTSYNC_RELAY_URL and RTSYNC_RELAY_KEY to run against a deployed relay")
	}
	samples := 20
	if v, err := strconv.Atoi(os.Getenv("RTSYNC_E2E_SAMPLES")); err == nil {
		samples = v
	}
	ctx := context.Background()
	c, err := relay.NewClient(url, key, "A")
	if err != nil {
		t.Fatal(err)
	}
	var rtt []time.Duration
	for i := 0; i < samples; i++ {
		t0 := time.Now()
		if _, err := c.Outbox(ctx); err != nil {
			t.Fatal(err)
		}
		rtt = append(rtt, time.Since(t0))
	}
	t.Logf("relay round trip (authenticated GET): %s", summary(rtt))
	for _, settleMs := range []int64{1, 2000} {
		t.Run(fmt.Sprintf("settle%dms", settleMs), func(t *testing.T) {
			ab, ba := runE2E(t, url, key, settleMs, samples)
			t.Logf("settle %d ms  A->B sale visible: %s", settleMs, summary(ab))
			t.Logf("settle %d ms  B->A sale visible: %s", settleMs, summary(ba))
			t.Logf("settle %d ms  both directions:   %s", settleMs, summary(append(ab, ba...)))
		})
	}
}

func runE2E(t *testing.T, url, key string, settleMs int64, samples int) (ab, ba []time.Duration) {
	a, b := pair(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	for _, s := range []*side{a, b} {
		s.n.cfg.PeerURLs = nil
		s.n.cfg.Listen = "127.0.0.1:0"
		s.n.cfg.Key = key
		s.n.cfg.RelayURL = url
		s.n.cfg.SettleMs = settleMs
		if err := s.n.initRelay(); err != nil {
			t.Fatal(err)
		}
	}
	// Every subtest seeds the same synthetic copy, so the seed tag (and the
	// epoch) repeat: clear what the previous run left, as after a real reseed.
	if err := a.n.rl.c.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*side{a, b} {
		go func(n *Node) { n.Run(ctx); done <- struct{}{} }(s.n)
	}
	defer func() { cancel(); <-done; <-done }()
	time.Sleep(2 * time.Second) // both long-polls are open
	measure := func(from, to *side, num string) time.Duration {
		sale(t, from.aro, num, 1, 1)
		t0 := time.Now()
		q := "SELECT count(*) FROM Document WHERE Number='" + num + "'"
		for time.Since(t0) < 60*time.Second {
			if scalar(t, to.aro, q) == "1" {
				return time.Since(t0)
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s did not arrive in 60 s (A %+v, B %+v)", num, a.n.Status(), b.n.Status())
		return 0
	}
	run := fmt.Sprintf("%d-%d", settleMs, time.Now().UnixNano()%100000)
	for i := 0; i < samples/2; i++ {
		ab = append(ab, measure(a, b, fmt.Sprintf("E2E-A-%s-%02d", run, i)))
		time.Sleep(time.Duration(300+i*37%500) * time.Millisecond)
		ba = append(ba, measure(b, a, fmt.Sprintf("E2E-B-%s-%02d", run, i)))
		time.Sleep(time.Duration(300+i*53%500) * time.Millisecond)
	}
	time.Sleep(3 * time.Second) // let the last acks land
	if sa, sb := state(t, a.aro), state(t, b.aro); sa != sb {
		t.Fatalf("differ after the run:\nA %s\nB %s", sa, sb)
	}
	if a.n.Status().Route != "relay" || b.n.Status().Route != "relay" {
		t.Fatalf("routes %q %q", a.n.Status().Route, b.n.Status().Route)
	}
	return ab, ba
}

func summary(d []time.Duration) string {
	s := append([]time.Duration{}, d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	q := func(p float64) time.Duration { return s[int(p*float64(len(s)-1)+0.5)] }
	return fmt.Sprintf("n=%d min %v median %v p95 %v max %v", len(s),
		s[0].Round(time.Millisecond), q(0.5).Round(time.Millisecond), q(0.95).Round(time.Millisecond), s[len(s)-1].Round(time.Millisecond))
}
