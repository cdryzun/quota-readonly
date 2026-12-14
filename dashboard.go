package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const dashboardRanges = 7

// Keep the ledger's reporting day independent of the host's timezone.
var ledgerZone = time.FixedZone("UTC+9", 9*60*60)

type ledgerTotals struct {
	Calls     int64   `json:"calls"`
	Errors    int64   `json:"errors"`
	Input     int64   `json:"input"`
	Output    int64   `json:"output"`
	CacheRead int64   `json:"cache_read"`
	Cost      float64 `json:"cost"`
	Unpriced  int64   `json:"unpriced"`
}

func (t *ledgerTotals) add(v ledgerTotals) {
	t.Calls += v.Calls
	t.Errors += v.Errors
	t.Input += v.Input
	t.Output += v.Output
	t.CacheRead += v.CacheRead
	t.Cost += v.Cost
	t.Unpriced += v.Unpriced
}
func (t ledgerTotals) matches(v ledgerTotals) bool {
	if math.Abs(t.Cost-v.Cost) > 1e-7*math.Max(1, math.Abs(v.Cost)) {
		return false
	}
	t.Cost = v.Cost
	return t == v
}
func (t ledgerTotals) hitRate() (float64, bool) {
	base := t.Input + t.CacheRead
	if base == 0 {
		return 0, false
	}
	return 100 * float64(t.CacheRead) / float64(base), true
}

type dashboardTotals struct {
	ledgerTotals
	CacheHitRate float64 `json:"cache_hit_rate"`
	HasCache     bool    `json:"has_cache"`
}
type dashboardPoint struct {
	ledgerTotals
	Date  string `json:"date"`
	Label string `json:"label"`
}
type dashboardShare struct {
	ledgerTotals
	ID        string  `json:"id"`
	CacheRate float64 `json:"cache_rate,omitempty"`
	HasCache  bool    `json:"has_cache,omitempty"`
}
type dashboardRange struct {
	Days      int              `json:"days"`
	Totals    dashboardTotals  `json:"totals"`
	Codex     dashboardTotals  `json:"codex"`
	Daily     []dashboardPoint `json:"daily"`
	Models    []dashboardShare `json:"models"`
	Agents    []dashboardShare `json:"agents"`
	Providers []dashboardShare `json:"providers"`
}
type dashboardPayload struct {
	GeneratedAt    string                    `json:"generated_at"`
	Updated        string                    `json:"updated"`
	Stale          bool                      `json:"stale"`
	Ranges         map[string]dashboardRange `json:"ranges"`
	NextRefreshAt  string                    `json:"next_refresh_at"`
	RefreshSeconds int                       `json:"refresh_seconds"`
}
type ledgerResponse struct {
	ledgerTotals
	By   map[string][]dashboardShare `json:"by"`
	Rows []ledgerRow                 `json:"rows"`
}

// Rows are newest first. Keep only the fields needed to roll later additions
// back to the discovery response's timestamp. Never publish raw ledger rows.
type ledgerRow struct {
	Time      time.Time `json:"t"`
	Agent     string    `json:"agent"`
	Provider  string    `json:"provider"`
	Input     int64     `json:"in"`
	Output    int64     `json:"out"`
	CacheRead int64     `json:"cache_read"`
	Status    int       `json:"status"`
	Error     string    `json:"err"`
	HandedOn  bool      `json:"handed_on"`
	Rejected  bool      `json:"rejected"`
	Cost      float64   `json:"cost"`
	Priced    bool      `json:"priced"`
}

func (r ledgerRow) decrement() ledgerTotals {
	var v ledgerTotals
	if r.Rejected || r.Provider == "" && r.Status >= 400 {
		return v
	}
	if !r.HandedOn {
		v.Calls = -1
		if r.Status >= 400 || r.Error != "" {
			v.Errors = -1
		}
	}
	v.Input = -r.Input
	v.Output = -r.Output
	v.CacheRead = -r.CacheRead
	if r.Priced {
		v.Cost = -r.Cost
	} else if r.Input+r.Output > 0 {
		v.Unpriced = -1
	}
	return v
}
func (d *ledgerResponse) align(cutoff time.Time, want ledgerTotals) bool {
	if d.ledgerTotals.matches(want) {
		return true
	}
	if cutoff.IsZero() {
		return false
	}
	for _, r := range d.Rows {
		if !r.Time.After(cutoff) {
			break
		}
		v := r.decrement()
		if v == (ledgerTotals{}) {
			continue
		}
		d.add(v)
		for dim, id := range map[string]string{"agent": r.Agent, "provider": r.Provider} {
			found := false
			for j := range d.By[dim] {
				item := &d.By[dim][j]
				if item.ID == id {
					item.add(v)
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	}
	return d.ledgerTotals.matches(want)
}

func (s *server) ledger(ctx context.Context, period, model string) (ledgerResponse, error) {
	q := url.Values{"period": {period}, "tz": {"Asia/Tokyo"}, "limit": {"1"}}
	if model != "" {
		q.Set("model", model)
		q.Set("limit", "64")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.MagpieURL+"/v1/magpie/usage/requests?"+q.Encode(), nil)
	if err != nil {
		return ledgerResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.MagpieKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return ledgerResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ledgerResponse{}, fmt.Errorf("ledger returned %d", resp.StatusCode)
	}
	var d ledgerResponse
	var wire struct {
		*ledgerResponse
		Calls     *int64   `json:"calls"`
		Errors    *int64   `json:"errors"`
		Input     *int64   `json:"input"`
		Output    *int64   `json:"output"`
		CacheRead *int64   `json:"cache_read"`
		Cost      *float64 `json:"cost"`
		Unpriced  *int64   `json:"unpriced"`
	}
	wire.ledgerResponse = &d
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		return d, err
	}
	if wire.Calls == nil || wire.Errors == nil || wire.Input == nil || wire.Output == nil || wire.CacheRead == nil || wire.Cost == nil || wire.Unpriced == nil {
		return d, fmt.Errorf("ledger is missing totals")
	}
	d.ledgerTotals = ledgerTotals{*wire.Calls, *wire.Errors, *wire.Input, *wire.Output, *wire.CacheRead, *wire.Cost, *wire.Unpriced}
	if d.By == nil {
		return d, fmt.Errorf("ledger is missing breakdowns")
	}
	return d, nil
}

type breakdown map[string]ledgerTotals

func (b breakdown) add(id string, v ledgerTotals) {
	t := b[id]
	t.add(v)
	b[id] = t
}
func (b breakdown) shares() []dashboardShare {
	out := make([]dashboardShare, 0, len(b))
	for id, t := range b {
		rate, ok := t.hitRate()
		out = append(out, dashboardShare{ID: id, ledgerTotals: t, CacheRate: rate, HasCache: ok})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Calls == out[j].Calls {
			return out[i].ID < out[j].ID
		}
		return out[i].Calls > out[j].Calls
	})
	return out
}
func totalsView(t ledgerTotals) dashboardTotals {
	rate, ok := t.hitRate()
	return dashboardTotals{t, rate, ok}
}

func (s *server) collectDashboard(ctx context.Context, now time.Time) (map[string]dashboardRange, error) {
	now = now.In(ledgerZone)
	ranges := make(map[string]dashboardRange, dashboardRanges)
	models, agents, providers := breakdown{}, breakdown{}, breakdown{}
	var total, codex ledgerTotals
	var daily []dashboardPoint
	for n := 1; n <= dashboardRanges; n++ {
		day := now.AddDate(0, 0, 1-n)
		date := day.Format(time.DateOnly)
		period := date + ".." + date
		discovery, err := s.ledger(ctx, period, "")
		if err != nil {
			return nil, err
		}
		var cutoff time.Time
		if len(discovery.Rows) > 0 {
			cutoff = discovery.Rows[0].Time
		}
		var indexed ledgerTotals
		var point ledgerTotals
		for _, m := range discovery.By["model"] {
			indexed.add(m.ledgerTotals)
			if !strings.HasPrefix(strings.ToLower(m.ID), "gpt-") {
				continue
			}
			// With an exact model filter, the upstream model facet still includes alternatives.
			// The response totals and the other two facets are filtered.
			d, err := s.ledger(ctx, period, m.ID)
			if err != nil {
				return nil, err
			}
			// The discovery response defines this day's snapshot. Reject a detail
			// query if any of its counters advanced after that response.
			if !d.align(cutoff, m.ledgerTotals) {
				return nil, fmt.Errorf("%s %s: model totals changed during collection", date, m.ID)
			}
			point.add(d.ledgerTotals)
			models.add(m.ID, d.ledgerTotals)
			for dimension, target := range map[string]breakdown{"agent": agents, "provider": providers} {
				var sum ledgerTotals
				for _, v := range d.By[dimension] {
					sum.add(v.ledgerTotals)
					id := v.ID
					if dimension == "provider" && isCodex(id) {
						codex.add(v.ledgerTotals)
					}
					if strings.Contains(strings.ToLower(id), "magpie") || id == "" || strings.EqualFold(id, "other") {
						id = "其他"
					}
					target.add(id, v.ledgerTotals)
				}
				if !sum.matches(d.ledgerTotals) {
					return nil, fmt.Errorf("%s %s: incomplete %s breakdown", date, m.ID, dimension)
				}
			}
		}
		if !indexed.matches(discovery.ledgerTotals) {
			return nil, fmt.Errorf("%s: incomplete model index", date)
		}
		total.add(point)
		daily = append([]dashboardPoint{{ledgerTotals: point, Date: date, Label: day.Format("1/2")}}, daily...)
		ranges[strconv.Itoa(n)] = dashboardRange{n, totalsView(total), totalsView(codex), daily, models.shares(), agents.shares(), providers.shares()}
	}
	return ranges, nil
}
