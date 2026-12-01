package relay

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ServerConfig is the relay's list of stores. It holds no keys: only each
// laptop's sha256(token), printed by `arsync-rt relay-creds`.
type ServerConfig struct {
	Stores map[string]map[string]string `json:"stores"` // store id -> node -> sha256(token) hex
}

// Options tune the relay server. Zero values take the defaults.
type Options struct {
	Dir        string        // where ciphertext is kept (a docker volume)
	ConfigPath string        // ServerConfig JSON; re-read when it changes
	TTL        time.Duration // unacknowledged segments older than this are deleted (default 14 days)
	MaxBody    int64         // largest push (default 32 MiB)
	QuotaBytes int64         // per store (default 512 MiB)
	QuotaSegs  int           // per store (default 100000)
	Rate       float64       // requests per second per laptop (default 20)
	Burst      int           // (default 60)
	MaxWait    time.Duration // longest long-poll (default 25 s)
	Log        *log.Logger
	Now        func() time.Time
}

func (o *Options) defaults() {
	if o.TTL == 0 {
		o.TTL = 14 * 24 * time.Hour
	}
	if o.MaxBody == 0 {
		o.MaxBody = 32 << 20 // Product and ProductGroup carry an Image blob
	}
	if o.QuotaBytes == 0 {
		o.QuotaBytes = 512 << 20
	}
	if o.QuotaSegs == 0 {
		o.QuotaSegs = 100000
	}
	if o.Rate == 0 {
		o.Rate = 20
	}
	if o.Burst == 0 {
		o.Burst = 60
	}
	if o.MaxWait == 0 {
		o.MaxWait = 25 * time.Second
	}
	if o.Log == nil {
		o.Log = log.New(io.Discard, "", 0)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

type seg struct {
	from, to int64
	size     int64
	at       time.Time
}

func (s seg) file() string { return fmt.Sprintf("seg-%012d-%012d.bin", s.from, s.to) }

// box is one laptop's outbox: its sealed segments, how far its peer has
// applied them, and its latest sealed status.
type box struct {
	touched time.Time
	segs    []seg
	ack     int64 // the peer's applied seq for this outbox (plaintext; only used to delete)
}

type store struct {
	boxes  map[string]*box // by node + "." + epoch
	notify chan struct{}   // closed and replaced on every push
}

// Server is the relay. It never decrypts anything and logs no payloads.
type Server struct {
	opt     Options
	mu      sync.Mutex
	cfg     ServerConfig
	cfgMod  time.Time
	stores  map[string]*store
	buckets map[string]*bucket
	fails   map[string]*bucket
	waiting map[string]int
}

var idRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
var nodeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
var epochRe = regexp.MustCompile(`^[0-9a-f]{16}$`)
var boxRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}\.[0-9a-f]{16}$`)
var segRe = regexp.MustCompile(`^seg-(\d{12})-(\d{12})\.bin$`)

// NewServer loads the config and whatever ciphertext is already on disk.
func NewServer(opt Options) (*Server, error) {
	opt.defaults()
	if opt.Dir == "" {
		return nil, errors.New("relay: no data dir")
	}
	if err := os.MkdirAll(opt.Dir, 0o700); err != nil {
		return nil, err
	}
	s := &Server{opt: opt, stores: map[string]*store{}, buckets: map[string]*bucket{}, fails: map[string]*bucket{}, waiting: map[string]int{}}
	if err := s.reloadConfig(); err != nil {
		return nil, err
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Server) reloadConfig() error {
	if s.opt.ConfigPath == "" {
		return errors.New("relay: no config path")
	}
	st, err := os.Stat(s.opt.ConfigPath)
	if err != nil {
		return err
	}
	if st.ModTime().Equal(s.cfgMod) {
		return nil
	}
	raw, err := os.ReadFile(s.opt.ConfigPath)
	if err != nil {
		return err
	}
	var c ServerConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("relay config: %w", err)
	}
	for id, nodes := range c.Stores {
		if !idRe.MatchString(id) {
			return fmt.Errorf("relay config: bad store id %q", id)
		}
		if len(nodes) != 2 {
			return fmt.Errorf("relay config: store %s must list exactly two laptops", id[:8])
		}
		for n := range nodes {
			if !nodeRe.MatchString(n) {
				return fmt.Errorf("relay config: bad node name %q", n)
			}
		}
	}
	s.mu.Lock()
	s.cfg, s.cfgMod = c, st.ModTime()
	s.mu.Unlock()
	s.opt.Log.Printf("config: %d store(s)", len(c.Stores))
	return nil
}

func (s *Server) load() error {
	ents, err := os.ReadDir(s.opt.Dir)
	if err != nil {
		return err
	}
	for _, se := range ents {
		if !se.IsDir() || !idRe.MatchString(se.Name()) {
			continue
		}
		st := s.storeLocked(se.Name())
		nodes, _ := os.ReadDir(filepath.Join(s.opt.Dir, se.Name()))
		for _, ne := range nodes {
			if !ne.IsDir() || !boxRe.MatchString(ne.Name()) {
				continue
			}
			b := &box{touched: s.opt.Now()}
			st.boxes[ne.Name()] = b
			dir := filepath.Join(s.opt.Dir, se.Name(), ne.Name())
			if raw, err := os.ReadFile(filepath.Join(dir, "ack")); err == nil {
				b.ack, _ = strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
			}
			files, _ := os.ReadDir(dir)
			for _, f := range files {
				m := segRe.FindStringSubmatch(f.Name())
				if m == nil {
					continue
				}
				info, err := f.Info()
				if err != nil {
					continue
				}
				from, _ := strconv.ParseInt(m[1], 10, 64)
				to, _ := strconv.ParseInt(m[2], 10, 64)
				b.segs = append(b.segs, seg{from, to, info.Size(), info.ModTime()})
			}
			sortSegs(b.segs)
		}
	}
	return nil
}

func sortSegs(v []seg) {
	sort.Slice(v, func(i, j int) bool {
		if v[i].from != v[j].from {
			return v[i].from < v[j].from
		}
		return v[i].to < v[j].to
	})
}

func (s *Server) storeLocked(id string) *store {
	st := s.stores[id]
	if st == nil {
		st = &store{boxes: map[string]*box{}, notify: make(chan struct{})}
		s.stores[id] = st
	}
	return st
}

// box returns a mailbox, marking it used.
func (s *Server) box(st *store, key string) *box {
	b := st.boxes[key]
	if b == nil {
		b = &box{}
		st.boxes[key] = b
	}
	b.touched = s.opt.Now()
	return b
}

func (s *Server) dir(id, box string) string { return filepath.Join(s.opt.Dir, id, box) }

// ---------------------------------------------------------------- limits

type bucket struct {
	tokens float64
	last   time.Time
}

func (b *bucket) take(now time.Time, rate float64, burst int) bool {
	if b.last.IsZero() {
		b.tokens = float64(burst)
	} else {
		b.tokens += now.Sub(b.last).Seconds() * rate
		if b.tokens > float64(burst) {
			b.tokens = float64(burst)
		}
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	// nginx on the host reaches the container from the docker bridge, so a
	// loopback or private peer is the proxy and X-Real-IP is the client.
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
		if x := r.Header.Get("X-Real-IP"); x != "" {
			return x
		}
	}
	return host
}

// ---------------------------------------------------------------- auth

// caller: box and peerBox are the node's and its peer's mailbox in the
// caller's epoch.
type caller struct{ store, node, peer, box, peerBox string }

var errAuth = errors.New("not authorized")

func (s *Server) auth(r *http.Request) (caller, error) {
	id, node := r.Header.Get("X-RT-Store"), r.Header.Get("X-RT-Node")
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	defer s.mu.Unlock()
	nodes := s.cfg.Stores[id]
	want, known := nodes[node]
	if !ok || !known || subtle.ConstantTimeCompare([]byte(TokenHash(tok)), []byte(want)) != 1 {
		// Only bad attempts count against an address: both laptops can sit
		// behind one NAT, and a misconfigured one must not lock out the other.
		// Tokens are 256-bit, so this is about noise, not guessing.
		ip := clientIP(r)
		fb := s.fails[ip]
		if fb == nil {
			fb = &bucket{}
			s.fails[ip] = fb
		}
		if !fb.take(s.opt.Now(), 20.0/600, 20) { // 20 bad tries, then one per 30 s
			return caller{}, errTooMany
		}
		return caller{}, errAuth
	}
	ep := r.Header.Get("X-RT-Epoch")
	if ep == "" {
		ep = "0000000000000000"
	}
	if !epochRe.MatchString(ep) {
		return caller{}, errAuth
	}
	c := caller{store: id, node: node}
	for n := range nodes {
		if n != node {
			c.peer = n
		}
	}
	c.box, c.peerBox = node+"."+ep, c.peer+"."+ep
	k := id + "/" + node
	b := s.buckets[k]
	if b == nil {
		b = &bucket{}
		s.buckets[k] = b
	}
	if !b.take(s.opt.Now(), s.opt.Rate, s.opt.Burst) {
		return caller{}, errTooMany
	}
	return c, nil
}

var errTooMany = errors.New("too many requests")

// ---------------------------------------------------------------- http

// SegInfo is a segment as listed by the relay.
type SegInfo struct {
	From int64  `json:"from"`
	To   int64  `json:"to"`
	Data []byte `json:"data,omitempty"`
}

// BoxState describes one outbox.
type BoxState struct {
	Held    int64 `json:"held"`    // highest seq held (0: none)
	MinFrom int64 `json:"minFrom"` // lowest seq held (0: none)
	Count   int   `json:"count"`
	PeerAck int64 `json:"peerAck"` // plaintext ack from the peer (untrusted hint)
}

// Inbox is what a laptop gets from its peer's outbox.
type Inbox struct {
	Segs   []SegInfo `json:"segs"`
	Status []byte    `json:"status,omitempty"` // peer's sealed status
	More   bool      `json:"more"`
}

func (b *box) state() BoxState {
	st := BoxState{Count: len(b.segs), PeerAck: b.ack}
	for i, sg := range b.segs {
		if i == 0 || sg.from < st.MinFrom {
			st.MinFrom = sg.from
		}
		if sg.to > st.Held {
			st.Held = sg.to
		}
	}
	return st
}

// Handler serves the relay API under /v1/.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("PUT /v1/seg", s.authed(s.putSeg))
	mux.HandleFunc("GET /v1/outbox", s.authed(s.getOutbox))
	mux.HandleFunc("GET /v1/inbox", s.authed(s.getInbox))
	mux.HandleFunc("PUT /v1/status", s.authed(s.putStatus))
	mux.HandleFunc("GET /v1/wait", s.authed(s.wait))
	mux.HandleFunc("DELETE /v1/epoch", s.authed(s.resetEpoch))
	return mux
}

func (s *Server) authed(h func(http.ResponseWriter, *http.Request, caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := s.auth(r)
		if err != nil {
			code := http.StatusUnauthorized
			if err == errTooMany {
				code = http.StatusTooManyRequests
			}
			s.opt.Log.Printf("%s %s from %s: %d", r.Method, r.URL.Path, clientIP(r), code)
			http.Error(w, err.Error(), code)
			return
		}
		h(w, r, c)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func short(id string) string { return id[:8] }

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *Server) putSeg(w http.ResponseWriter, r *http.Request, c caller) {
	from, err1 := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
	to, err2 := strconv.ParseInt(r.URL.Query().Get("to"), 10, 64)
	if err1 != nil || err2 != nil || from < 1 || to < from || to > 999999999999 {
		http.Error(w, "bad seq range", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.opt.MaxBody))
	if err != nil {
		http.Error(w, "segment too large", http.StatusRequestEntityTooLarge)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.storeLocked(c.store)
	b := s.box(st, c.box)
	if to <= b.ack {
		writeJSON(w, b.state()) // the peer already has it
		return
	}
	var used int64
	n := 0
	for _, bx := range st.boxes {
		for _, sg := range bx.segs {
			used += sg.size
			n++
		}
	}
	if used+int64(len(body)) > s.opt.QuotaBytes || n+1 > s.opt.QuotaSegs {
		s.opt.Log.Printf("store %s: quota full (%d bytes, %d segs)", short(c.store), used, n)
		http.Error(w, "store quota full", http.StatusInsufficientStorage)
		return
	}
	dir := s.dir(c.store, c.box)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	sg := seg{from, to, int64(len(body)), s.opt.Now()}
	if err := writeFileAtomic(filepath.Join(dir, sg.file()), body); err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	os.Chtimes(filepath.Join(dir, sg.file()), sg.at, sg.at)
	replaced := false
	for i := range b.segs {
		if b.segs[i].from == from && b.segs[i].to == to {
			b.segs[i], replaced = sg, true
		}
	}
	if !replaced {
		b.segs = append(b.segs, sg)
		sortSegs(b.segs)
	}
	close(st.notify)
	st.notify = make(chan struct{})
	s.opt.Log.Printf("store %s: %s pushed %d..%d (%d bytes)", short(c.store), c.node, from, to, len(body))
	writeJSON(w, b.state())
}

func (s *Server) getOutbox(w http.ResponseWriter, r *http.Request, c caller) {
	s.mu.Lock()
	st := s.box(s.storeLocked(c.store), c.box).state()
	s.mu.Unlock()
	writeJSON(w, st)
}

// getInbox returns the peer's segments past `after`. Asking for after=N says
// this laptop has applied the peer's changes up to N, so those are deleted.
func (s *Server) getInbox(w http.ResponseWriter, r *http.Request, c caller) {
	after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if err != nil || after < 0 {
		http.Error(w, "bad after", http.StatusBadRequest)
		return
	}
	limit := s.opt.MaxBody
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.storeLocked(c.store)
	b := s.box(st, c.peerBox)
	s.box(st, c.box) // the caller's own box is in use too
	dir := s.dir(c.store, c.peerBox)
	if after > b.ack {
		b.ack = after
		os.MkdirAll(dir, 0o700)
		writeFileAtomic(filepath.Join(dir, "ack"), []byte(strconv.FormatInt(after, 10)))
	}
	keep := b.segs[:0]
	dropped := 0
	for _, sg := range b.segs {
		if sg.to <= b.ack {
			os.Remove(filepath.Join(dir, sg.file()))
			dropped++
			continue
		}
		keep = append(keep, sg)
	}
	b.segs = keep
	if dropped > 0 {
		s.opt.Log.Printf("store %s: %s acked %s's changes to %d, %d segment(s) deleted", short(c.store), c.node, c.peer, b.ack, dropped)
	}
	var out Inbox
	var size int64
	for _, sg := range b.segs {
		if sg.to <= after {
			continue
		}
		if len(out.Segs) > 0 && size+sg.size > limit {
			out.More = true
			break
		}
		data, err := os.ReadFile(filepath.Join(dir, sg.file()))
		if err != nil {
			continue
		}
		size += sg.size
		out.Segs = append(out.Segs, SegInfo{From: sg.from, To: sg.to, Data: data})
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "status.bin")); err == nil {
		out.Status = raw
	}
	writeJSON(w, out)
}

func (s *Server) putStatus(w http.ResponseWriter, r *http.Request, c caller) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		http.Error(w, "status too large", http.StatusRequestEntityTooLarge)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.box(s.storeLocked(c.store), c.box)
	dir := s.dir(c.store, c.box)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	if err := writeFileAtomic(filepath.Join(dir, "status.bin"), body); err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// resetEpoch deletes both laptops' mailboxes in the caller's epoch. Used once
// after both laptops are seeded again with an unchanged seed tag.
func (s *Server) resetEpoch(w http.ResponseWriter, r *http.Request, c caller) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.storeLocked(c.store)
	for _, k := range []string{c.box, c.peerBox} {
		os.RemoveAll(s.dir(c.store, k))
		delete(st.boxes, k)
	}
	s.opt.Log.Printf("store %s: %s reset its epoch", short(c.store), c.node)
	w.WriteHeader(http.StatusNoContent)
}

// wait returns as soon as the peer's outbox holds something past `after`, or
// after `timeout` seconds (capped at MaxWait).
func (s *Server) wait(w http.ResponseWriter, r *http.Request, c caller) {
	after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if err != nil || after < 0 {
		http.Error(w, "bad after", http.StatusBadRequest)
		return
	}
	d := s.opt.MaxWait
	if t, err := strconv.Atoi(r.URL.Query().Get("timeout")); err == nil && t >= 0 && time.Duration(t)*time.Second < d {
		d = time.Duration(t) * time.Second
	}
	k := c.store + "/" + c.node
	s.mu.Lock()
	if s.waiting[k] >= 2 {
		s.mu.Unlock()
		http.Error(w, "too many waits", http.StatusTooManyRequests)
		return
	}
	s.waiting[k]++
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.waiting[k]--; s.mu.Unlock() }()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		s.mu.Lock()
		st := s.storeLocked(c.store)
		ready := s.box(st, c.peerBox).state().Held > after
		ch := st.notify
		s.mu.Unlock()
		if ready {
			writeJSON(w, map[string]bool{"ready": true})
			return
		}
		select {
		case <-ch:
		case <-timer.C:
			writeJSON(w, map[string]bool{"ready": false})
			return
		case <-r.Context().Done():
			return
		}
	}
}

// ---------------------------------------------------------------- janitor

// Sweep deletes segments past the TTL and the data of stores no longer in
// the config. Run calls it every minute.
func (s *Server) Sweep() {
	if err := s.reloadConfig(); err != nil {
		s.opt.Log.Printf("config: %v (keeping the old one)", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := s.opt.Now().Add(-s.opt.TTL)
	for id, st := range s.stores {
		if _, ok := s.cfg.Stores[id]; !ok {
			os.RemoveAll(filepath.Join(s.opt.Dir, id))
			delete(s.stores, id)
			s.opt.Log.Printf("store %s: removed from config, data deleted", short(id))
			continue
		}
		for node, b := range st.boxes {
			keep := b.segs[:0]
			n := 0
			for _, sg := range b.segs {
				if sg.at.Before(cut) {
					os.Remove(filepath.Join(s.dir(id, node), sg.file()))
					n++
					continue
				}
				keep = append(keep, sg)
			}
			b.segs = keep
			if n > 0 {
				s.opt.Log.Printf("store %s: %d of %s's segment(s) expired unacknowledged", short(id), n, node)
			}
			if len(b.segs) == 0 && b.touched.Before(cut) {
				// an old seeding nobody uses any more: drop its ack and status
				os.RemoveAll(s.dir(id, node))
				delete(st.boxes, node)
			}
		}
	}
	for ip, b := range s.fails {
		if s.opt.Now().Sub(b.last) > time.Hour {
			delete(s.fails, ip)
		}
	}
}

// Run serves on addr until ctx ends.
func (s *Server) Run(ctx context.Context, addr string) error {
	srv := &http.Server{Addr: addr, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 60 * time.Second, WriteTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				srv.Close()
				return
			case <-t.C:
				s.Sweep()
			}
		}
	}()
	s.opt.Log.Printf("listening on %s, data in %s, ttl %v", addr, s.opt.Dir, s.opt.TTL)
	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
