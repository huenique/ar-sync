package node

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/huenique/ar-sync/rtsync/rt"
)

// Going live without anyone at either laptop. Files travel in
// <ShareDir>\rt-golive:
//
//	office.db, base.db, stamp.json, office.json   made on the office laptop (Pack)
//	till.db, till.json                            made by the till (TillStep)
//	status-<node>.json                            each laptop's progress, for the owner's report
//
// office.db and base.db hold shop data; they are deleted once the office has
// joined.

// GoLiveDir is where the go-live files are exchanged.
func GoLiveDir(cfg Config) string { return filepath.Join(cfg.ShareDir, "rt-golive") }

// PerPCTables stay with each laptop (ar-sync's list).
var PerPCTables = []string{"ApplicationProperty", "PosPrinterSelection", "PosPrinterSelectionSettings",
	"PosPrinterSettings", "PrintStation", "PrintStationPosPrinterSelection", "SecurityKey"}

// OfficeBlock: the office laptop's receipts are numbered from here (+1).
const OfficeBlock = 500000

type officeManifest struct {
	Created  time.Time         `json:"created"`
	Sha      map[string]string `json:"sha"`
	Digest   string            `json:"digest"` // of office.db: the office must still match it when it joins
	Node     string            `json:"node"`
	BaseNote string            `json:"baseNote"`
}

type tillManifest struct {
	Created    time.Time           `json:"created"`
	Sha        string              `json:"sha"`
	SeedTag    string              `json:"seedTag"`
	Renumbered []string            `json:"renumbered"`
	Report     *rt.ReconcileReport `json:"report"`
}

// GoStatus is one laptop's go-live progress.
type GoStatus struct {
	Node  string    `json:"node"`
	Step  string    `json:"step"`
	Done  bool      `json:"done"`
	Error string    `json:"error,omitempty"`
	At    time.Time `json:"at"`
	// Owner: things to tell the shop owner (no customer data).
	Owner []string `json:"owner,omitempty"`
}

func fileSha(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	os.Remove(dst)
	return os.Rename(tmp, dst)
}

func readJSON(p string, v any) error {
	raw, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		raw = raw[3:]
	}
	return json.Unmarshal(raw, v)
}

func writeJSON(p string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(p, raw)
}

// Seeded reports whether pos.db already has the sync tables.
func Seeded(dbPath string) bool {
	e, err := rt.Open(dbPath)
	if err != nil {
		return false
	}
	defer e.Close()
	_, err = e.Node()
	return err == nil
}

// GoLive drives one laptop's part of the go-live, one step per call. It
// returns done=true once this laptop's pos.db is live (seeded and, on the
// till, its copy published). It never stops Aronium; on the till nothing
// blocks a sale for more than a short write.
type GoLive struct {
	Cfg       Config
	Log       *log.Logger
	WorkDir   string // local scratch, e.g. %LOCALAPPDATA%\AroniumSync\state\golive
	BackupDir string
	Now       func() time.Time
	Running   func() bool // Aronium open on this laptop
	// SafeClose closes Aronium only if idle with an empty receipt (nil error = closed).
	SafeClose func() error
	// StartAronium reopens it after a join that SafeClose made room for.
	StartAronium func() error
	lastToast    map[string]time.Time
	lastClose    time.Time
	closedByUs   bool
	fails        int
	nextTry      time.Time
}

func (g *GoLive) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *GoLive) status(s GoStatus) {
	s.Node, s.At = g.Cfg.Node, g.now()
	if s.Error != "" {
		g.Log.Printf("go-live %s: %s", s.Step, s.Error)
	} else {
		g.Log.Printf("go-live: %s", s.Step)
	}
	writeJSON(filepath.Join(GoLiveDir(g.Cfg), "status-"+g.Cfg.Node+".json"), s)
}

func (g *GoLive) notify(kind, text string, every time.Duration, buttons ...string) {
	if g.lastToast == nil {
		g.lastToast = map[string]time.Time{}
	}
	if t, ok := g.lastToast[kind]; ok && g.now().Sub(t) < every {
		return
	}
	g.lastToast[kind] = g.now()
	if len(g.Cfg.NotifyCmd) == 0 {
		return
	}
	args := append(append([]string{}, g.Cfg.NotifyCmd[1:]...), "-Kind", kind, "-Text", text)
	if len(buttons) > 0 {
		args = append(args, "-Buttons", strings.Join(buttons, ","))
	}
	NoWindow(exec.Command(g.Cfg.NotifyCmd[0], args...)).Start()
}

// Step does the next piece of work for this laptop's role.
func (g *GoLive) Step() (done bool, err error) {
	os.MkdirAll(GoLiveDir(g.Cfg), 0o755)
	os.MkdirAll(g.WorkDir, 0o755)
	// After repeated errors, try every 10 minutes instead of every call.
	if g.now().Before(g.nextTry) {
		return false, nil
	}
	if g.Cfg.Role == "office" {
		done, err = g.officeStep()
	} else {
		done, err = g.tillStep()
	}
	if err != nil {
		g.fails++
		if g.fails >= 3 {
			g.nextTry = g.now().Add(10 * time.Minute)
		}
	} else if done {
		g.fails = 0
	}
	return done, err
}

// backupOnce takes the before-go-live backup once per package: retries after
// an error reuse it instead of filling the disk with copies.
func (g *GoLive) backupOnce(key string) error {
	marker := filepath.Join(g.WorkDir, "backup-"+key)
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	p, err := g.backup("before-realtime")
	if err != nil {
		return err
	}
	return os.WriteFile(marker, []byte(p), 0o644)
}

// backup takes a consistent copy of pos.db (a short read; Aronium may stay open).
func (g *GoLive) backup(tag string) (string, error) {
	os.MkdirAll(g.BackupDir, 0o755)
	dst := filepath.Join(g.BackupDir, fmt.Sprintf("pos-%s-%s.bak", tag, g.now().Format("20060102-150405")))
	return dst, rt.BackupTo(g.Cfg.DBPath, dst)
}

func (g *GoLive) tillStep() (bool, error) {
	dir := GoLiveDir(g.Cfg)
	if Seeded(g.Cfg.DBPath) {
		var tm tillManifest
		if readJSON(filepath.Join(dir, "till.json"), &tm) == nil {
			return true, nil
		}
		return g.publishTill(nil) // seeded but the copy never went out (stopped midway)
	}
	var om officeManifest
	if err := readJSON(filepath.Join(dir, "office.json"), &om); err != nil {
		g.status(GoStatus{Step: "waiting for the office laptop's changes"})
		return false, nil
	}
	failed := filepath.Join(g.WorkDir, "failed-"+om.Created.UTC().Format("20060102T150405"))
	if _, err := os.Stat(failed); err == nil {
		return false, nil // this package already failed its checks; status says why
	}
	local := map[string]string{}
	for _, f := range []string{"office.db", "base.db", "stamp.json"} {
		src := filepath.Join(dir, f)
		sha, err := fileSha(src)
		if err != nil || sha != om.Sha[f] {
			g.status(GoStatus{Step: "waiting for OneDrive to bring " + f})
			return false, nil
		}
		dst := filepath.Join(g.WorkDir, f)
		if err := copyFile(src, dst); err != nil {
			return false, err
		}
		local[f] = dst
	}
	if err := g.backupOnce("till-" + om.Created.UTC().Format("20060102T150405")); err != nil {
		g.status(GoStatus{Step: "backup", Error: err.Error()})
		return false, err
	}
	in := rt.ReconcileInput{Base: local["base.db"], Mine: local["office.db"], Theirs: g.Cfg.DBPath,
		Node: "office", RenumberFrom: OfficeBlock + 1, Accept: true}
	if err := stampInto(local["stamp.json"], &in); err != nil {
		g.status(GoStatus{Step: "reading the office's restore stamp", Error: err.Error()})
		return false, err
	}
	rep, err := rt.TillGoLive(in, g.Cfg.Node)
	if err != nil || !rep.Written {
		msg := "checks failed; till keeps selling as before"
		if err != nil {
			msg = err.Error()
		}
		g.status(GoStatus{Step: "merging the office's changes", Error: msg, Owner: failNotes(rep)})
		if err == nil {
			err = errors.New(msg)
			os.WriteFile(failed, []byte(msg), 0o644) // don't redo (and back up again) for the same package
		}
		return false, err
	}
	// The office's product and price changes reach the selling screen only after
	// an Aronium restart: leave the usual pending restart for the sidecar.
	hit := false
	for _, m := range []map[string]int{rep.Inserts, rep.Updates} {
		for t := range m {
			if catalogTables[t] {
				hit = true
			}
		}
	}
	if hit {
		if e, err := rt.Open(g.Cfg.DBPath); err == nil {
			e.SetMeta("restart_pending", strconv.FormatInt(g.now().UnixMilli(), 10))
			e.Close()
		}
		g.notify("prices", msgPrices, 0, "restart-aronium", "restart-later")
	}
	return g.publishTill(rep)
}

func failNotes(rep *rt.ReconcileReport) []string {
	if rep == nil {
		return nil
	}
	var out []string
	for _, c := range rep.Checks {
		if strings.HasPrefix(c, "FAIL") {
			out = append(out, c)
		}
	}
	return out
}

// publishTill puts the triggers on (catching up anything sold meanwhile),
// copies the database for the office and publishes it.
func (g *GoLive) publishTill(rep *rt.ReconcileReport) (bool, error) {
	e, err := rt.Open(g.Cfg.DBPath)
	if err != nil {
		return false, err
	}
	if _, err := e.InstallTriggers(); err != nil {
		e.Close()
		return false, err
	}
	tmp := filepath.Join(g.WorkDir, "till.db")
	err = e.CopyForPeer(tmp)
	if !g.Running() {
		e.RemoveTriggers() // Aronium is closed: the lifecycle puts them on when it opens
	}
	tag := e.SeedTag()
	e.Close()
	if err != nil {
		return false, err
	}
	sha, err := fileSha(tmp)
	if err != nil {
		return false, err
	}
	dir := GoLiveDir(g.Cfg)
	if err := copyFile(tmp, filepath.Join(dir, "till.db")); err != nil {
		return false, err
	}
	tm := tillManifest{Created: g.now(), Sha: sha, SeedTag: tag, Report: rep}
	if rep != nil {
		tm.Renumbered = rep.Renumbered
	} else {
		var old tillManifest
		readJSON(filepath.Join(g.WorkDir, "till-report.json"), &old)
		tm.Renumbered, tm.Report = old.Renumbered, old.Report
	}
	writeJSON(filepath.Join(g.WorkDir, "till-report.json"), tm)
	if err := writeJSON(filepath.Join(dir, "till.json"), tm); err != nil {
		return false, err
	}
	os.Remove(tmp)
	for _, f := range []string{"office.db", "base.db"} {
		os.Remove(filepath.Join(g.WorkDir, f))
	}
	g.status(GoStatus{Step: "till is live; copy published for the office", Done: true, Owner: ownerNotes(tm)})
	return true, nil
}

func ownerNotes(tm tillManifest) []string {
	var out []string
	for _, r := range tm.Renumbered {
		out = append(out, "office receipt renumbered "+r+" (the old number is in the receipt's internal note)")
	}
	if tm.Report != nil {
		out = append(out, tm.Report.Items...)
		out = append(out, tm.Report.StockByHand...)
	}
	return out
}

func stampInto(path string, in *rt.ReconcileInput) error {
	var s struct {
		Fingerprint string `json:"fingerprint"`
		RestoredAt  string `json:"restored_at"`
	}
	if err := readJSON(path, &s); err != nil {
		return err
	}
	in.Lines = rt.ParseFingerprintLines(s.Fingerprint)
	if s.RestoredAt != "" {
		at, err := time.Parse(time.RFC3339, s.RestoredAt)
		if err != nil {
			return err
		}
		in.RestoredAt = at
	}
	return nil
}

// Pack, on the office laptop: freeze its data for the till. base is its state
// at the last restore (or an older copy of the till's data), stamp ar-sync's
// restore-stamp.json.
func Pack(cfg Config, base, stamp, note string) (*officeManifest, error) {
	dir := GoLiveDir(cfg)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	office := filepath.Join(dir, "office.db")
	if err := rt.BackupTo(cfg.DBPath, office+".part"); err != nil {
		return nil, err
	}
	os.Remove(office)
	if err := os.Rename(office+".part", office); err != nil {
		return nil, err
	}
	if err := copyFile(base, filepath.Join(dir, "base.db")); err != nil {
		return nil, err
	}
	if err := copyFile(stamp, filepath.Join(dir, "stamp.json")); err != nil {
		return nil, err
	}
	d, err := rt.Digest(office)
	if err != nil {
		return nil, err
	}
	m := &officeManifest{Created: time.Now(), Sha: map[string]string{}, Digest: d["all"], Node: cfg.Node, BaseNote: note}
	for _, f := range []string{"office.db", "base.db", "stamp.json"} {
		if m.Sha[f], err = fileSha(filepath.Join(dir, f)); err != nil {
			return nil, err
		}
	}
	return m, writeJSON(filepath.Join(dir, "office.json"), m)
}

func (g *GoLive) officeStep() (bool, error) {
	dir := GoLiveDir(g.Cfg)
	if Seeded(g.Cfg.DBPath) {
		return true, nil
	}
	var om officeManifest
	if err := readJSON(filepath.Join(dir, "office.json"), &om); err != nil {
		g.status(GoStatus{Step: "office changes not packed yet", Error: "run arsync-rt golive-pack on this laptop"})
		return false, nil
	}
	// Receipts made here while waiting already use the office block, so they
	// never take a number the till uses.
	g.officeBlockNow(dir)
	var tm tillManifest
	if err := readJSON(filepath.Join(dir, "till.json"), &tm); err != nil {
		g.status(GoStatus{Step: "waiting for the till to join"})
		return false, nil
	}
	if tm.Report == nil || len(tm.Report.Lines) == 0 {
		g.status(GoStatus{Step: "till's copy has no merge report", Error: "cannot carry this laptop's later edits over"})
		return false, errors.New("till.json without lines")
	}
	src := filepath.Join(dir, "till.db")
	if sha, err := fileSha(src); err != nil || sha != tm.Sha {
		g.status(GoStatus{Step: "waiting for OneDrive to bring the till's copy"})
		return false, nil
	}
	if g.Running() {
		// Close it ourselves only when nobody is using it and its receipt is
		// empty (ar-sync checks both); reopened right after the join.
		if g.SafeClose != nil && g.now().Sub(g.lastClose) >= 5*time.Minute {
			g.lastClose = g.now()
			if err := g.SafeClose(); err == nil {
				for i := 0; i < 30 && g.Running(); i++ {
					time.Sleep(time.Second)
				}
				if !g.Running() {
					g.closedByUs = true
				}
			}
		}
	}
	if g.closedByUs {
		defer func() {
			if !g.Running() && g.StartAronium != nil {
				g.StartAronium()
			}
			g.closedByUs = false
		}()
	}
	if g.Running() {
		g.notify("golive-close", "Real-time sync with the till finishes by itself when Aronium is not in use. Until then this laptop works as usual.", 6*time.Hour)
		g.status(GoStatus{Step: "waiting for Aronium to be idle or closed on this laptop"})
		return false, nil
	}
	for _, sfx := range []string{"-journal", "-wal"} {
		if _, err := os.Stat(g.Cfg.DBPath + sfx); err == nil {
			g.status(GoStatus{Step: "pos.db" + sfx + " exists; waiting"})
			return false, nil
		}
	}
	// Edits made here after packing are not in the till's copy: they are
	// carried over as this laptop's own changes (the packed copy is their base).
	cur, err := rt.Digest(g.Cfg.DBPath)
	if err != nil {
		return false, err
	}
	changed := cur["all"] != om.Digest
	packed := filepath.Join(g.WorkDir, "packed.db")
	if changed {
		if sha, err := fileSha(filepath.Join(dir, "office.db")); err != nil || sha != om.Sha["office.db"] {
			g.status(GoStatus{Step: "waiting for the packed copy of this laptop", Error: "office.db missing or changed"})
			return false, nil
		}
		if err := copyFile(filepath.Join(dir, "office.db"), packed); err != nil {
			return false, err
		}
	}
	work := filepath.Join(g.WorkDir, "joined.db")
	if err := copyFile(src, work); err != nil {
		return false, err
	}
	var carry *rt.CarryReport
	steps := []func() error{
		func() error { return rt.Adopt(work, g.Cfg.Node, g.Cfg.Peer) },
		func() error {
			return rt.CopyLocalTables(g.Cfg.DBPath, work, append(append([]string{}, PerPCTables...), "Counter"))
		},
		func() error {
			if !changed {
				return nil
			}
			var err error
			carry, err = rt.CarryOver(work, packed, g.Cfg.DBPath, tm.Report.Lines, "office")
			return err
		},
		func() error {
			n := int64(OfficeBlock + len(tm.Renumbered))
			if carry != nil {
				n += int64(len(carry.Renumbered))
			}
			return rt.SetReceiptBlock(work, g.now().Year(), n)
		},
		func() error { return rt.Integrity(work) },
	}
	for _, f := range steps {
		if err := f(); err != nil {
			os.Remove(work)
			g.status(GoStatus{Step: "preparing the till's copy", Error: err.Error()})
			return false, err
		}
	}
	if g.Running() {
		os.Remove(work)
		return false, nil // opened meanwhile: next time
	}
	if err := g.backupOnce("office-" + tm.Created.UTC().Format("20060102T150405")); err != nil {
		return false, err
	}
	if err := copyFile(work, g.Cfg.DBPath); err != nil {
		g.status(GoStatus{Step: "replacing pos.db", Error: err.Error()})
		return false, err
	}
	os.Remove(work)
	os.Remove(packed)
	for _, f := range []string{"office.db", "base.db", "key.txt"} {
		os.Remove(filepath.Join(dir, f))
	}
	notes := ownerNotes(tm)
	if carry != nil {
		notes = append(notes, fmt.Sprintf("edits made on the office laptop while waiting, carried over: %d added, %d changed, %d deleted, %d stock changes",
			sum(carry.Inserts), sum(carry.Updates), sum(carry.Deletes), carry.Stock))
		for _, r := range carry.Renumbered {
			notes = append(notes, "office receipt renumbered "+r+" (the old number is in the receipt's internal note)")
		}
		notes = append(notes, carry.Notes...)
	}
	g.notify("golive-done", "This laptop is now in real-time sync with the till. Use Aronium as normal.", 0)
	g.status(GoStatus{Step: "office is live", Done: true, Owner: notes})
	return true, nil
}

func sum(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

// officeBlockNow moves this laptop's receipt counter into the office block
// before the join (a short write; Aronium reads the counter fresh each sale).
func (g *GoLive) officeBlockNow(dir string) {
	var st struct {
		Fingerprint string `json:"fingerprint"`
	}
	if readJSON(filepath.Join(dir, "stamp.json"), &st) != nil {
		return
	}
	line := rt.ParseFingerprintLines(st.Fingerprint)["Document"]
	own, err := rt.CountAbove(g.Cfg.DBPath, "Document", line)
	if err != nil {
		return
	}
	if err := rt.SetReceiptBlock(g.Cfg.DBPath, g.now().Year(), int64(OfficeBlock)+own); err != nil {
		g.Log.Printf("receipt block: %v", err)
	}
}

// RunNotify runs ar-sync's notify hook and waits (exit 0 = done).
func RunNotify(cfg Config, kind string) error {
	if len(cfg.NotifyCmd) == 0 {
		return errors.New("no notify command")
	}
	args := append(append([]string{}, cfg.NotifyCmd[1:]...), "-Kind", kind, "-Text", "")
	cmd := NoWindow(exec.Command(cfg.NotifyCmd[0], args...))
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Minute):
		cmd.Process.Kill() // the PowerShell helper, never Aronium
		return errors.New("notify timed out")
	}
}
