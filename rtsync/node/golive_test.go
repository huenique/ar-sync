package node

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Unattended go-live through the shared folder: the till joins while
// "Aronium" is open, the office joins once it is closed, then both sync.
func TestGoLiveUnattended(t *testing.T) {
	seed := seedFile(t)
	share := t.TempDir()
	mk := func(name string) string {
		p := filepath.Join(t.TempDir(), name+".db")
		raw, _ := os.ReadFile(seed)
		os.WriteFile(p, raw, 0o644)
		return p
	}
	pa, pb := mk("A"), mk("B")
	stamp := filepath.Join(t.TempDir(), "restore-stamp.json")
	os.WriteFile(stamp, []byte(`{"kind":"restore","fingerprint":"Document=0/0/;DocumentItem=0/0/;Payment=0/0/;Product=2/2/;Customer=1/1/","restored_at":"`+
		time.Now().Add(-time.Hour).Format(time.RFC3339)+`"}`), 0o644)
	adb, bdb := open(t, pa), open(t, pb)
	defer adb.Close()
	defer bdb.Close()
	execSQL(t, adb, "CREATE TABLE IF NOT EXISTS Counter(Name TEXT PRIMARY KEY, Value INTEGER)")
	execSQL(t, bdb, "CREATE TABLE IF NOT EXISTS Counter(Name TEXT PRIMARY KEY, Value INTEGER)")
	sale(t, adb, "26-200-000001", 1, 2)
	sale(t, bdb, "26-200-000001", 2, 3) // same Id and number as the till's
	execSQL(t, bdb, "INSERT INTO Product(Name,Code,Price) VALUES('Hinge','H',45)")

	lg := log.New(os.Stderr, "", 0)
	cfgA := Config{Node: "A", Peer: "B", DBPath: pa, Key: testKey, ShareDir: share, Role: "till"}
	cfgB := Config{Node: "B", Peer: "A", DBPath: pb, Key: testKey, ShareDir: share, Role: "office"}
	if _, err := Pack(cfgB, seed, stamp, "test"); err != nil {
		t.Fatal(err)
	}
	aroOpen := true
	ga := &GoLive{Cfg: cfgA, Log: lg, WorkDir: filepath.Join(t.TempDir(), "w"), BackupDir: t.TempDir(), Running: func() bool { return true }}
	gb := &GoLive{Cfg: cfgB, Log: lg, WorkDir: filepath.Join(t.TempDir(), "w"), BackupDir: t.TempDir(), Running: func() bool { return aroOpen }}
	if done, err := gb.Step(); done || err != nil {
		t.Fatalf("office joined before the till: %v %v", done, err)
	}
	// Waiting moved the office's receipts into its block already (1 own receipt).
	if n := scalar(t, bdb, "SELECT Value FROM Counter WHERE Name LIKE 'Document.200.%'"); n != "500001" {
		t.Fatalf("office counter while waiting %s", n)
	}
	// The owner keeps working on the office laptop after it was packed.
	sale(t, bdb, "26-200-500002", 1, 4)
	execSQL(t, bdb, "UPDATE Product SET Price=12 WHERE Name='Nail'")
	execSQL(t, bdb, "INSERT INTO Product(Name,Code,Price) VALUES('Latch','L',30)")
	execSQL(t, bdb, "UPDATE Counter SET Value=500002 WHERE Name LIKE 'Document.200.%'")
	if done, err := ga.Step(); !done || err != nil {
		t.Fatalf("till: %v %v", done, err)
	}
	if v := scalar(t, adb, "SELECT IFNULL((SELECT v FROM _rt_meta WHERE k='restart_pending'),'')"); v == "" {
		t.Fatal("the office's new product did not leave a pending till restart")
	}
	sale(t, adb, "26-200-000002", 1, 1) // rung after the copy went out
	// Someone is using Aronium on the office laptop: ar-sync refuses to close it.
	clk := time.Now()
	gb.Now = func() time.Time { return clk }
	safe, started := false, 0
	gb.SafeClose = func() error {
		if !safe {
			return errors.New("not safe")
		}
		aroOpen = false
		return nil
	}
	gb.StartAronium = func() error { started++; aroOpen = true; return nil }
	if done, _ := gb.Step(); done {
		t.Fatal("office joined while Aronium was in use there")
	}
	// Idle with an empty receipt: closed, joined and reopened in one step.
	safe = true
	clk = clk.Add(6 * time.Minute)
	bdb.Close()
	if done, err := gb.Step(); !done || err != nil {
		t.Fatalf("office: %v %v", done, err)
	}
	if started != 1 || !aroOpen {
		t.Fatalf("Aronium not reopened after the join (started=%d)", started)
	}
	if _, err := os.Stat(filepath.Join(GoLiveDir(cfgB), "office.db")); err == nil {
		t.Fatal("office data left in the shared folder")
	}
	bdb = open(t, pb)
	defer bdb.Close()
	if n := scalar(t, bdb, "SELECT Value FROM Counter WHERE Name LIKE 'Document.200.%'"); n != "500002" {
		t.Fatalf("office counter after joining %s", n)
	}

	nodes := map[string]*Node{}
	srv := map[string]*httptest.Server{}
	for _, c := range []Config{cfgA, cfgB} {
		c.SettleMs, c.PageSize = 1, 50
		n, err := New(c, nil)
		if err != nil {
			t.Fatal(err)
		}
		n.AroniumRunning = func() bool { return true }
		n.cfg.StableSec = 0
		n.UpdaterRunning = func() bool { return false }
		n.Notify = nil
		nodes[c.Node] = n
		srv[c.Node] = httptest.NewServer(n.Handler())
		t.Cleanup(func() { srv[c.Node].Close(); n.Close() })
	}
	nodes["A"].cfg.PeerURLs = []string{srv["B"].URL}
	nodes["B"].cfg.PeerURLs = []string{srv["A"].URL}
	for _, n := range nodes {
		n.Tick()
	}
	sale(t, bdb, "26-200-500003", 2, 1)
	for i := 0; i < 4; i++ {
		settle()
		for _, n := range nodes {
			n.Tick()
			if _, _, err := n.PullOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
	sa, sb := state(t, adb), state(t, bdb)
	if sa != sb {
		t.Fatalf("differ\nA %s\nB %s", sa, sb)
	}
	for _, want := range []string{"26-200-500001", "26-200-500002", "26-200-500003", "Latch:30", "Nail:12"} {
		if !strings.Contains(sa, want) {
			t.Fatalf("missing %s: %s", want, sa)
		}
	}
	if strings.Count(sa, "26-200-000002") != 1 || strings.Count(sa, "26-200-500002") != 1 {
		t.Fatalf("receipts twice: %s", sa)
	}
	// Nail: 1000 -2 (till) -4 (office, after packing) -1 (till, after the copy)
	if !strings.Contains(sa, "Nail=993") {
		t.Fatalf("stock: %s", sa)
	}
}

func TestGoLiveErrorsKeepOneBackupAndBackOff(t *testing.T) {
	seed := seedFile(t)
	share := t.TempDir()
	p := filepath.Join(t.TempDir(), "A.db")
	raw, _ := os.ReadFile(seed)
	os.WriteFile(p, raw, 0o644)
	// An office package that cannot be merged: its sale points at a document type the till lacks.
	off := filepath.Join(t.TempDir(), "B.db")
	os.WriteFile(off, raw, 0o644)
	odb := open(t, off)
	execSQL(t, odb, "INSERT INTO DocumentType(Id,Name,Code,DocumentCategoryId,WarehouseId,StockDirection) VALUES(9,'X','900',2,1,0)")
	execSQL(t, odb, "INSERT INTO Document (Number,UserId,CustomerId,Date,StockDate,Total,DocumentTypeId,WarehouseId) VALUES ('X1',1,1,'2026-11-29','2026-11-29',1,9,1)")
	odb.Close()
	stamp := filepath.Join(t.TempDir(), "stamp.json")
	os.WriteFile(stamp, []byte(`{"fingerprint":"Document=0/0/;Product=2/2/;Customer=1/1/","restored_at":"`+time.Now().Add(-time.Hour).Format(time.RFC3339)+`"}`), 0o644)
	if _, err := Pack(Config{Node: "B", DBPath: off, ShareDir: share}, seed, stamp, "t"); err != nil {
		t.Fatal(err)
	}
	clk := time.Now()
	bk := t.TempDir()
	g := &GoLive{Cfg: Config{Node: "A", Peer: "B", DBPath: p, ShareDir: share, Role: "till"}, Log: log.New(io.Discard, "", 0),
		WorkDir: filepath.Join(t.TempDir(), "w"), BackupDir: bk, Running: func() bool { return true }, Now: func() time.Time { return clk }}
	errs := 0
	for i := 0; i < 6; i++ {
		if _, err := g.Step(); err != nil {
			errs++
		}
		clk = clk.Add(30 * time.Second)
	}
	files, _ := os.ReadDir(bk)
	if len(files) != 1 {
		t.Fatalf("%d backups after repeated errors, want 1", len(files))
	}
	if errs != 3 {
		t.Fatalf("%d attempts in 3 minutes after errors, want 3 then a 10-minute pause", errs)
	}
	if Seeded(p) {
		t.Fatal("till changed by a failed merge")
	}
}
