package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBalanceMapping(t *testing.T) {
	s := synth(t)
	sc := baseScenario(ActRebalance)
	sc.GapPP = 5
	sc.Pool = "rbd"
	base := s.baseMapping()
	next, b, err := rebalance(s, sc, base)
	if err != nil {
		t.Fatal(err)
	}
	if b.After[1] >= b.Before[1] || b.After[0] <= b.Before[0] {
		t.Fatal(b)
	}
	var bytes int64
	for _, pg := range s.PGs {
		if !slices.Equal(pg.Up, base[pg.PGID]) {
			t.Fatal("snapshot changed")
		}
		set := next[pg.PGID]
		hosts := map[string]bool{}
		changes := 0
		for i, id := range set {
			h := s.Ancestor(id, "host")
			if hosts[h] {
				t.Fatalf("duplicate host in %s", pg.PGID)
			}
			hosts[h] = true
			if pg.Up[i] != id {
				bytes += pg.StatSum.NumBytes
				changes++
			}
		}
		if changes > 1 {
			t.Fatal("multiple moves")
		}
	}
	c, err := Analyze(s, sc, true)
	if err != nil {
		t.Fatal(err)
	}
	r := Finalize(s, c, sc)
	r.Variants = Variants(s, c, sc)
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var plan etaPlan
	if err = json.Unmarshal(raw, &plan); err != nil || plan.MovedBytes != bytes || bytes == 0 || plan.Scenario.Action != ActRebalance || len(plan.Rebalance.PoolIDs) != 1 {
		t.Fatal(err, plan)
	}
	targets, err := plan.targets()
	if err != nil || targets[plan.Rebalance.PoolIDs[0]].Objects != r.MovedObjects || len(plan.Rebalance.WorkByPool) != 1 {
		t.Fatal(targets, err)
	}
	if len(r.Variants) != 3 || r.Variants[0].Time <= r.Variants[2].Time {
		t.Fatal(r.Variants)
	}
	sc.GapPP = 100
	c, err = Analyze(s, sc, true)
	if err != nil || c.MovedBytes != 0 {
		t.Fatal(err)
	}
	s.PGs[0].State = "active+remapped"
	if _, _, err = rebalance(s, sc, base); err == nil {
		t.Fatal("accepted remapped PG")
	}
}

func TestMeasureETA(t *testing.T) {
	t.Setenv("CEPHSIM_PROM_TOKEN", "test")
	start := time.Unix(0, 0).UTC()
	var p etaPlan
	p.Scenario.Action = ActRebalance
	p.Rebalance = &BalanceStats{PoolIDs: []int{2, 7}}
	p.MovedBytes = 1800
	for _, tc := range []struct {
		last            string
		invalid, finish bool
	}{
		{"2", false, true}, {"0", false, false}, {"20", false, false}, {"NaN", true, false}, {"-1", true, false}, {"missing", true, false},
	} {
		t.Run(tc.last, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.URL.Path != "/api/v1/query_range" || q.Get("start") != "60" || q.Get("step") != "60" || q.Get("end") != "180" || !strings.Contains(q.Get("query"), `cluster="demo",pool_id=~"2|7"`) || r.Header.Get("Authorization") != "Bearer test" {
					t.Error(q)
				}
				fmt.Fprint(w, `{"status":"success","data":{"result":[{"metric":{"pool_id":"2"},"values":[[60,"10"],[120,"0"],[180,"0"]]}`)
				if tc.last != "missing" {
					fmt.Fprintf(w, `,{"metric":{"pool_id":"7"},"values":[[60,"0"],[120,"0"],[180,"%s"]]}`, tc.last)
				}
				fmt.Fprint(w, `]}}`)
			}))
			defer srv.Close()
			e, err := measureETA(srv.Client(), srv.URL, `cluster="demo"`, &p, start, start.Add(195*time.Second), 2*time.Minute)
			if (err != nil) != tc.invalid {
				t.Fatal(e, err)
			}
			if err != nil {
				return
			}
			if (e.Finish != nil) != tc.finish {
				t.Fatal(e)
			}
			if tc.finish && (e.Rate != 1 || e.Observed != 720 || e.Remaining != 1080 || e.Finish.Unix() != 1260) {
				t.Fatal(e)
			}
		})
	}
}
