package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOMAPHistory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		for _, term := range []string{"ceph_pool_recovering_keys_per_sec", "ceph_pg_backfilling", "ceph_pg_recovering", `cluster="demo"`, "[300s]", ">= 1", " / "} {
			if !strings.Contains(q.Get("query"), term) {
				t.Errorf("missing %s", term)
			}
		}
		switch q.Get("start") {
		case "300":
			if q.Get("end") != "3000000" {
				t.Error(q)
			}
			fmt.Fprint(w, `{"status":"success","data":{"result":[
 {"metric":{"pool_id":"1"},"values":[[300,"0"],[600,"NaN"],[900,"+Inf"],[1200,"0.2"],[1500,"300"],[1800,"100"]]},
 {"metric":{"pool_id":"2"},"values":[[1500,"2700"]]},
 {"metric":{"pool_id":"9"},"values":[[1500,"1234"]]}]}}`)
		case "3000300":
			if q.Get("end") != "3000300" {
				t.Error(q)
			}
			fmt.Fprint(w, `{"status":"success","data":{"result":[{"metric":{"pool_id":"1"},"values":[[3000300,"200"]]}]}}`)
		default:
			t.Error(q)
		}
	}))
	defer srv.Close()
	rates, err := calibrateOMAP(srv.Client(), srv.URL, "", `{cluster="demo"}`, time.Unix(3000323, 0), 10001*5*time.Minute, 5*time.Minute, 75, map[string]string{"1": "ssd", "2": "ssd"})
	if err != nil || len(rates) != 2 || rates["1"].Samples != 3 || rates["1"].P25 != 100 || rates["1"].Used != 200 || rates["2"].Used != 2700 || rates["1"].First == rates["1"].Last {
		t.Fatal(rates, err)
	}
}

func TestOMAPPartial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"success","isPartial":true,"data":{"result":[]}}`)
	}))
	defer srv.Close()
	if _, err := calibrateOMAP(srv.Client(), srv.URL, "", "", time.Now(), time.Hour, time.Minute, 75, nil); err == nil {
		t.Fatal("partial response accepted")
	}
}
