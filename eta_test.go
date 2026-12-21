package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestETARecovery(t *testing.T) {
	start := time.Unix(0, 0).UTC()
	for _, tc := range []struct {
		name, keys, limit      string
		bytes, finish, partial int64
	}{
		{"keys", "2", "omap_keys", 120, 330, 0},
		{"objects", "4", "objects", 120, 300, 0},
		{"bytes", "2", "bytes", 600, 600, 0},
		{"stalled", "0", "omap_keys", 120, 0, 300},
		{"metadata", "2", "omap_keys", 0, 330, 0},
		{"missing", "", "", 120, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p etaPlan
			p.Scenario.Action = ActRebalance
			p.MovedBytes, p.MovedObjects = 1080+tc.bytes, 300
			p.Rebalance = &BalanceStats{PoolIDs: []int{1}, OMAPBytes: 1080, OMAPKeys: 600, Moves: []planMove{{PG: "1.a", Bytes: tc.bytes, OMAPBytes: 1080, Objects: 300, OMAPKeys: 600}}}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query().Get("query")
				last := "1"
				switch {
				case strings.Contains(q, "ceph_pool_recovering_keys_per_sec"):
					last = tc.keys
					if last == "" {
						fmt.Fprint(w, `{"status":"success","data":{"result":[]}}`)
						return
					}
				case strings.Contains(q, "ceph_pool_recovering_bytes_per_sec") && tc.bytes > 0:
				case strings.Contains(q, "ceph_pool_recovering_objects_per_sec"):
				default:
					t.Error(q)
				}
				fmt.Fprintf(w, `{"status":"success","data":{"result":[{"metric":{"pool_id":"1"},"values":[[60,"1"],[120,"%s"]]}]}}`, last)
			}))
			defer srv.Close()
			e, err := measureETA(srv.Client(), srv.URL, `cluster="demo"`, &p, start, start.Add(125*time.Second), time.Minute)
			if tc.keys == "" {
				if err == nil || !strings.Contains(err.Error(), "ceph_pool_recovering_keys_per_sec") {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if e.Planned != tc.bytes || e.Limit != tc.limit || e.Pool != "1" || (e.Finish != nil) != (tc.finish > 0) || (e.PartialFinish != nil) != (tc.partial > 0) || e.Finish != nil && e.Finish.Unix() != tc.finish || e.PartialFinish != nil && e.PartialFinish.Unix() != tc.partial {
				t.Fatalf("%+v", e)
			}
		})
	}
}

func TestETAPools(t *testing.T) {
	var p etaPlan
	p.Scenario.Action = ActRebalance
	p.MovedObjects = 300
	p.Rebalance = &BalanceStats{PoolIDs: []int{1, 2}, WorkByPool: map[int]recoveryWork{1: {Objects: 60}, 2: {Objects: 240}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"success","data":{"result":[{"metric":{"pool_id":"1"},"values":[[60,"10"]]},{"metric":{"pool_id":"2"},"values":[[60,"1"]]}]}}`)
	}))
	defer srv.Close()
	start := time.Unix(0, 0)
	e, err := measureETA(srv.Client(), srv.URL, `cluster="demo"`, &p, start, start.Add(time.Minute), time.Minute)
	if err != nil || e.Finish == nil || e.Finish.Unix() != 240 || e.Pool != "2" || e.Limit != "objects" {
		t.Fatal(e, err)
	}
	p.MovedObjects++
	if _, err := p.targets(); err == nil {
		t.Fatal("inconsistent totals")
	}
}
