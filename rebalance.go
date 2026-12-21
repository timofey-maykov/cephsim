package main

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Recovery bytes exclude OMAP. Ceph counts recovered keys separately.
type recoveryWork struct {
	Bytes   int64 `json:"bytes"`
	Objects int64 `json:"objects"`
	Keys    int64 `json:"omap_keys"`
}

type BalanceStats struct {
	WorkByPool map[int]recoveryWork `json:"work_by_pool,omitempty"`
	OMAPByPool map[string]OMAPRate  `json:"omap_by_pool,omitempty"`
	OMAPBytes  int64                `json:"omap_bytes,omitempty"`
	OMAPKeys   int64                `json:"omap_keys,omitempty"`
	PlanEpoch  int                  `json:"plan_epoch,omitempty"`
	Unchanged  int                  `json:"unchanged_pgs,omitempty"`
	Moves      []planMove           `json:"moves,omitempty"`
	Before     [2]float64           `json:"fill_before"`
	After      [2]float64           `json:"fill_after"`
	PoolIDs    []int                `json:"pool_ids"`
}

type balanceDisk struct {
	capacity, used int64
	class          string
}

func (d *balanceDisk) fill() float64 { return float64(d.used) / float64(d.capacity) }

func fillRange(disks map[int]*balanceDisk) [2]float64 {
	lo, hi := 1., 0.
	for _, d := range disks {
		lo = min(lo, d.fill())
		hi = max(hi, d.fill())
	}
	return [2]float64{lo, hi}
}

// One move per PG, largest shards first. Keep the original mapping immutable.
func rebalance(s *Snapshot, sc Scenario, base Mapping) (Mapping, *BalanceStats, error) {
	if !(sc.GapPP >= 0 && sc.GapPP <= 100) {
		return nil, nil, fmt.Errorf("-gap-pp: от 0 до 100")
	}
	if len(base) != len(s.PGs) {
		return nil, nil, fmt.Errorf("rebalance: неполный снимок PG")
	}
	var target Pool
	if sc.Pool != "" {
		var err error
		target, err = s.poolByName(sc.Pool)
		if err != nil {
			return nil, nil, err
		}
	}
	domains := map[int]map[int]int{}
	candidates := map[int][]int{}
	disks := map[int]*balanceDisk{}
	p := s.Placement
	for _, pool := range s.Pools {
		if sc.Pool != "" && pool.ID != target.ID {
			continue
		}
		rule := pool.CrushRule
		if domains[rule] != nil {
			continue
		}
		dom, err := p.Crush.LeafDomains(rule)
		if err != nil {
			return nil, nil, err
		}
		domains[rule] = dom
		for id := range dom {
			if id >= len(p.Up) || !p.Exists[id] || !p.Up[id] || p.Weight[id] == 0 {
				continue
			}
			n := s.DF[id]
			if n.KB <= 0 {
				return nil, nil, fmt.Errorf("нет размера osd.%d", id)
			}
			disks[id] = &balanceDisk{n.KB * 1024, n.KBUsed * 1024, s.Class(id)}
			candidates[rule] = append(candidates[rule], id)
		}
		sort.Ints(candidates[rule])
	}
	if len(disks) == 0 {
		return nil, nil, fmt.Errorf("нет доступных OSD")
	}
	stats := &BalanceStats{Before: fillRange(disks), WorkByPool: map[int]recoveryWork{}}
	type piece struct {
		id                   string
		pool                 Pool
		bytes, objects, keys int64
	}
	var work []piece
	next := make(Mapping, len(base))
	for _, pg := range s.PGs {
		id := pg.PGID
		pool := s.Pools[pg.PoolID()]
		set := base[id]
		if !strings.HasPrefix(pg.State+"+", "active+clean+") || len(set) != pool.Size || !slices.Equal(set, pg.Up) || next[id] != nil {
			return nil, nil, fmt.Errorf("rebalance: проверьте снимок и дождитесь active+clean (PG %s, %s)", id, pg.State)
		}
		next[id] = set
		if sc.Pool != "" && pool.ID != target.ID {
			continue
		}
		for _, o := range set {
			if disks[o] == nil || domains[pool.CrushRule][o] >= 0 {
				return nil, nil, fmt.Errorf("PG %s: osd.%d вне правила или недоступен", id, o)
			}
		}
		size := int64(float64(pg.StatSum.NumBytes) * pool.shardFactor())
		if size > 0 {
			work = append(work, piece{id, pool, size, pg.StatSum.NumObjects, pg.StatSum.OMAPKeys})
		}
	}
	sort.Slice(work, func(i, j int) bool {
		if work[i].bytes == work[j].bytes {
			return work[i].id < work[j].id
		}
		return work[i].bytes > work[j].bytes
	})

	for _, pg := range work {
		set := base[pg.id]
		rule := pg.pool.CrushRule
		dom := domains[rule]
		pos, to := -1, -1
		best := 0.
		for i, from := range set {
			a := disks[from]
			if a.used < pg.bytes {
				continue
			}
			for _, id := range candidates[rule] {
				b := disks[id]
				gap := a.fill() - b.fill()
				if gap <= sc.GapPP/100 || a.class != b.class {
					continue
				}
				// Decrease in capacity-weighted variance, normalized by shard bytes.
				gain := 2*gap - float64(pg.bytes)*(1/float64(a.capacity)+1/float64(b.capacity))
				after := float64(b.used+pg.bytes) / float64(b.capacity)
				if gain <= best || float64(a.used-pg.bytes)/float64(a.capacity) <= b.fill() || after >= a.fill() || after >= s.Dump.BackfillFullRatio {
					continue
				}
				conflict := false
				for j, o := range set {
					if i != j && dom[o] == dom[id] {
						conflict = true
						break
					}
				}
				if !conflict {
					pos, to, best = i, id, gain
				}
			}
		}
		if pos < 0 {
			continue
		}
		disks[set[pos]].used -= pg.bytes
		disks[to].used += pg.bytes
		next[pg.id] = slices.Clone(set)
		next[pg.id][pos] = to
		w := stats.WorkByPool[pg.pool.ID]
		w.Bytes += pg.bytes
		w.Objects += pg.objects
		w.Keys += pg.keys
		stats.WorkByPool[pg.pool.ID] = w
		stats.OMAPKeys += pg.keys
	}
	for id := range stats.WorkByPool {
		stats.PoolIDs = append(stats.PoolIDs, id)
	}
	sort.Ints(stats.PoolIDs)
	stats.After = fillRange(disks)
	return next, stats, nil
}
