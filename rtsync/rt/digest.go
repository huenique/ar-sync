package rt

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Digest describes the synced data of a pos.db without its Ids, so two
// laptops can be compared after rows were remapped. Each row is hashed from
// its synced columns, with every foreign key replaced by the hash of the row
// it points at; local columns (Z report membership) are left out. Stock is
// summed per product and warehouse. Values: "<rows>/<sha 12 hex>" per table,
// plus "all". Only counts and hashes: safe to print.
func Digest(path string) (map[string]string, error) {
	db, err := openRO(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	d, err := Open(path)
	if err != nil {
		return nil, err
	}
	sch := d.sch
	d.Close()
	nat := map[string]map[string]string{} // table -> key -> row hash
	out := map[string]string{}
	var all []string
	for _, sp := range Replicated {
		ti := sch[sp.Name]
		if ti == nil {
			continue
		}
		var hashes []string
		if sp.Kind == KindStock {
			hashes, err = stockDigest(db, ti, nat)
		} else {
			hashes, err = tableDigest(db, ti, nat)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", sp.Name, err)
		}
		sort.Strings(hashes)
		s := sha256.Sum256([]byte(strings.Join(hashes, "\n")))
		v := fmt.Sprintf("%d/%s", len(hashes), hex.EncodeToString(s[:6]))
		out[sp.Name] = v
		all = append(all, sp.Name+"="+v)
	}
	s := sha256.Sum256([]byte(strings.Join(all, ";")))
	out["all"] = hex.EncodeToString(s[:6])
	return out, nil
}

func refHash(nat map[string]map[string]string, parent string, v any) string {
	n, ok := toInt(v)
	if !ok {
		return canon(v)
	}
	if h, ok := nat[parent][strconv.FormatInt(n, 10)]; ok {
		return "r" + h
	}
	return "missing"
}

func tableDigest(db *sql.DB, ti *tableInfo, nat map[string]map[string]string) ([]string, error) {
	cols := ti.syncCols()
	rows, err := loadAll(db, ti, cols)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	var hashes []string
	for k, row := range rows {
		parts := make([]string, len(cols))
		for i, c := range cols {
			if parent, fk := ti.FKMap[c]; fk && row[i] != nil {
				parts[i] = c + "=" + refHash(nat, parent, row[i])
				continue
			}
			parts[i] = c + "=" + canon(row[i])
		}
		s := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
		h := hex.EncodeToString(s[:10])
		m[k] = h
		hashes = append(hashes, h)
	}
	nat[ti.Spec.Name] = m
	return hashes, nil
}

func stockDigest(db *sql.DB, ti *tableInfo, nat map[string]map[string]string) ([]string, error) {
	rows, err := loadAll(db, ti, []string{"Quantity"})
	if err != nil {
		return nil, err
	}
	sum := map[string]float64{}
	for k, row := range rows {
		pw := strings.SplitN(k, "|", 2)
		pid, _ := strconv.ParseInt(pw[0], 10, 64)
		wid, _ := strconv.ParseInt(pw[1], 10, 64)
		q, _ := toFloat(row[0])
		sum[refHash(nat, "Product", pid)+"|"+refHash(nat, "Warehouse", wid)] += q
	}
	var out []string
	for k, q := range sum {
		if math.Abs(q) < 1e-9 {
			continue // a missing row and a zero row are the same stock
		}
		out = append(out, k+"="+strconv.FormatFloat(math.Round(q*1e6)/1e6, 'f', -1, 64))
	}
	return out, nil
}
