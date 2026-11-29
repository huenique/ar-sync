package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/huenique/ar-sync/rtsync/node"
	"github.com/huenique/ar-sync/rtsync/rt"
)

// golive-pack, on the office laptop: freeze its data for the till.
func golivePack(args []string) error {
	fs := flag.NewFlagSet("golive-pack", flag.ExitOnError)
	cfgPath := fs.String("config", "", "rt.json")
	base := fs.String("base", "", "office laptop's state at its last restore (or an older copy of the till's data)")
	stamp := fs.String("stamp", "", "ar-sync state\restore-stamp.json")
	note := fs.String("note", "", "where the base came from")
	fs.Parse(args)
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	if node.Seeded(cfg.DBPath) {
		return fmt.Errorf("this laptop is already live")
	}
	m, err := node.Pack(cfg, *base, *stamp, *note)
	if err != nil {
		return err
	}
	fmt.Println("packed:", m.Digest)
	return nil
}

type verifyFile struct {
	At      time.Time         `json:"at"`
	Own     int64             `json:"own"`     // this laptop's last change seq
	Applied int64             `json:"applied"` // the other laptop's changes applied here
	Digest  map[string]string `json:"digest"`
}

type verifyResult struct {
	At     time.Time `json:"at"`
	Same   bool      `json:"same"`
	Differ []string  `json:"differ,omitempty"`
	All    string    `json:"all"`
}

// verifyLoop writes an Id-free digest of this laptop when nothing has moved
// for a while, and compares it with the other laptop's when both stand at the
// same point. Results go to rt-golive\verify-result.json.
func verifyLoop(ctx context.Context, cfg node.Config, lg *log.Logger) {
	dir := node.GoLiveDir(cfg)
	var lastOwn, lastApplied int64 = -1, -1
	var digested string
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
		e, err := rt.Open(cfg.DBPath)
		if err != nil {
			continue
		}
		own, _ := e.LogMaxSeq()
		applied, _ := e.LastSeq(cfg.Peer)
		e.Close()
		quiet := own == lastOwn && applied == lastApplied
		lastOwn, lastApplied = own, applied
		key := fmt.Sprint(own, "/", applied)
		if !quiet || key == digested {
			continue
		}
		d, err := rt.Digest(cfg.DBPath)
		if err != nil {
			lg.Printf("verify: %v", err)
			continue
		}
		digested = key
		mine := verifyFile{At: time.Now(), Own: own, Applied: applied, Digest: d}
		raw, _ := json.MarshalIndent(mine, "", "  ")
		os.WriteFile(filepath.Join(dir, "verify-"+cfg.Node+".json"), raw, 0o644)
		var peer verifyFile
		praw, err := os.ReadFile(filepath.Join(dir, "verify-"+cfg.Peer+".json"))
		if err != nil || json.Unmarshal(praw, &peer) != nil {
			continue
		}
		if peer.Own != applied || peer.Applied != own {
			continue // not at the same point yet
		}
		res := verifyResult{At: time.Now(), All: d["all"], Same: true}
		for k, v := range d {
			if peer.Digest[k] != v {
				res.Same = false
				res.Differ = append(res.Differ, k)
			}
		}
		sort.Strings(res.Differ)
		raw, _ = json.MarshalIndent(res, "", "  ")
		os.WriteFile(filepath.Join(dir, "verify-result.json"), raw, 0o644)
		lg.Printf("verify: same=%v %v", res.Same, res.Differ)
	}
}
