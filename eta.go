package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Read only the stable fields used by eta. Reports also contain display-only values.
type etaPlan struct {
	Scenario struct {
		Action string `json:"action"`
	} `json:"scenario"`
	Rebalance    *BalanceStats `json:"rebalance"`
	MovedObjects int64         `json:"moved_objects"`
	MovedBytes   int64         `json:"moved_bytes"`
}

type etaProgress struct {
	Pool      string  `json:"pool_id,omitempty"`
	Metric    string  `json:"metric"`
	Planned   int64   `json:"planned"`
	Observed  int64   `json:"observed"`
	Remaining int64   `json:"remaining"`
	Rate      float64 `json:"per_second"`
	Seconds   *int64  `json:"remaining_seconds,omitempty"`
}

type estimate struct {
	Progress []etaProgress `json:"progress"`
	Limit    string        `json:"limiting_metric,omitempty"`
	Pool     string        `json:"limiting_pool_id,omitempty"`

	AsOf          time.Time  `json:"as_of"`
	WindowSeconds int64      `json:"window_seconds"`
	Planned       int64      `json:"planned_bytes"`
	Observed      int64      `json:"recovery_bytes"`
	Remaining     int64      `json:"remaining_bytes"`
	Rate          float64    `json:"bytes_per_second"`
	Finish        *time.Time `json:"estimated_finish,omitempty"`
	PartialFinish *time.Time `json:"partial_estimated_finish,omitempty"`
	Status        string     `json:"status"`
	Warning       string     `json:"warning"`
}

func cmdETA(args []string) error {
	fs := flag.NewFlagSet("eta", flag.ExitOnError)
	file := fs.String("plan", "", "JSON из simulate -action rebalance -format json")
	prom := fs.String("prometheus", "", "URL Prometheus или VictoriaMetrics")
	sel := fs.String("selector", "", "селектор одного кластера без фигурных скобок")
	start := fs.String("start", "", "время запуска в RFC3339 с часовым поясом")
	window := fs.Duration("window", 30*time.Minute, "окно скорости")
	format := fs.String("format", "text", "text | json")
	fs.Parse(args)
	if *file == "" || *prom == "" || strings.TrimSpace(*sel) == "" || (*format != "text" && *format != "json") {
		return fmt.Errorf("eta: нужны -plan, -prometheus, -selector и -start, формат text или json")
	}
	t, err := time.Parse(time.RFC3339, *start)
	if err != nil {
		return fmt.Errorf("-start: %w", err)
	}
	var plan etaPlan
	if err := readJSON("", *file, &plan); err != nil {
		return err
	}
	e, err := measureETA(&http.Client{Timeout: time.Minute}, *prom, *sel, &plan, t, time.Now().In(t.Location()), *window)
	if err != nil {
		return err
	}
	if *format == "json" {
		return json.NewEncoder(os.Stdout).Encode(e)
	}
	fmt.Printf("Данные на %s · окно скорости %s\n", e.AsOf.Format(time.RFC3339), dur(time.Duration(e.WindowSeconds)*time.Second))
	for _, p := range e.Progress {
		amount := func(n int64) string { return num(int(n)) }
		speed := fmt.Sprintf("%.4g об./с", p.Rate)
		if p.Metric == "omap_keys" {
			speed = fmt.Sprintf("%.4g ключей/с", p.Rate)
		}
		if p.Metric == "bytes" {
			amount = bytesH
			speed = fmt.Sprintf("%.4g MB/s", p.Rate/1e6)
		}
		left := "нет движения"
		if p.Remaining == 0 {
			left = "план достигнут"
		} else if p.Seconds != nil {
			left = dur(time.Duration(*p.Seconds) * time.Second)
		}
		fmt.Printf("%s · %s из %s · остаток %s · %s · %s\n", etaLabel(p.Metric, p.Pool), amount(p.Observed), amount(p.Planned), amount(p.Remaining), speed, left)
	}
	if e.Finish != nil {
		fmt.Printf("Осталось ~%s · ETA %s · ограничение по метрике «%s»\n", dur(e.Finish.Sub(e.AsOf)), e.Finish.Format(time.RFC3339), etaLabel(e.Limit, e.Pool))
	} else {
		fmt.Println(e.Status)
		if e.PartialFinish != nil {
			fmt.Printf("По метрикам с ненулевой скоростью осталось ~%s, до %s. Это оценка только для части работ.\n", dur(e.PartialFinish.Sub(e.AsOf)), e.PartialFinish.Format(time.RFC3339))
		}
	}
	fmt.Println(e.Warning)
	return nil
}

func etaLabel(metric, pool string) string {
	label := map[string]string{"bytes": "Данные", "objects": "Объекты", "omap_keys": "Ключи OMAP"}[metric]
	if pool != "" {
		label += " (пул " + pool + ")"
	}
	return label
}

// Plans from v0.3 include the transfer list. Older simulations only
// have cluster totals, so retain their aggregate pool query.
func (p *etaPlan) targets() (map[int]recoveryWork, error) {
	b := p.Rebalance
	if p.Scenario.Action != "rebalance" || b == nil || len(b.PoolIDs) == 0 || p.MovedBytes < 0 || b.OMAPBytes < 0 || p.MovedBytes < b.OMAPBytes || p.MovedObjects < 0 || b.OMAPKeys < 0 {
		return nil, fmt.Errorf("нужен корректный план rebalance")
	}
	total := recoveryWork{p.MovedBytes - b.OMAPBytes, p.MovedObjects, b.OMAPKeys}
	if total == (recoveryWork{}) {
		return nil, fmt.Errorf("нет данных, объектов или ключей для переноса")
	}
	ids := map[int]bool{}
	for _, id := range b.PoolIDs {
		if id < 0 || ids[id] {
			return nil, fmt.Errorf("некорректный pool_id %d", id)
		}
		ids[id] = true
	}
	byPool := b.WorkByPool
	if len(b.Moves) > 0 {
		byPool = map[int]recoveryWork{}
		for _, m := range b.Moves {
			pool, _, ok := strings.Cut(m.PG, ".")
			id, err := strconv.Atoi(pool)
			if !ok || err != nil || !ids[id] || m.Bytes < 0 || m.Objects < 0 || m.OMAPKeys < 0 {
				return nil, fmt.Errorf("некорректный перенос PG %q", m.PG)
			}
			v := byPool[id]
			v.Bytes += m.Bytes
			v.Objects += m.Objects
			v.Keys += m.OMAPKeys
			byPool[id] = v
		}
	}
	if len(byPool) == 0 {
		if len(ids) == 1 {
			return map[int]recoveryWork{b.PoolIDs[0]: total}, nil
		}
		return map[int]recoveryWork{-1: total}, nil
	}
	left := total
	for id, v := range byPool {
		if !ids[id] || v.Bytes < 0 || v.Objects < 0 || v.Keys < 0 || v.Bytes > left.Bytes || v.Objects > left.Objects || v.Keys > left.Keys {
			return nil, fmt.Errorf("проверьте объём переноса пула %d", id)
		}
		left.Bytes -= v.Bytes
		left.Objects -= v.Objects
		left.Keys -= v.Keys
	}
	if left != (recoveryWork{}) || len(ids) != len(byPool) {
		return nil, fmt.Errorf("сумма переносов по пулам не совпадает с планом")
	}
	return byPool, nil
}

type etaWindow struct {
	start, end time.Time
	n, w       int
	cluster    string
}

type measurement struct{ total, recent float64 }

// Each point is the average rate over one complete minute since launch.
func (win *etaWindow) read(m *promMatrix, pools []string) (map[string]measurement, error) {
	if m.Partial {
		return nil, fmt.Errorf("неполный ответ VictoriaMetrics")
	}
	missing := map[string]bool{}
	for _, id := range pools {
		missing[id] = true
	}
	out := map[string]measurement{}
	for _, series := range m.Data.Result {
		if name := series.Metric["cluster"]; name != "" {
			if win.cluster != "" && win.cluster != name {
				return nil, fmt.Errorf("-selector охватывает несколько кластеров")
			}
			win.cluster = name
		}
		id := series.Metric["pool_id"]
		if !missing[id] || len(series.Values) != win.n {
			return nil, fmt.Errorf("неполный или неожиданный ряд для pool_id=%q", id)
		}
		delete(missing, id)
		var a measurement
		for i, sample := range series.Values {
			ts, ok := sample[0].(float64)
			v, err := strconv.ParseFloat(fmt.Sprint(sample[1]), 64)
			if !ok || ts != float64(win.start.Unix()+int64(i+1)*60) || err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("некорректная точка метрики pool_id=%s", id)
			}
			a.total += v * 60
			if i >= win.n-win.w {
				a.recent += v
			}
		}
		out[id] = a
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("нет данных для пулов %v, проверьте -selector и сбор метрик", sortedKeys(missing))
	}
	return out, nil
}

func measureETA(client *http.Client, url, sel string, plan *etaPlan, start, now time.Time, window time.Duration) (*estimate, error) {
	targets, err := plan.targets()
	if err != nil {
		return nil, err
	}
	n := int(now.Sub(start) / time.Minute)
	if n < 1 || n > 10000 || window < time.Minute || window%time.Minute != 0 {
		return nil, fmt.Errorf("с запуска должно пройти от 1 до 10000 минут, -window задаётся целыми минутами")
	}
	win := etaWindow{start: start, end: start.Add(time.Duration(n) * time.Minute), n: n, w: min(n, int(window/time.Minute))}
	e := &estimate{AsOf: win.end, WindowSeconds: int64(win.w) * 60, Warning: "Метрики включают весь recovery в выбранных пулах. Проверьте состояние через ceph -s и ceph balancer status."}
	_, aggregate := targets[-1]
	if aggregate {
		e.Warning += " В старом плане нет разбивки по пулам. Прогресс считается суммарно."
	}
	ids := slices.Clone(plan.Rebalance.PoolIDs)
	slices.Sort(ids)
	for _, metric := range []struct {
		key, name string
		amount    func(recoveryWork) int64
	}{
		{"bytes", "ceph_pool_recovering_bytes_per_sec", func(v recoveryWork) int64 { return v.Bytes }},
		{"objects", "ceph_pool_recovering_objects_per_sec", func(v recoveryWork) int64 { return v.Objects }},
		{"omap_keys", "ceph_pool_recovering_keys_per_sec", func(v recoveryWork) int64 { return v.Keys }},
	} {
		var pools []string
		planned := map[string]int64{}
		for _, id := range ids {
			key := strconv.Itoa(id)
			amount := metric.amount(targets[id])
			if aggregate {
				amount = metric.amount(targets[-1])
			}
			if amount > 0 {
				pools = append(pools, key)
				planned[key] = amount
			}
		}
		if len(pools) == 0 {
			continue
		}
		q := fmt.Sprintf(`max by (cluster, pool_id) (avg_over_time(%s{%s,pool_id=~"%s"}[1m]))`, metric.name, sel, strings.Join(pools, "|"))
		m, err := promQueryRange(client, url, os.Getenv("CEPHSIM_PROM_TOKEN"), q, start.Add(time.Minute), win.end, time.Minute)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", metric.name, err)
		}
		data, err := win.read(m, pools)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", metric.name, err)
		}
		if aggregate {
			var combined measurement
			for _, id := range pools {
				combined.total += data[id].total
				combined.recent += data[id].recent
			}
			data[""] = combined
			planned[""] = metric.amount(targets[-1])
			pools = []string{""}
		}
		for _, pool := range pools {
			a := data[pool]
			if a.total >= math.MaxInt64 {
				return nil, fmt.Errorf("слишком большое значение %s", metric.name)
			}
			p := etaProgress{Pool: pool, Metric: metric.key, Planned: planned[pool], Observed: int64(a.total), Rate: a.recent / float64(win.w)}
			p.Remaining = max(0, p.Planned-p.Observed)
			if p.Metric == "bytes" {
				if p.Observed > math.MaxInt64-e.Observed {
					return nil, fmt.Errorf("слишком большой объём recovery")
				}
				e.Planned += p.Planned
				e.Observed += p.Observed
				e.Remaining += p.Remaining
				e.Rate += p.Rate
			}
			e.Progress = append(e.Progress, p)
		}
	}
	if err := e.forecast(); err != nil {
		return nil, err
	}
	return e, nil
}

// The three gauges describe concurrent work. A pool cannot finish
// until all its outstanding quantities have been processed.
func (e *estimate) forecast() error {
	var longest int64
	var stalled []string
	for i := range e.Progress {
		p := &e.Progress[i]
		if p.Remaining > 0 && p.Rate == 0 {
			if len(stalled) == 0 {
				e.Limit, e.Pool = p.Metric, p.Pool
			}
			stalled = append(stalled, etaLabel(p.Metric, p.Pool))
			continue
		}
		var seconds int64
		if p.Remaining > 0 {
			t := math.Ceil(float64(p.Remaining) / p.Rate)
			if t >= float64(math.MaxInt64)/1e9 {
				return fmt.Errorf("скорость слишком мала для оценки ETA")
			}
			seconds = int64(t)
		}
		p.Seconds = &seconds
		if seconds > longest {
			longest = seconds
			if len(stalled) == 0 {
				e.Limit, e.Pool = p.Metric, p.Pool
			}
		}
	}
	finish := e.AsOf.Add(time.Duration(longest) * time.Second)
	switch {
	case len(stalled) > 0:
		e.Status = fmt.Sprintf("Общий срок пока неизвестен. За последнее окно нет прогресса (%s).", strings.Join(stalled, ", "))
		if longest > 0 {
			e.PartialFinish = &finish
		}
	case longest == 0:
		e.Status = "Плановые значения достигнуты. Завершение балансировки не подтверждено."
	default:
		e.Finish = &finish
		e.Status = "Оценка по скорости recovery"
	}
	return nil
}
