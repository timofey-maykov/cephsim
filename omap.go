package main

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"time"
)

// OMAP throughput is pool-specific. Metadata and bucket indexes can have
// very different key sizes and access patterns on the same device class.
type OMAPRate struct {
	Samples    int     `json:"samples"`
	P25        float64 `json:"p25_keys_per_sec"`
	P50        float64 `json:"p50_keys_per_sec"`
	P90        float64 `json:"p90_keys_per_sec"`
	Used       float64 `json:"keys_per_sec"`
	Percentile int     `json:"percentile"`
	First      string  `json:"first_sample"`
	Last       string  `json:"last_sample"`
}

func calibrateOMAP(client *http.Client, url, token, sel string, end time.Time, history, step time.Duration, pct int, pools map[string]string) (map[string]OMAPRate, error) {
	// Deduplicate mgr replicas before dividing. Waiting PGs consume no slot.
	avg := func(metric string) string {
		return fmt.Sprintf("max by (cluster, pool_id) (avg_over_time(%s%s[%ds]))", metric, sel, int(step.Seconds()))
	}
	q := fmt.Sprintf("(%s > 0) / ((%s + %s) >= 1)", avg("ceph_pool_recovering_keys_per_sec"), avg("ceph_pg_backfilling"), avg("ceph_pg_recovering"))
	end = end.Truncate(step)
	start := end.Add(-history).Add(step)
	samples := map[string][]float64{}
	out := map[string]OMAPRate{}
	var cluster string
	// Separate requests keep 5-minute windows even for long histories.
	for !start.After(end) {
		until := start.Add(min(9999, end.Sub(start)/step) * step)
		m, err := promQueryRange(client, url, token, q, start, until, step)
		if err != nil {
			return nil, err
		}
		if m.Partial {
			return nil, fmt.Errorf("неполный ответ VictoriaMetrics")
		}
		for _, series := range m.Data.Result {
			id := series.Metric["pool_id"]
			if _, ok := pools[id]; !ok {
				continue
			}
			if name := series.Metric["cluster"]; name != "" {
				if cluster != "" && cluster != name {
					return nil, fmt.Errorf("-selector охватывает несколько кластеров")
				}
				cluster = name
			}
			stat := out[id]
			for _, v := range series.Values {
				ts, ok := v[0].(float64)
				rate, err := strconv.ParseFloat(fmt.Sprint(v[1]), 64)
				if !ok || err != nil || rate < 1 || math.IsNaN(rate) || math.IsInf(rate, 0) {
					continue
				}
				stamp := time.Unix(int64(ts), 0).UTC().Format(time.RFC3339)
				if stat.Samples == 0 {
					stat.First = stamp
				}
				stat.Last = stamp
				stat.Samples++
				samples[id] = append(samples[id], rate)
			}
			if stat.Samples > 0 {
				out[id] = stat
			}
		}
		start = until.Add(step)
	}
	for id, xs := range samples {
		sort.Float64s(xs)
		st := out[id]
		st.P25 = percentile(xs, 25)
		st.P50, st.P90, st.Used, st.Percentile = percentile(xs, 50), percentile(xs, 90), percentile(xs, pct), pct
		out[id] = st
	}
	return out, nil
}

func omapLines(b *BalanceStats) []string {
	var lines []string
	for _, id := range sortedKeys(b.OMAPByPool) {
		r := b.OMAPByPool[id]
		if r.Used <= 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf("OMAP, пул %s: p%d %.1f ключей/с на PG (p25 %.1f, p50 %.1f, p90 %.1f). Замеров %d, с %.10s по %.10s.", id, r.Percentile, r.Used, r.P25, r.P50, r.P90, r.Samples, r.First, r.Last))
	}
	return lines
}
