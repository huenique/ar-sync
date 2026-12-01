package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const key1 = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
const key2 = "ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100"

func TestSealOpenAndTamper(t *testing.T) {
	k, _ := Derive(key1)
	plain := []byte(`{"origin":"A","changes":[{"t":"Product","v":{"Name":{"s":"Rebar 10mm"}}}]}`)
	sealed, err := k.Seal("A", "seg", 1, 5, plain)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("Rebar")) {
		t.Fatal("plaintext visible in envelope")
	}
	got, err := k.Open("A", "seg", 1, 5, sealed)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("round trip: %v", err)
	}
	// Every byte flipped, one at a time, must fail.
	for i := range sealed {
		bad := append([]byte{}, sealed...)
		bad[i] ^= 0x01
		if _, err := k.Open("A", "seg", 1, 5, bad); !errors.Is(err, ErrOpen) {
			t.Fatalf("flipped byte %d accepted", i)
		}
	}
	if _, err := k.Open("A", "seg", 1, 5, sealed[:len(sealed)-1]); !errors.Is(err, ErrOpen) {
		t.Fatal("truncated envelope accepted")
	}
	// Relabelling: another range, origin, kind or store.
	for _, c := range []struct {
		o, kind  string
		from, to int64
	}{{"A", "seg", 1, 6}, {"A", "seg", 2, 5}, {"B", "seg", 1, 5}, {"A", "status", 1, 5}} {
		if _, err := k.Open(c.o, c.kind, c.from, c.to, sealed); !errors.Is(err, ErrOpen) {
			t.Fatalf("relabelled envelope %+v accepted", c)
		}
	}
	other, _ := Derive(key2)
	if _, err := other.Open("A", "seg", 1, 5, sealed); !errors.Is(err, ErrOpen) {
		t.Fatal("wrong key accepted")
	}
}

func TestDerivedValuesAreSeparate(t *testing.T) {
	k, _ := Derive(key1)
	k2, _ := Derive(key1)
	if k.StoreID != k2.StoreID || k.Token("A") != k2.Token("A") {
		t.Fatal("derivation not stable")
	}
	vals := map[string]bool{k.StoreID: true, k.Token("A"): true, k.Token("B"): true, string(k.enc): true}
	if len(vals) != 4 || k.Token("A") == k.Token("B") {
		t.Fatal("derived values collide")
	}
	for v := range vals {
		if strings.Contains(v, key1) {
			t.Fatal("key leaks into a derived value")
		}
	}
	o, _ := Derive(key2)
	if o.StoreID == k.StoreID {
		t.Fatal("two keys share a store id")
	}
	if _, err := Derive("short"); err == nil {
		t.Fatal("short key accepted")
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type rig struct {
	srv  *Server
	ts   *httptest.Server
	dir  string
	cfg  string
	logs *bytes.Buffer
	clk  *clock
	a, b *Client
	keys *Keys
}

func writeConfig(t *testing.T, path string, keys ...string) {
	c := ServerConfig{Stores: map[string]map[string]string{}}
	for _, key := range keys {
		k, _ := Derive(key)
		c.Stores[k.StoreID] = map[string]string{"A": TokenHash(k.Token("A")), "B": TokenHash(k.Token("B"))}
	}
	raw, _ := json.Marshal(c)
	os.WriteFile(path, raw, 0o600)
	// make the mtime change visible to reloadConfig even within one second
	at := time.Now().Add(time.Duration(len(keys)) * time.Second)
	os.Chtimes(path, at, at)
}

func newRig(t *testing.T, opt Options) *rig {
	t.Helper()
	r := &rig{dir: t.TempDir(), logs: &bytes.Buffer{}, clk: &clock{t: time.Unix(1_800_000_000, 0)}}
	r.cfg = filepath.Join(t.TempDir(), "stores.json")
	writeConfig(t, r.cfg, key1)
	opt.Dir, opt.ConfigPath, opt.Log, opt.Now = r.dir, r.cfg, log.New(r.logs, "", 0), r.clk.now
	srv, err := NewServer(opt)
	if err != nil {
		t.Fatal(err)
	}
	r.srv = srv
	r.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(r.ts.Close)
	r.a, _ = NewClient(r.ts.URL, key1, "A")
	r.b, _ = NewClient(r.ts.URL, key1, "B")
	r.keys, _ = Derive(key1)
	return r
}

func (r *rig) push(t *testing.T, from, to int64, body string) BoxState {
	t.Helper()
	sealed, _ := r.keys.Seal("A", "seg", from, to, []byte(body))
	st, err := r.a.Push(context.Background(), from, to, sealed)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestServerAuth(t *testing.T) {
	r := newRig(t, Options{})
	ctx := context.Background()
	if _, err := r.a.Outbox(ctx); err != nil {
		t.Fatal(err)
	}
	// wrong key: unknown store
	w, _ := NewClient(r.ts.URL, key2, "A")
	if _, err := w.Outbox(ctx); !errors.Is(err, ErrAuth) {
		t.Fatalf("wrong key: %v", err)
	}
	// right store, A's token presented as B
	imp := *r.a
	imp.Node = "B"
	if _, err := imp.Outbox(ctx); !errors.Is(err, ErrAuth) {
		t.Fatalf("A's token as B: %v", err)
	}
	// right store and node, bad token
	bad := *r.a
	bad.token = strings.Repeat("0", 64)
	if _, err := bad.Outbox(ctx); !errors.Is(err, ErrAuth) {
		t.Fatalf("bad token: %v", err)
	}
	// unknown laptop name
	c, _ := NewClient(r.ts.URL, key1, "C")
	if _, err := c.Outbox(ctx); err == nil {
		t.Fatal("unknown node accepted")
	}
	// After 20 failures from one address, bad calls get 429, then one try
	// per 30 s; a good laptop behind the same address is never locked out.
	for i := 0; i < 20; i++ {
		bad.Outbox(ctx)
	}
	if _, err := bad.Outbox(ctx); !errors.Is(err, ErrBusy) {
		t.Fatalf("bad calls after many failures: %v", err)
	}
	if _, err := r.a.Outbox(ctx); err != nil {
		t.Fatalf("good laptop locked out by another's bad token: %v", err)
	}
	r.clk.add(31 * time.Second)
	if _, err := bad.Outbox(ctx); !errors.Is(err, ErrAuth) {
		t.Fatalf("one more try after 30 s: %v", err)
	}
	// health needs no auth and says nothing
	resp, _ := http.Get(r.ts.URL + "/v1/health")
	if resp.StatusCode != 200 {
		t.Fatal("health")
	}
}

func TestServerStoreForwardAckDelete(t *testing.T) {
	r := newRig(t, Options{})
	ctx := context.Background()
	r.push(t, 1, 10, "first")
	st := r.push(t, 11, 20, "second")
	if st.Held != 20 || st.MinFrom != 1 || st.Count != 2 {
		t.Fatalf("state %+v", st)
	}
	in, err := r.b.Inbox(ctx, 0)
	if err != nil || len(in.Segs) != 2 {
		t.Fatalf("inbox %v %d", err, len(in.Segs))
	}
	got, err := r.keys.Open("A", "seg", in.Segs[1].From, in.Segs[1].To, in.Segs[1].Data)
	if err != nil || string(got) != "second" {
		t.Fatalf("open: %v", err)
	}
	// B acknowledges 10: segment 1..10 is deleted, from memory and disk.
	in, _ = r.b.Inbox(ctx, 10)
	if len(in.Segs) != 1 || in.Segs[0].From != 11 {
		t.Fatalf("after ack 10: %+v", in.Segs)
	}
	files, _ := filepath.Glob(filepath.Join(r.dir, r.keys.StoreID, "A.0000000000000000", "seg-*"))
	if len(files) != 1 {
		t.Fatalf("files on disk after ack: %v", files)
	}
	// A resend of acknowledged changes is not stored again.
	if st := r.push(t, 1, 10, "first"); st.Count != 1 || st.PeerAck != 10 {
		t.Fatalf("re-push of acked: %+v", st)
	}
	// A can't read its own inbox as B's outbox: A's inbox is B's (empty).
	in, _ = r.a.Inbox(ctx, 0)
	if len(in.Segs) != 0 {
		t.Fatal("A sees its own segments as incoming")
	}
	// A restart keeps everything (ciphertext and ack) from disk.
	srv2, err := NewServer(Options{Dir: r.dir, ConfigPath: r.cfg, Now: r.clk.now})
	if err != nil {
		t.Fatal(err)
	}
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()
	b2, _ := NewClient(ts2.URL, key1, "B")
	in, _ = b2.Inbox(ctx, 10)
	if len(in.Segs) != 1 || in.Segs[0].To != 20 {
		t.Fatalf("after restart: %+v", in.Segs)
	}
	a2, _ := NewClient(ts2.URL, key1, "A")
	if st, _ := a2.Outbox(ctx); st.PeerAck != 10 || st.Held != 20 {
		t.Fatalf("state after restart: %+v", st)
	}
}

// Mailboxes are per epoch (one seeding): a new seeding sees nothing of the
// old one, and an old epoch nobody uses is cleared after the TTL.
func TestServerEpochsAreSeparate(t *testing.T) {
	r := newRig(t, Options{})
	ctx := context.Background()
	r.push(t, 1, 10, "old seeding")
	r.b.Inbox(ctx, 5) // B acked 5 in the old epoch
	ea, eb := *r.a, *r.b
	ea.Epoch, eb.Epoch = r.keys.Epoch("seed-2"), r.keys.Epoch("seed-2")
	if st, _ := ea.Outbox(ctx); st.Count != 0 || st.PeerAck != 0 {
		t.Fatalf("new epoch sees old state: %+v", st)
	}
	sealed, _ := r.keys.Seal("A", "seg", 1, 3, []byte("new"))
	if st, err := ea.Push(ctx, 1, 3, sealed); err != nil || st.Count != 1 {
		t.Fatalf("push in new epoch (old ack was 5): %+v %v", st, err)
	}
	in, _ := eb.Inbox(ctx, 0)
	if len(in.Segs) != 1 || in.Segs[0].To != 3 {
		t.Fatalf("new epoch inbox: %+v", in.Segs)
	}
	r.clk.add(15 * 24 * time.Hour)
	r.srv.Sweep()
	if d, _ := filepath.Glob(filepath.Join(r.dir, r.keys.StoreID, "*.0000000000000000")); len(d) != 0 {
		t.Fatalf("old epoch left: %v", d)
	}
	if _, err := ea.Outbox(ctx); err != nil {
		t.Fatal(err)
	}
	if err := eb.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if st, _ := ea.Outbox(ctx); st.Count != 0 {
		t.Fatalf("after reset: %+v", st)
	}
	bad := *r.a
	bad.Epoch = "not-hex"
	if _, err := bad.Outbox(ctx); err == nil {
		t.Fatal("bad epoch accepted")
	}
}

func TestServerTTLAndConfigRemoval(t *testing.T) {
	r := newRig(t, Options{TTL: 14 * 24 * time.Hour})
	ctx := context.Background()
	r.push(t, 1, 10, "old")
	r.clk.add(10 * 24 * time.Hour)
	r.push(t, 11, 20, "newer")
	r.clk.add(5 * 24 * time.Hour) // first is 15 days old, second 5
	r.srv.Sweep()
	st, _ := r.a.Outbox(ctx)
	if st.Count != 1 || st.MinFrom != 11 {
		t.Fatalf("after ttl: %+v", st)
	}
	if !strings.Contains(r.logs.String(), "expired unacknowledged") {
		t.Fatal("expiry not logged")
	}
	// Taking the store out of the config deletes its data.
	writeConfig(t, r.cfg, key2, key2) // only the other store (mtime moved on)
	r.srv.Sweep()
	if _, err := os.Stat(filepath.Join(r.dir, r.keys.StoreID)); !os.IsNotExist(err) {
		t.Fatal("removed store's data still on disk")
	}
	if _, err := r.a.Outbox(ctx); err == nil {
		t.Fatal("removed store still accepted")
	}
}

func TestServerLimits(t *testing.T) {
	r := newRig(t, Options{MaxBody: 1024, QuotaBytes: 4096, Rate: 1, Burst: 30})
	ctx := context.Background()
	big := make([]byte, 2048)
	if _, err := r.a.Push(ctx, 1, 1, big); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversize push: %v", err)
	}
	if _, err := r.a.Push(ctx, 0, 5, []byte("x")); err == nil {
		t.Fatal("from=0 accepted")
	}
	if _, err := r.a.Push(ctx, 9, 5, []byte("x")); err == nil {
		t.Fatal("to<from accepted")
	}
	for i := int64(1); i <= 4; i++ {
		r.a.Push(ctx, i, i, make([]byte, 1000))
	}
	if _, err := r.a.Push(ctx, 5, 5, make([]byte, 1000)); err == nil || !strings.Contains(err.Error(), "507") {
		t.Fatalf("quota: %v", err)
	}
	// burst of 30, then 1/s
	var limited bool
	for i := 0; i < 40; i++ {
		if _, err := r.b.Outbox(ctx); errors.Is(err, ErrBusy) {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("no rate limit")
	}
}

func TestServerWait(t *testing.T) {
	r := newRig(t, Options{})
	ctx := context.Background()
	done := make(chan time.Duration)
	go func() {
		t0 := time.Now()
		ready, err := r.b.Wait(ctx, 0, 10*time.Second)
		if err != nil || !ready {
			t.Errorf("wait: %v %v", ready, err)
		}
		done <- time.Since(t0)
	}()
	time.Sleep(200 * time.Millisecond)
	r.push(t, 1, 3, "x")
	if d := <-done; d > 3*time.Second {
		t.Fatalf("wait returned after %v", d)
	}
	ready, err := r.b.Wait(ctx, 3, 1*time.Second)
	if err != nil || ready {
		t.Fatalf("nothing new: ready=%v err=%v", ready, err)
	}
}

// The relay's disk and log never carry plaintext or tokens.
func TestServerStoresAndLogsNoPlaintext(t *testing.T) {
	r := newRig(t, Options{})
	ctx := context.Background()
	secret := `{"Name":"Rebar 10mm","Customer":"Juan Dela Cruz"}`
	r.push(t, 1, 1, secret)
	sealed, _ := r.keys.Seal("A", "status", 0, 0, []byte(`{"hello":"Juan Dela Cruz"}`))
	if err := r.a.PutStatus(ctx, sealed); err != nil {
		t.Fatal(err)
	}
	r.b.Inbox(ctx, 0)
	filepath.Walk(r.dir, func(p string, info os.FileInfo, err error) error {
		if info.IsDir() {
			return nil
		}
		raw, _ := os.ReadFile(p)
		for _, needle := range []string{"Rebar", "Juan", key1, r.a.token} {
			if bytes.Contains(raw, []byte(needle)) {
				t.Errorf("%s holds %q", p, needle)
			}
		}
		return nil
	})
	for _, needle := range []string{"Rebar", "Juan", key1, r.a.token, r.keys.StoreID} {
		if strings.Contains(r.logs.String(), needle) {
			t.Errorf("log holds %q:\n%s", needle, r.logs.String())
		}
	}
}
