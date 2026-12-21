package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Read only the stable fields used by eta. Reports also contain display-only values.
type etaPlan struct {
	Scenario struct {
		Action string `json:"action"`
	} `json:"scenario"`
	Rebalance  *BalanceStats `json:"rebalance"`
	MovedBytes int64         `json:"moved_bytes"`
}

type estimate struct {
	AsOf          time.Time  `json:"as_of"`
	WindowSeconds int64      `json:"window_seconds"`
	Planned       int64      `json:"planned_bytes"`
	Observed      int64      `json:"recovery_bytes"`
	Remaining     int64      `json:"remaining_bytes"`
	Rate          float64    `json:"bytes_per_second"`
	Finish        *time.Time `json:"estimated_finish,omitempty"`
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
	fmt.Printf("Данные на %s\n", e.AsOf.Format(time.RFC3339))
	fmt.Printf("План %s · recovery с запуска %s · остаток ~%s\nСредняя скорость за %s: %.2f MB/s\n", bytesH(e.Planned), bytesH(e.Observed), bytesH(e.Remaining), dur(time.Duration(e.WindowSeconds)*time.Second), e.Rate/1e6)
	if e.Finish != nil {
		fmt.Printf("Осталось ~%s · ETA %s\n", dur(e.Finish.Sub(e.AsOf)), e.Finish.Format(time.RFC3339))
	} else {
		fmt.Println(e.Status)
	}
	fmt.Println(e.Warning)
	return nil
}

func measureETA(client *http.Client, url, sel string, plan *etaPlan, start, now time.Time, window time.Duration) (*estimate, error) {
	if plan.Scenario.Action != ActRebalance || plan.Rebalance == nil || len(plan.Rebalance.PoolIDs) == 0 || plan.MovedBytes <= 0 {
		return nil, fmt.Errorf("нужен план rebalance с ненулевым объёмом")
	}
	// Integrate complete, non-overlapping one-minute buckets starting at launch.
	const step = time.Minute
	n := int(now.Sub(start) / step)
	if n < 1 || n > 10000 || window < step || window%step != 0 {
		return nil, fmt.Errorf("с запуска должно пройти от 1 до 10000 минут, -window задаётся целыми минутами")
	}
	end := start.Add(time.Duration(n) * step)
	w := min(n, int(window/step))
	ids := map[string]bool{}
	var pools []string
	for _, id := range plan.Rebalance.PoolIDs {
		k := strconv.Itoa(id)
		ids[k] = true
		pools = append(pools, k)
	}
	q := fmt.Sprintf(`max by (cluster, pool_id) (avg_over_time(ceph_pool_recovering_bytes_per_sec{%s,pool_id=~"%s"}[1m]))`, sel, strings.Join(pools, "|"))
	m, err := promQueryRange(client, url, os.Getenv("CEPHSIM_PROM_TOKEN"), q, start.Add(step), end, step)
	if err != nil {
		return nil, err
	}
	var total, recent float64
	var cluster string
	for _, series := range m.Data.Result {
		if name := series.Metric["cluster"]; name != "" {
			if cluster != "" && cluster != name {
				return nil, fmt.Errorf("-selector охватывает несколько кластеров")
			}
			cluster = name
		}
		id := series.Metric["pool_id"]
		if !ids[id] || len(series.Values) != n {
			return nil, fmt.Errorf("неполный или неожиданный ряд для pool_id=%q, проверьте -selector и сбор метрик", id)
		}
		delete(ids, id)
		for i, sample := range series.Values {
			ts, ok := sample[0].(float64)
			v, err := strconv.ParseFloat(fmt.Sprint(sample[1]), 64)
			if !ok || ts != float64(start.Unix()+int64(i+1)*60) || err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("некорректная точка метрики pool_id=%s", id)
			}
			total += v * 60
			if i >= n-w {
				recent += v
			}
		}
	}
	if len(ids) > 0 {
		return nil, fmt.Errorf("нет ceph_pool_recovering_bytes_per_sec для пулов %v, проверьте -selector", sortedKeys(ids))
	}
	if total >= math.MaxInt64 {
		return nil, fmt.Errorf("слишком большой объём recovery")
	}
	e := &estimate{AsOf: end, WindowSeconds: int64(w) * 60, Planned: plan.MovedBytes, Observed: int64(total), Rate: recent / float64(w), Warning: "Оценка по плану. Метрика включает все recovery в выбранных пулах. Проверьте состояние через ceph -s и ceph balancer status."}
	e.Remaining = max(0, e.Planned-e.Observed)
	switch {
	case e.Remaining == 0:
		e.Status = "Плановый объём достигнут. Завершение балансировки не подтверждено."
	case e.Rate == 0:
		e.Status = "За последнее окно нет переноса, ETA неизвестно."
	default:
		seconds := math.Ceil(float64(e.Remaining) / e.Rate)
		if seconds >= float64(math.MaxInt64)/1e9 {
			return nil, fmt.Errorf("скорость слишком мала для оценки ETA")
		}
		finish := end.Add(time.Duration(seconds) * time.Second)
		e.Finish = &finish
		e.Status = "Оценка по скорости recovery"
	}
	return e, nil
}
