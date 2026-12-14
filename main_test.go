package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"

	"testing"
	"time"
)

func TestToPublicMapsMagpieCodexAndHidesSourceIdentity(t *testing.T) {
	now := time.Date(2026, 11, 19, 15, 0, 0, 0, time.FixedZone("CST", 8*60*60))
	s := &server{cfg: config{HashSalt: "test-salt"}}
	identity := "origin/codex\x00alice@example.com\x00Codex"
	account := magpieAccount{
		Provider: "origin/codex",
		Kind:     "subscription",
		Plan:     "pro",
		User:     "alice@example.com",
		Balance:  "53160.77 credits",
		ReadAt:   "2026-11-19T16:22:14+09:00",
		Resets:   &magpieResets{Count: 2},
		Windows: []magpieWindow{
			{Name: "7 days", Used: 69, Remaining: 31, ResetsAt: "2026-11-20T09:21:24+09:00"},
			{Name: "Image generation", Used: 0, Remaining: 100, Lane: "images"},
		},
	}

	public := toPublic(account, s.alias(identity), now)
	if !isCodex(account.Provider) {
		t.Fatalf("origin/codex was not recognized as Codex")
	}
	if public.Plan != "Pro" || public.ResetCredits != 2 || public.Balance != "53160.77 credits" {
		t.Fatalf("unexpected account mapping: %+v", public)
	}
	if len(public.Windows) != 1 || public.Windows[0].UsedPercent != 69 || public.Windows[0].Remaining != 31 {
		t.Fatalf("unexpected quota windows: %+v", public.Windows)
	}
	if public.Windows[0].ResetAfter <= 0 {
		t.Fatalf("expected a positive reset delay: %+v", public.Windows[0])
	}
	for _, value := range []string{account.User, identity} {
		if strings.Contains(public.Alias, value) {
			t.Fatalf("public alias leaked source identity %q", value)
		}
	}
}

func TestToPublicUsageMapsSevenDaySummary(t *testing.T) {
	credits := 9.82
	usage := toPublicUsage(magpieUsageResponse{
		Period:    "7d",
		Since:     "2026-11-13T00:00:00+08:00",
		Calls:     10625,
		Errors:    123,
		Input:     210942046,
		Output:    9557155,
		CacheRead: 123456,
		Cost:      443.99439804619135,
		Credits:   &credits,
	})

	if usage.Period != "7d" || usage.Calls != 10625 || usage.Errors != 123 || usage.InputDisplay != "2.11 亿" {
		t.Fatalf("unexpected usage mapping: %+v", usage)
	}
	if !usage.HasCredits || usage.Credits != 9.82 || usage.CostDisplay != "443.99" {
		t.Fatalf("unexpected billing mapping: %+v", usage)
	}
}

func TestPageTemplateRendersAccountResetCredits(t *testing.T) {
	payload := publicPayload{
		UpdatedDisplay: "9月22日 08:30",
		Accounts: []publicAccount{
			{
				Alias:        "acct-test",
				Provider:     "codex",
				ResetCredits: 3,
				Windows: []publicWindow{
					{WindowDisplay: "每周", UsedPercent: 24, Remaining: 76},
				},
			},
		},
	}

	var rendered bytes.Buffer
	if err := pageTemplate.Execute(&rendered, payload); err != nil {
		t.Fatalf("render page template: %v", err)
	}

	html := rendered.String()
	if !strings.Contains(html, "<dt>重置次数</dt><dd>3</dd>") {
		t.Fatalf("reset credits missing from rendered page: %s", html)
	}
}

// The same day's GPT models must contribute to one bar, and exact model queries
// must not count entries from the upstream's unfiltered model facet.
func TestCollectDashboardReadsSevenRanges(t *testing.T) {
	now := time.Date(2026, 12, 31, 17, 0, 0, 0, time.UTC)
	day := "2027-01-01"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v1/magpie/usage/requests" || q.Get("tz") != "Asia/Tokyo" || (q.Get("model") == "" && q.Get("limit") != "1" || q.Get("model") != "" && q.Get("limit") != "64") || q.Has("q") {
			http.Error(w, "bad filter", 400)
			return
		}
		calls.Add(1)
		a := ledgerTotals{Calls: 3, Errors: 1, Input: 10, Output: 2, CacheRead: 90, Cost: 1.5, Unpriced: 1}
		b := ledgerTotals{Calls: 1, Input: 10, CacheRead: 10, Cost: .4}
		other := ledgerTotals{Calls: 7}
		model := q.Get("model")
		d := ledgerResponse{By: map[string][]dashboardShare{}}
		if q.Get("period") == day+".."+day {
			switch model {
			case "":
				d.By["model"] = []dashboardShare{{ID: "gpt-a", ledgerTotals: a}, {ID: "gpt-b", ledgerTotals: b}, {ID: "jev", ledgerTotals: other}}
				d.add(a)
				d.add(b)
				d.add(other)
			case "gpt-a", "gpt-b":
				provider := "openai"
				v := b
				if model == "gpt-a" {
					provider = "origin/codex"
					v = a
				}
				d.ledgerTotals = v
				d.By["agent"] = []dashboardShare{{ID: "magpie", ledgerTotals: v}}
				d.By["provider"] = []dashboardShare{{ID: provider, ledgerTotals: v}}
				d.By["model"] = []dashboardShare{{ID: "jev", ledgerTotals: other}}
			default:
				t.Errorf("unexpected model %s", model)
			}
		}
		_ = json.NewEncoder(w).Encode(d)
	}))
	defer upstream.Close()
	s := server{cfg: config{MagpieURL: upstream.URL}, client: upstream.Client()}
	ranges, err := s.collectDashboard(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 9 || len(ranges) != 7 {
		t.Fatal(calls.Load(), len(ranges))
	}
	for n := 1; n <= 7; n++ {
		r := ranges[strconv.Itoa(n)]
		if r.Days != n || len(r.Daily) != n || r.Daily[n-1].Date != day || r.Daily[n-1].Calls != 4 || r.Totals.Calls != 4 || r.Totals.Errors != 1 || r.Codex.Input != 10 || r.Codex.CacheHitRate != 90 || r.Totals.Unpriced != 1 || len(r.Models) != 2 || r.Agents[0].ID != "其他" {
			t.Fatalf("bad range %d: %+v", n, r)
		}
	}
}
func TestRefreshFailurePreservesSnapshot(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "offline", 503) }))
	defer up.Close()
	s := server{cfg: config{MagpieURL: up.URL, ReadOnlyToken: "test", RefreshEvery: 30 * time.Minute}, client: up.Client(), cached: &publicPayload{Dashboard: &dashboardPayload{GeneratedAt: "previous"}}}
	if s.refresh(context.Background()) {
		t.Fatal("failed refresh accepted")
	}
	snap, err := s.snapshot()
	if err != nil || !snap.Stale || !snap.Dashboard.Stale || snap.Dashboard.GeneratedAt != "previous" || s.cached.Dashboard.Stale {
		t.Fatal("failed to preserve last snapshot", err)
	}
	for _, h := range []http.HandlerFunc{s.handlePage, s.handleDashboardAPI, s.handleAPI} {
		for _, token := range []string{"wrong", "test"} {
			w := httptest.NewRecorder()
			h(w, httptest.NewRequest("GET", "/?token="+token, nil))
			if token == "wrong" && w.Code != 401 || token == "test" && (w.Code != 200 || w.Header().Get("Cache-Control") != "no-store") {
				t.Fatal(w.Code)
			}
		}
	}
	s.cached = nil
	if _, err := s.snapshot(); err == nil {
		t.Fatal("cold failure returned success")
	}
}

func TestScheduledCollectionAndLegacyEndpoint(t *testing.T) {
	var rounds atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/magpie/quotas":
			rounds.Add(1)
			_ = json.NewEncoder(w).Encode(magpieQuotasResponse{Data: []magpieAccount{{Provider: "codex", Kind: "subscription", ReadAt: time.Now().Format(time.RFC3339)}, {Provider: "other", Kind: "api"}}})
		case "/v1/magpie/usage":
			_ = json.NewEncoder(w).Encode(magpieUsageResponse{Period: "7d", Calls: int64(rounds.Load())})
		case "/v1/magpie/usage/requests":
			_ = json.NewEncoder(w).Encode(ledgerResponse{By: map[string][]dashboardShare{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	s := server{cfg: config{MagpieURL: up.URL, ReadOnlyToken: "test", RefreshEvery: 10 * time.Millisecond}, client: up.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); s.runRefresher(ctx) }()
	defer func() { cancel(); <-done }()
	w := httptest.NewRecorder()
	s.handleTokenPathAPI(w, httptest.NewRequest("GET", "/api/codex/wrong.json", nil))
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	for ctx.Err() == nil {
		w = httptest.NewRecorder()
		s.handleTokenPathAPI(w, httptest.NewRequest("GET", "/api/codex/test.json", nil))
		if w.Code == 200 {
			var p publicPayload
			if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
				t.Fatal(err)
			}
			if p.Usage.Calls >= 2 && !p.Stale && len(p.Accounts) == 1 && len(p.Dashboard.Ranges) == 7 && !p.Dashboard.Ranges["7"].Totals.HasCache {
				return
			}
		} else if w.Code != 503 || w.Header().Get("Retry-After") != "60" {
			t.Fatal(w.Code)
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("second snapshot never published")
}
func TestCollectorRejectsIncompleteLedger(t *testing.T) {
	for _, bad := range []string{"model", "provider", "agent", "cost", "absent", "drift", "missing", "decode", "status"} {
		t.Run(bad, func(t *testing.T) {
			v := ledgerTotals{Calls: 1, Cost: 1}
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				d := ledgerResponse{ledgerTotals: v, By: map[string][]dashboardShare{"model": {{ID: "gpt-a", ledgerTotals: v}}, "provider": {{ID: "codex", ledgerTotals: v}}, "agent": {{ID: "codex", ledgerTotals: v}}}}
				switch bad {
				case "model", "provider", "agent":
					delete(d.By, bad)
				case "cost":
					d.Cost = 2
				case "drift":
					if r.URL.Query().Has("model") {
						d.Calls++
					}
				case "missing":
					d.By = nil
				case "absent":
					_, _ = w.Write([]byte(`{"by":{}}`))
					return
				case "decode":
					_, _ = w.Write([]byte("{"))
					return
				case "status":
					http.Error(w, "offline", 503)
					return
				}
				_ = json.NewEncoder(w).Encode(d)
			}))
			defer up.Close()
			s := server{cfg: config{MagpieURL: up.URL}, client: up.Client()}
			if _, err := s.collectDashboard(context.Background(), time.Now()); err == nil {
				t.Fatal("incomplete ledger accepted")
			}
		})
	}
}
func TestLoadConfig(t *testing.T) {
	for _, k := range []string{"MAGPIE_KEY", "READONLY_TOKEN", "HASH_SALT"} {
		t.Setenv(k, "configured")
	}
	t.Setenv("REFRESH_INTERVAL", "30m")
	c, err := loadConfig()
	if err != nil || c.RefreshEvery != 30*time.Minute {
		t.Fatal(c, err)
	}
	for _, k := range []string{"MAGPIE_KEY", "READONLY_TOKEN", "HASH_SALT", "REFRESH_INTERVAL"} {
		t.Run(k, func(t *testing.T) {
			if k == "REFRESH_INTERVAL" {
				t.Setenv(k, "1m")
			} else {
				t.Setenv(k, "")
			}
			if _, err := loadConfig(); err == nil {
				t.Fatal("invalid settings accepted")
			}
		})
	}
}
func TestResetAcrossYearBoundary(t *testing.T) {
	if label := humanizeResetAt("2027-01-01T01:00:00+08:00"); label != "2027-01-01 01:00" {
		t.Fatal(label)
	}
}

func TestAlignBusyLedgerToDiscovery(t *testing.T) {
	cut := time.Now()
	want := ledgerTotals{Calls: 2, Input: 5}
	newest := ledgerRow{Time: cut.Add(time.Second), Provider: "codex", Agent: "cli", Input: 10, Priced: true, Cost: 1, Status: 503}
	current := ledgerTotals{Calls: 3, Errors: 1, Input: 15, Cost: 1}
	d := ledgerResponse{ledgerTotals: current, Rows: []ledgerRow{newest, {Time: cut}}, By: map[string][]dashboardShare{"agent": {{ID: "cli", ledgerTotals: current}}, "provider": {{ID: "codex", ledgerTotals: current}}}}
	if !d.align(cut, want) || d.By["agent"][0].ledgerTotals != want || d.By["provider"][0].ledgerTotals != want {
		t.Fatal(d)
	}
}
