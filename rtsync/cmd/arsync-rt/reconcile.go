package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/huenique/ar-sync/rtsync/rt"
)

// stampFile is the part of ar-sync's state\restore-stamp.json reconcile needs.
type stampFile struct {
	Kind        string `json:"kind"`
	Fingerprint string `json:"fingerprint"`
	RestoredAt  string `json:"restored_at"`
}

func reconcileCmd(args []string) error {
	fs := flag.NewFlagSet("reconcile", flag.ExitOnError)
	base := fs.String("base", "", "office laptop's state at its last restore (or an older copy of the till's data)")
	office := fs.String("office", "", "office laptop's pos.db now (copy; read only)")
	till := fs.String("till", "", "till's pos.db now (copy; read only)")
	stamp := fs.String("stamp", "", "office laptop's ar-sync state\restore-stamp.json")
	out := fs.String("out", "", "where to write the till's data plus the office's changes")
	dry := fs.Bool("dry", false, "report only, write nothing")
	accept := fs.Bool("accept", false, "write even with list items (each keeps the till's value)")
	fs.Parse(args)
	in := rt.ReconcileInput{Base: *base, Mine: *office, Theirs: *till, Out: *out, DryRun: *dry, Accept: *accept, Node: "office"}
	if *stamp != "" {
		raw, err := os.ReadFile(*stamp)
		if err != nil {
			return err
		}
		var s stampFile
		if err := json.Unmarshal(trimBOM(raw), &s); err != nil {
			return fmt.Errorf("stamp: %w", err)
		}
		in.Lines = rt.ParseFingerprintLines(s.Fingerprint)
		if s.RestoredAt != "" {
			at, err := time.Parse(time.RFC3339, s.RestoredAt)
			if err != nil {
				return fmt.Errorf("stamp restored_at: %w", err)
			}
			in.RestoredAt = at
		}
	}
	rep, err := rt.Reconcile(in)
	if rep != nil {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(rep)
	}
	if err != nil {
		return err
	}
	if !*dry && !rep.Written {
		return fmt.Errorf("nothing written: read forTheUser / stockByHand / checks first")
	}
	return nil
}

func trimBOM(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return b[3:]
	}
	return b
}

// verify prints an Id-free digest of the synced data; with -against it
// compares with the other laptop's output and fails on any difference.
func verifyCmd(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	db := fs.String("db", "", "pos.db (or a copy)")
	against := fs.String("against", "", "the other laptop's verify output (JSON)")
	fs.Parse(args)
	d, err := rt.Digest(*db)
	if err != nil {
		return err
	}
	if *against == "" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(d)
	}
	raw, err := os.ReadFile(*against)
	if err != nil {
		return err
	}
	var o map[string]string
	if err := json.Unmarshal(trimBOM(raw), &o); err != nil {
		return err
	}
	var bad []string
	for k, v := range d {
		if o[k] != v {
			bad = append(bad, fmt.Sprintf("%s: here %s, other %s", k, v, o[k]))
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		fmt.Println(b)
	}
	if len(bad) > 0 {
		return fmt.Errorf("the laptops differ in %d table(s)", len(bad))
	}
	fmt.Println("same:", d["all"])
	return nil
}
