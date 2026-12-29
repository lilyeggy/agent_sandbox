package metrics

import (
	"math"
	"sort"
	"sync"
	"time"
)

type Record struct {
	Workspace       string             `json:"workspace,omitempty"`
	Spec            string             `json:"spec,omitempty"`
	Command         any                `json:"command,omitempty"`
	ComputeID       string             `json:"compute_id,omitempty"`
	WarmHit         bool               `json:"warm_hit"`
	AttachBreakdown map[string]float64 `json:"attach_breakdown,omitempty"`
	AttachMs        *float64           `json:"attach_ms"`
	FirstOutputMs   *float64           `json:"first_output_ms"`
	ExecMs          *float64           `json:"exec_ms"`
	HandoffMs       *float64           `json:"handoff_ms"`
	ExitCode        int                `json:"exit_code"`
	TimedOut        bool               `json:"timed_out"`
	Truncated       bool               `json:"truncated"`
	Kept            bool               `json:"kept"`
	WallMs          *float64           `json:"wall_ms,omitempty"`
	Ts              float64            `json:"ts"`
}

type Stats struct {
	Avg *float64 `json:"avg"`
	P50 *float64 `json:"p50"`
	P99 *float64 `json:"p99"`
	Max *float64 `json:"max"`
}

type Summary struct {
	Count         int      `json:"count"`
	WarmHitRate   *float64 `json:"warm_hit_rate"`
	AttachMs      Stats    `json:"attach_ms"`
	FirstOutputMs Stats    `json:"first_output_ms"`
	ExecMs        Stats    `json:"exec_ms"`
	HandoffMs     Stats    `json:"handoff_ms"`
}

type Metrics struct {
	mu      sync.Mutex
	records []Record
}

func (m *Metrics) Add(rec Record) {
	if rec.Ts == 0 {
		rec.Ts = float64(time.Now().UnixNano()) / 1e9
	}
	m.mu.Lock()
	m.records = append(m.records, rec)
	m.mu.Unlock()
}

func (m *Metrics) Records() []Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Record, len(m.records))
	copy(out, m.records)
	return out
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func ptr(v float64) *float64 { return &v }

func pct(vals []float64, p float64) *float64 {
	if len(vals) == 0 {
		return nil
	}
	k := int(math.Ceil(p/100.0*float64(len(vals)))) - 1
	if k < 0 {
		k = 0
	}
	if k >= len(vals) {
		k = len(vals) - 1
	}
	return ptr(round2(vals[k]))
}

func stats(vals []float64) Stats {
	if len(vals) == 0 {
		return Stats{}
	}
	sorted := append([]float64(nil), vals...)
	sort.Float64s(sorted)
	sum := 0.0
	for _, v := range sorted {
		sum += v
	}
	return Stats{
		Avg: ptr(round2(sum / float64(len(sorted)))),
		P50: pct(sorted, 50),
		P99: pct(sorted, 99),
		Max: ptr(round2(sorted[len(sorted)-1])),
	}
}

func (m *Metrics) Summary() Summary {
	recs := m.Records()
	var attach, firstOut, execMs, handoff []float64
	hits := 0
	for _, r := range recs {
		if r.WarmHit {
			hits++
		}
		if r.AttachMs != nil {
			attach = append(attach, *r.AttachMs)
		}
		if r.FirstOutputMs != nil {
			firstOut = append(firstOut, *r.FirstOutputMs)
		}
		if r.ExecMs != nil {
			execMs = append(execMs, *r.ExecMs)
		}
		if r.HandoffMs != nil {
			handoff = append(handoff, *r.HandoffMs)
		}
	}
	s := Summary{
		Count:         len(recs),
		AttachMs:      stats(attach),
		FirstOutputMs: stats(firstOut),
		ExecMs:        stats(execMs),
		HandoffMs:     stats(handoff),
	}
	if len(recs) > 0 {
		s.WarmHitRate = ptr(round2(float64(hits) / float64(len(recs))))
	}
	return s
}
