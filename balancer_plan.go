package main

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

type balancerDump struct {
	FSID  string         `json:"fsid"`
	Epoch int            `json:"epoch"`
	Crush map[string]any `json:"crush"`
	New   []struct {
		PG       string `json:"pgid"`
		Mappings []struct {
			From *int `json:"from"`
			To   *int `json:"to"`
		} `json:"mappings"`
	} `json:"new_pg_upmap_items"`
	Old          []string `json:"old_pg_upmap_items"`
	Full         []any    `json:"new_pg_upmap"`
	Removed      []any    `json:"old_pg_upmap"`
	Primaries    []any    `json:"new_pg_upmap_primaries"`
	OldPrimaries []any    `json:"old_pg_upmap_primaries"`
	Weights      []any    `json:"new_weight"`
}

type planMove struct {
	keyRate   float64
	PG        string `json:"pgid"`
	From      int    `json:"from"`
	To        int    `json:"to"`
	Bytes     int64  `json:"bytes"`
	Objects   int64  `json:"objects"`
	OMAPBytes int64  `json:"omap_bytes"`
	OMAPKeys  int64  `json:"omap_keys"`
}

// A new pg_upmap_items entry replaces all previous mappings of the PG.
// Recompute from CRUSH, then compare to the current up set. Never edit the snapshot.
func applyBalancerPlan(s *Snapshot, file string, base Mapping) (Mapping, *BalanceStats, error) {
	var d balancerDump
	if err := readJSON("", file, &d); err != nil {
		return nil, nil, fmt.Errorf("ceph balancer dump: %w", err)
	}
	if d.FSID == "" || d.FSID != s.Dump.FSID {
		return nil, nil, fmt.Errorf("FSID плана и снимка не совпадают")
	}
	if d.Epoch <= 0 || d.Epoch > s.Dump.Epoch+1 {
		return nil, nil, fmt.Errorf("проверьте epoch плана %d и снимка %d", d.Epoch, s.Dump.Epoch)
	}
	if len(d.Full)+len(d.Removed)+len(d.Primaries)+len(d.OldPrimaries)+len(d.Weights) > 0 || len(d.New)+len(d.Old) == 0 {
		return nil, nil, fmt.Errorf("нужен план upmap с изменениями pg_upmap_items без других типов переносов")
	}
	if len(d.Crush) > 0 {
		var current map[string]any
		if err := readJSON(s.Dir, fCrush, &current); err != nil {
			return nil, nil, err
		}
		if !reflect.DeepEqual(d.Crush, current) {
			return nil, nil, fmt.Errorf("CRUSH-карта плана отличается от снимка, обновите план или снимок")
		}
	}
	updates := map[string][][2]int{}
	for _, id := range d.Old {
		if _, ok := updates[id]; ok || len(s.Placement.UpmapItems[id]) == 0 {
			return nil, nil, fmt.Errorf("PG %s: некорректное удаление pg_upmap_items", id)
		}
		updates[id] = nil
	}
	for _, item := range d.New {
		if _, ok := updates[item.PG]; ok || len(item.Mappings) == 0 {
			return nil, nil, fmt.Errorf("PG %s: повторное или пустое изменение", item.PG)
		}
		for _, m := range item.Mappings {
			if m.From == nil || m.To == nil {
				return nil, nil, fmt.Errorf("PG %s: нужны from и to", item.PG)
			}
			updates[item.PG] = append(updates[item.PG], [2]int{*m.From, *m.To})
		}
	}
	pgStats := make(map[string]PGStat, len(s.PGs))
	for _, pg := range s.PGs {
		if _, dup := pgStats[pg.PGID]; dup || !strings.HasPrefix(pg.State+"+", "active+clean+") || !slices.Equal(pg.Up, base[pg.PGID]) || len(pg.Up) != s.Pools[pg.PoolID()].Size {
			return nil, nil, fmt.Errorf("PG %s: нужен согласованный снимок active+clean (%s)", pg.PGID, pg.State)
		}
		pgStats[pg.PGID] = pg
	}
	if len(pgStats) != len(base) {
		return nil, nil, fmt.Errorf("неполный снимок PG")
	}
	b := &BalanceStats{PlanEpoch: d.Epoch}
	next := maps.Clone(base)
	raw := *s.Placement
	raw.UpmapItems = nil
	pools := map[int]bool{}
	domains := map[int]map[int]int{}
	for _, id := range sortedKeys(updates) {
		pg, ok := pgStats[id]
		if !ok {
			return nil, nil, fmt.Errorf("PG %s из плана отсутствует в снимке", id)
		}
		pool := s.Pools[pg.PoolID()]
		_, hex, _ := strings.Cut(id, ".")
		ps, err := strconv.ParseUint(hex, 16, 32)
		if err != nil {
			return nil, nil, fmt.Errorf("неверный PG ID %s", id)
		}
		set := raw.UpSet(pool, uint32(ps))
		if len(set) != pool.Size {
			return nil, nil, fmt.Errorf("PG %s: неполный исходный набор OSD", id)
		}
		for _, pair := range updates[id] {
			from, to := pair[0], pair[1]
			i := slices.Index(set, from)
			if i < 0 || contains(set, to) || !raw.okOSD(to) || !raw.Up[to] || raw.Weight[to] == 0 || s.DF[to].KB <= 0 {
				return nil, nil, fmt.Errorf("PG %s: перенос osd.%d на osd.%d неприменим к снимку", id, from, to)
			}
			set[i] = to
		}
		if slices.Equal(set, base[id]) {
			b.Unchanged++
			continue
		}
		dom := domains[pool.CrushRule]
		if dom == nil {
			dom, err = raw.Crush.LeafDomains(pool.CrushRule)
			if err != nil {
				return nil, nil, err
			}
			domains[pool.CrushRule] = dom
		}
		seen := map[int]bool{}
		for i, to := range set {
			domain, exists := dom[to]
			if !exists || seen[domain] || s.DF[to].KB <= 0 {
				return nil, nil, fmt.Errorf("PG %s: проверьте домен отказа и состояние osd.%d", id, to)
			}
			seen[domain] = true
			from := base[id][i]
			if from == to {
				continue
			}
			if contains(base[id], to) || contains(set, from) || s.DF[from].KB <= 0 {
				return nil, nil, fmt.Errorf("PG %s: неподдерживаемая перестановка OSD", id)
			}
			b.Moves = append(b.Moves, planMove{PG: id, From: from, To: to, Bytes: int64(float64(pg.StatSum.NumBytes) * pool.shardFactor()), Objects: pg.StatSum.NumObjects, OMAPBytes: pg.StatSum.OMAPBytes, OMAPKeys: pg.StatSum.OMAPKeys})
			b.OMAPBytes += pg.StatSum.OMAPBytes
			b.OMAPKeys += pg.StatSum.OMAPKeys
			pools[pool.ID] = true
		}
		next[id] = set
	}
	for id := range pools {
		b.PoolIDs = append(b.PoolIDs, id)
	}
	slices.Sort(b.PoolIDs)
	return next, b, nil
}

// A single PG occupies one slot, even if the OSD permits more parallel backfills.
// Estimate each direction independently, assigning PGs to the next free slot.
func planSlotTime(moves []planMove, backfills int, mbps, ops float64) (float64, string) {
	slots := make([]float64, min(max(1, backfills), len(moves)))
	var longest float64
	var limit string
	for _, m := range moves {
		i := 0
		for j, t := range slots {
			if t < slots[i] {
				i = j
			}
		}
		seconds, why := float64(m.Bytes+m.OMAPBytes)/(mbps*1e6), "bytes"
		if ops > 0 && float64(m.Objects)/ops > seconds {
			seconds, why = float64(m.Objects)/ops, "objects"
		}
		// Throughput metrics describe the same recovery, so use the slowest limit.
		if m.keyRate > 0 && float64(m.OMAPKeys)/m.keyRate > seconds {
			seconds, why = float64(m.OMAPKeys)/m.keyRate, "omap"
		}
		slots[i] += seconds
		if slots[i] > longest {
			longest, limit = slots[i], why
		}
	}
	return longest, limit
}
