package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/huenique/ar-sync/rtsync/rt"
)

// catalogTables are cached by Aronium's selling screen until it restarts.
// Only product and price caching was observed (check V2); customers and
// payment types are not on this list until that is tested.
var catalogTables = map[string]bool{
	"Product": true, "Barcode": true, "ProductGroup": true, "PriceList": true, "PriceListItem": true,
	"ProductTax": true, "Tax": true, "Promotion": true, "PromotionItem": true,
}

const (
	msgPrices       = "Prices/products updated from the office - restart Aronium when no customer is waiting."
	msgPricesOffice = "Prices/products updated from the till. Aronium reloads them by itself when it is not in use."
	msgOfficeZ      = "End of day belongs on the till. This Z report stays on this laptop; the till's End of day still counts these sales."
	msgPaused       = "Real-time sync is paused: the two laptops run different Aronium versions. Update Aronium on both laptops."
	msgKilled       = "Real-time sync is off on this laptop. Ask the owner before selling here."
	retoastEvery    = time.Hour
)

// Step is one pass of the sidecar loop.
func (n *Node) Step(ctx context.Context) {
	if n.checkKill() {
		return
	}
	if err := n.Tick(); err != nil {
		n.log.Printf("lifecycle: %v", err)
	}
	if n.selfRewound() {
		n.setStatus(func(s *Status) { s.Paused = "this laptop's database was restored from an older copy" })
		n.toast("rewound", msgRewound, retoastEvery)
		return
	}
	if _, via, err := n.PullOnce(ctx); err != nil {
		n.log.Printf("pull (%s): %v", via, err)
		switch {
		case errors.Is(err, rt.ErrMismatch):
			n.setStatus(func(s *Status) { s.Paused = "Aronium versions differ" })
			n.toast("paused", msgPaused, retoastEvery)
		case errors.Is(err, ErrRewound):
			n.setStatus(func(s *Status) { s.Paused = "the other laptop's database was restored from an older copy" })
			n.toast("rewound", msgRewound, retoastEvery)
		}
	} else if !n.draining() {
		n.setStatus(func(s *Status) { s.Paused = "" })
	}
	n.showNotices()
	n.relayStep(ctx)
	n.checkRestart() // both laptops reload new prices when idle
	if n.cfg.Role != "till" {
		n.checkOfficeZ()
		if n.Now().Sub(n.lastBlock) >= time.Minute {
			n.lastBlock = n.Now()
			n.checkReceiptBlock()
		}
	}
	if n.Now().Sub(n.lastDelivery) >= time.Minute {
		n.lastDelivery = n.Now()
		n.checkDeliveries()
	}
	if n.Now().Sub(n.lastShare) > time.Minute {
		if err := n.PublishShare(); err != nil {
			n.log.Printf("shared folder: %v", err)
		}
		n.lastShare = n.Now()
	}
}

// showNotices shows what the engine queued (possible double stock entries).
// Each one is shown: a second product's warning must not be swallowed by the
// once-per-kind limit.
func (n *Node) showNotices() {
	var ns []rt.Notice
	if err := n.Engine(func(e *rt.DB) error { var err error; ns, err = e.TakeNotices(); return err }); err != nil {
		n.log.Printf("notices: %v", err)
		return
	}
	for _, x := range ns {
		delete(n.lastToast, x.Kind)
		n.toast(x.Kind, x.Text, 0)
	}
}

// toast shows a notice at most once per `every` for its kind.
func (n *Node) toast(kind, text string, every time.Duration, buttons ...string) bool {
	if last, ok := n.lastToast[kind]; ok && n.Now().Sub(last) < every {
		return false
	}
	n.lastToast[kind] = n.Now()
	n.log.Printf("notice [%s] %s", kind, text)
	if n.Notify != nil {
		n.Notify(kind, text, buttons...)
	}
	return true
}

func (n *Node) notifyArgs(kind, text string, buttons []string) *exec.Cmd {
	args := append([]string{}, n.cfg.NotifyCmd[1:]...)
	args = append(args, "-Kind", kind, "-Text", text)
	if len(buttons) > 0 {
		args = append(args, "-Buttons", strings.Join(buttons, ","))
	}
	return NoWindow(exec.Command(n.cfg.NotifyCmd[0], args...))
}

func (n *Node) runNotify(kind, text string, buttons ...string) {
	if len(n.cfg.NotifyCmd) == 0 {
		return
	}
	if err := n.notifyArgs(kind, text, buttons).Start(); err != nil {
		n.log.Printf("notify: %v", err)
	}
}

func (n *Node) runNotifyErr(kind, text string) error {
	if len(n.cfg.NotifyCmd) == 0 {
		return errors.New("no notify command configured")
	}
	out, err := n.notifyArgs(kind, text, nil).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ---------------------------------------------------------------- till: restart after catalog changes

func (n *Node) catalogChanged(tables map[string]int) {
	hit := false
	for t := range tables {
		if catalogTables[t] {
			hit = true
		}
	}
	if !hit {
		return
	}
	n.Engine(func(e *rt.DB) error {
		if v, _ := e.GetMeta("restart_pending"); v == "" {
			return e.SetMeta("restart_pending", strconv.FormatInt(n.Now().UnixMilli(), 10))
		}
		return nil
	})
	n.setStatus(func(s *Status) { s.RestartDue = true })
	if !n.laterClicked() {
		n.toast("prices", n.pricesMsg(), 15*time.Minute, "restart-aronium", "restart-later")
	}
}

func (n *Node) pricesMsg() string {
	if n.cfg.Role == "office" {
		return msgPricesOffice
	}
	return msgPrices
}

// ShopOpen: Mon-Sat between OpenHour and CloseHour, local time.
func (n *Node) ShopOpen(t time.Time) bool {
	if t.Weekday() == time.Sunday {
		return false
	}
	return t.Hour() >= n.cfg.OpenHour && t.Hour() < n.cfg.CloseHour
}

func (n *Node) laterClicked() bool {
	if n.cfg.LaterFile == "" {
		return false
	}
	st, err := os.Stat(n.cfg.LaterFile)
	return err == nil && n.Now().Sub(st.ModTime()) < retoastEvery
}

// checkRestart clears the pending restart once Aronium has started after the
// change, restarts it by itself before opening hour, and otherwise reminds.
func (n *Node) checkRestart() {
	var since int64
	n.Engine(func(e *rt.DB) error {
		v, _ := e.GetMeta("restart_pending")
		since, _ = strconv.ParseInt(v, 10, 64)
		return nil
	})
	if since == 0 {
		n.setStatus(func(s *Status) { s.RestartDue = false })
		return
	}
	pendingAt := time.UnixMilli(since)
	started, running := n.AroniumStarted()
	if running && started.After(pendingAt) {
		n.Engine(func(e *rt.DB) error { return e.SetMeta("restart_pending", "") })
		n.setStatus(func(s *Status) { s.RestartDue = false })
		n.log.Printf("Aronium restarted since the office's changes: selling screen is current")
		return
	}
	n.setStatus(func(s *Status) { s.RestartDue = true })
	if !running {
		return // it loads fresh data when it next opens
	}
	// Restart by itself when nobody is using Aronium and the receipt is empty
	// (ar-sync checks both; outside shop hours a short idle is enough).
	if last, ok := n.lastToast["auto-restart"]; !ok || n.Now().Sub(last) >= 10*time.Minute {
		n.lastToast["auto-restart"] = n.Now()
		if err := n.RestartAronium(); err == nil {
			n.log.Printf("restarted Aronium (idle, empty receipt) to load the other laptop's changes")
			return
		} else {
			n.log.Printf("idle restart not done: %v", err)
		}
	}
	if !n.ShopOpen(n.Now()) {
		return // nobody to show a prompt to
	}
	if !n.laterClicked() {
		n.toast("prices", n.pricesMsg(), retoastEvery, "restart-aronium", "restart-later")
	}
}

// ---------------------------------------------------------------- office: receipt block

// checkReceiptBlock keeps the office laptop's receipts in its own number block
// (OfficeBlock+1 up) every year. Aronium counts receipts per year, so on Jan 1
// a fresh counter would start at 1 and clash with the till. Through December
// next year's counter is made ahead of time, so even a sale at 00:00 lands in
// the block.
func (n *Node) checkReceiptBlock() {
	now := n.Now()
	years := []int{now.Year()}
	if now.Month() == time.December {
		years = append(years, now.Year()+1)
	}
	for _, y := range years {
		moved, err := rt.EnsureReceiptBlock(n.cfg.DBPath, y, OfficeBlock)
		if err != nil {
			n.log.Printf("receipt block %d: %v", y, err)
		} else if moved {
			n.log.Printf("receipt block %d: office receipts continue at %d", y, OfficeBlock+1)
		}
	}
}

// ---------------------------------------------------------------- office: End of day guard

func (n *Node) checkOfficeZ() {
	var warn bool
	n.Engine(func(e *rt.DB) error {
		mx, err := e.MaxLocalID("ZReport")
		if err != nil {
			return err
		}
		seen, _ := e.GetMeta("z_seen")
		if seen == "" {
			return e.SetMeta("z_seen", strconv.FormatInt(mx, 10))
		}
		if s, _ := strconv.ParseInt(seen, 10, 64); mx > s {
			warn = true
			return e.SetMeta("z_seen", strconv.FormatInt(mx, 10))
		}
		return nil
	})
	if warn {
		delete(n.lastToast, "endofday")
		n.toast("endofday", msgOfficeZ, 0)
	}
}

// ---------------------------------------------------------------- kill switch

// KillFiles are the files that turn real-time sync off: KILL in the shared
// folder (both laptops) or next to this laptop's database.
func (n *Node) KillFiles() []string { return KillPaths(n.cfg) }

// KillPaths: [this laptop's kill file, the shared one (if a shared folder is set)].
func KillPaths(c Config) []string {
	out := []string{filepath.Join(filepath.Dir(c.DBPath), "rtsync.KILL")}
	if c.ShareDir != "" {
		out = append(out, filepath.Join(c.ShareDir, "rt", "KILL"))
	}
	return out
}

// checkDeliveries reverses a delivery entered on both laptops (strong match
// only; see rt.ReverseDuplicateDeliveries) and tells the shop.
func (n *Node) checkDeliveries() {
	var block int64
	if n.cfg.Role == "office" {
		block = 500000
	}
	var notes []string
	if err := n.Engine(func(e *rt.DB) error {
		var err error
		notes, err = e.ReverseDuplicateDeliveries(block)
		return err
	}); err != nil {
		n.log.Printf("duplicate deliveries: %v", err)
	}
	for _, t := range notes {
		delete(n.lastToast, "double-delivery")
		n.toast("double-delivery", t, 0)
	}
}
