package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"safecast-new-map/pkg/uploadrules"
)

// TestUploadRulesBacktest replays downloaded api.safecast.org logs through the real
// parser and rules. Skipped unless BACKTEST_DIR holds sel.json and logs/<id>.log.
func TestUploadRulesBacktest(t *testing.T) {
	dir := os.Getenv("BACKTEST_DIR")
	if dir == "" {
		t.Skip("BACKTEST_DIR not set")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "sel.json"))
	if err != nil {
		t.Fatal(err)
	}
	var sel [][]any // [id, label, url]
	if err := json.Unmarshal(raw, &sel); err != nil {
		t.Fatal(err)
	}
	hot := func(lat, lon float64) (float64, bool) { // stand-in for the DB area baseline
		if (lat > 36.5 && lat < 38.5 && lon > 139.5 && lon < 141.5) || (lat > 50.5 && lat < 52 && lon > 29 && lon < 31) {
			return 100, true
		}
		return 0, false
	}
	tot := map[string]int{}
	held := map[string]int{}
	byReason := map[string]map[string]int{}
	for _, s := range sel {
		id, label := fmt.Sprintf("%.0f", s[0].(float64)), s[1].(string)
		f, err := os.Open(filepath.Join(dir, "logs", id+".log"))
		if err != nil {
			continue
		}
		markers, st, _, _, perr := parseBGeigieLines(f, "bt")
		f.Close()
		if perr != nil || len(markers) == 0 {
			continue
		}
		tot[label]++
		res := uploadrules.Evaluate(markers, st, uploadrules.Context{Now: time.Now(), AreaP99: hot})
		if res.Hold {
			held[label]++
			for _, r := range res.Reasons {
				if byReason[r] == nil {
					byReason[r] = map[string]int{}
				}
				byReason[r][label]++
			}
		}
	}
	var out strings.Builder
	for _, l := range []string{"approved", "rejected", "pending"} {
		fmt.Fprintf(&out, "%-9s held %4d / %4d = %.1f%%\n", l, held[l], tot[l], 100*float64(held[l])/float64(max(1, tot[l])))
	}
	keys := make([]string, 0, len(byReason))
	for k := range byReason {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&out, "  %-14s approved=%d rejected=%d pending=%d\n", k, byReason[k]["approved"], byReason[k]["rejected"], byReason[k]["pending"])
	}
	t.Log("\n" + out.String())
}
