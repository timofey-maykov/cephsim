package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBalancerPlan(t *testing.T) {
	s := synth(t)
	pg := &s.PGs[0]
	base := s.baseMapping()
	id := pg.PGID
	orig := slices.Clone(base[id])
	from := orig[0]
	// Pick another device in the same failure domain.
	dom, err := s.Placement.Crush.LeafDomains(s.Pools[pg.PoolID()].CrushRule)
	if err != nil {
		t.Fatal(err)
	}
	var choices []int
	for o := range s.DF {
		if o != from && dom[o] == dom[from] {
			choices = append(choices, o)
		}
	}
	slices.Sort(choices)
	if len(choices) < 2 {
		t.Fatal(choices)
	}
	to, alt := choices[0], choices[1]
	sc := baseScenario(ActRebalance)
	sc.BalancerPlan = filepath.Join(t.TempDir(), "plan.json")
	sc.Backfills = 1
	sc.SlotOps = map[string]float64{"hdd": 10}
	pg.StatSum.NumBytes = 0
	pg.StatSum.NumObjects = 1000
	pg.StatSum.OMAPBytes = 1 << 20
	pg.StatSum.OMAPKeys = 3000
	header := fmt.Sprintf(`"fsid":%q,"epoch":%d,`, s.Dump.FSID, s.Dump.Epoch-1)
	item := fmt.Sprintf(`{"pgid":%q,"mappings":[{"from":%d,"to":%d}]}`, id, from, to)
	plan := "{" + header + `"new_pg_upmap_items":[` + item + "]}"
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(sc.BalancerPlan, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(plan)
	c, err := Analyze(s, sc, true)
	if err != nil {
		t.Fatal(err)
	}
	r := Finalize(s, c, sc)
	if r.RecoveryTime != 100*time.Second || r.MovedBytes != 1<<20 || r.MovedObjects != 1000 || r.MovedPGs != 1 || r.Verdict != LevelWarn || c.OSDProj[from].Out != 1<<20 || c.OSDProj[to].In != 1<<20 || len(r.Rebalance.Moves) != 1 || r.Rebalance.OMAPKeys != 3000 {
		t.Fatalf("%+v", r)
	}
	if !strings.Contains(fmt.Sprint(r.Reasons), "нет замеров скорости OMAP") {
		t.Fatal("missing warning")
	}
	sc.OMAPRates = map[string]OMAPRate{"1": {Used: 10, Percentile: 75, Samples: 4}}
	calibrated, err := Analyze(s, sc, true)
	if err != nil {
		t.Fatal(err)
	}
	withKeys := Finalize(s, calibrated, sc)
	if withKeys.RecoveryTime != 300*time.Second || withKeys.Bottleneck.Limit != "omap" || withKeys.Rebalance.OMAPByPool["1"].Used != 10 {
		t.Fatal(withKeys)
	}
	sc.OMAPRates = nil
	if !slices.Equal(orig, base[id]) || len(s.Placement.UpmapItems[id]) != 0 {
		t.Fatal("modified snapshot")
	}
	data, err := json.Marshal(r)
	if err != nil || bytes.Contains(data, []byte(sc.BalancerPlan)) {
		t.Fatal(err, "path in report")
	}
	var html bytes.Buffer
	if err = WriteHTML(&html, reportData(s, r)); err != nil || !strings.Contains(html.String(), "Переносы PG") || strings.Contains(html.String(), "Порог переноса") {
		t.Fatal("html", err)
	}
	for name, bad := range map[string]string{
		"fsid":                strings.Replace(plan, s.Dump.FSID, "another", 1),
		"unknown PG":          strings.Replace(plan, id, `bad.pg`, 1),
		"missing mapping":     "{" + header + `"new_pg_upmap_items":[{"pgid":"1.0","mappings":[{}]}]}`,
		"duplicate":           "{" + header + `"new_pg_upmap_items":[` + item + "," + item + "]}",
		"invalid destination": strings.Replace(plan, fmt.Sprintf(`"to":%d`, to), `"to":-1`, 1),
		"unsupported":         strings.Replace(plan, header, header+`"new_pg_upmap_primaries":[{}],`, 1),
		"crush":               strings.Replace(plan, header, header+`"crush":{"rules":[]},`, 1),
		"empty":               "{" + header + `"new_pg_upmap_items":[]}`,
	} {
		write(bad)
		if _, _, err := applyBalancerPlan(s, sc.BalancerPlan, base); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	// Existing items are replaced, not appended. Removal restores CRUSH.
	s.Placement.UpmapItems[id] = [][2]int{{from, alt}}
	s.baseMap = nil
	base = s.baseMapping()
	pg.Up = slices.Clone(base[id])
	write(plan)
	next, b, err := applyBalancerPlan(s, sc.BalancerPlan, base)
	if err != nil || next[id][0] != to || len(b.Moves) != 1 || b.Moves[0].From != alt {
		t.Fatal(err, b)
	}
	write("{" + header + fmt.Sprintf(`"old_pg_upmap_items":[%q]}`, id))
	next, b, err = applyBalancerPlan(s, sc.BalancerPlan, base)
	if err != nil || !slices.Equal(next[id], orig) || b.Moves[0].From != alt {
		t.Fatal(err, b)
	}
	write(strings.Replace(plan, fmt.Sprintf(`"to":%d`, to), fmt.Sprintf(`"to":%d`, alt), 1))
	_, b, err = applyBalancerPlan(s, sc.BalancerPlan, base)
	if err != nil || b.Unchanged != 1 || len(b.Moves) != 0 {
		t.Fatal(err, b)
	}
}

func TestPlanSlots(t *testing.T) {
	moves := []planMove{{Objects: 100}, {Bytes: 2e6}, {Objects: 10}}
	for slots, want := range map[int]float64{1: 13, 2: 10, 10: 10} {
		if got, _ := planSlotTime(moves, slots, 1, 10); got != want {
			t.Errorf("%d slots: %v want %v", slots, got, want)
		}
	}
}
