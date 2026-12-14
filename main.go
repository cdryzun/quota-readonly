// Command quota-readonly exposes a desensitized, read-only view of Magpie
// quota snapshots for a small group of trusted viewers.
//
// Design constraints:
//   - This service holds its own Magpie read-only gateway key server-side, so
//     viewers never receive Magpie credentials or model access.
//   - Only quota windows are exported. Emails, gateway key IDs, account IDs,
//     warnings, error events and management settings are never returned.
//   - Account identifiers are re-emitted as stable salted hashes.
package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultListen    = "127.0.0.1:18090"
	defaultMagpieURL = "http://127.0.0.1:3425"

	upstreamTimeout      = 15 * time.Second
	refreshIntervalFloor = 5 * time.Minute
)

type config struct {
	Listen        string
	MagpieURL     string
	MagpieKey     string
	ReadOnlyToken string
	HashSalt      string
	RefreshEvery  time.Duration
}

func loadConfig() (config, error) {
	refreshEvery, errRefresh := time.ParseDuration(envOr("REFRESH_INTERVAL", "5m"))
	if errRefresh != nil || refreshEvery < refreshIntervalFloor {
		return config{}, errors.New("REFRESH_INTERVAL must be a valid duration of at least 5m")
	}
	cfg := config{
		Listen:        envOr("LISTEN", defaultListen),
		MagpieURL:     strings.TrimRight(envOr("MAGPIE_URL", defaultMagpieURL), "/"),
		MagpieKey:     strings.TrimSpace(os.Getenv("MAGPIE_KEY")),
		ReadOnlyToken: strings.TrimSpace(os.Getenv("READONLY_TOKEN")),
		HashSalt:      strings.TrimSpace(os.Getenv("HASH_SALT")),
		RefreshEvery:  refreshEvery,
	}
	if cfg.MagpieKey == "" {
		return config{}, errors.New("MAGPIE_KEY is required")
	}
	if cfg.ReadOnlyToken == "" {
		return config{}, errors.New("READONLY_TOKEN is required")
	}
	if cfg.HashSalt == "" {
		return config{}, errors.New("HASH_SALT is required")
	}
	return cfg, nil
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

// ---------- upstream (Magpie) models ----------

type magpieQuotasResponse struct {
	Data []magpieAccount `json:"data"`
}

type magpieUsageResponse struct {
	Period    string   `json:"period"`
	Since     string   `json:"since"`
	Calls     int64    `json:"calls"`
	Errors    int64    `json:"errors"`
	Input     int64    `json:"input"`
	Output    int64    `json:"output"`
	CacheRead int64    `json:"cache_read"`
	Cost      float64  `json:"cost"`
	Credits   *float64 `json:"credits"`
}

type magpieAccount struct {
	Provider string         `json:"provider"`
	Name     string         `json:"name"`
	Kind     string         `json:"kind"`
	Plan     string         `json:"plan"`
	User     string         `json:"user"`
	Balance  string         `json:"balance"`
	ReadAt   string         `json:"readAt"`
	Windows  []magpieWindow `json:"windows"`
	Resets   *magpieResets  `json:"resets"`
}

type magpieWindow struct {
	Name      string  `json:"name"`
	Used      float64 `json:"used"`
	Remaining float64 `json:"remaining"`
	ResetsAt  string  `json:"resetsAt"`
	Lane      string  `json:"lane"`
}

type magpieResets struct {
	Count int    `json:"count"`
	Until string `json:"until"`
}

// ---------- public models ----------

type publicAccount struct {
	Alias        string         `json:"alias"`
	Provider     string         `json:"provider"`
	Plan         string         `json:"plan,omitempty"`
	Balance      string         `json:"balance,omitempty"`
	Available    bool           `json:"available"`
	Windows      []publicWindow `json:"windows"`
	RefreshedAt  string         `json:"refreshed_at,omitempty"`
	ResetCredits int            `json:"reset_credits"`
}

type publicWindow struct {
	Label             string  `json:"label"`
	UsedPercent       float64 `json:"used_percent"`
	Remaining         float64 `json:"remaining_percent"`
	WindowHours       float64 `json:"window_hours,omitempty"`
	ResetAt           string  `json:"reset_at,omitempty"`
	ResetAfter        int64   `json:"reset_after_seconds,omitempty"`
	Limit             bool    `json:"limit_reached"`
	Tokens            int64   `json:"window_usage_tokens,omitempty"`
	WindowDisplay     string  `json:"-"`
	ResetDisplay      string  `json:"-"`
	ResetAfterDisplay string  `json:"-"`
	TokensDisplay     string  `json:"-"`
}

type publicPayload struct {
	GeneratedAt    string            `json:"generated_at"`
	Stale          bool              `json:"stale"`
	Accounts       []publicAccount   `json:"accounts"`
	UpdatedDisplay string            `json:"-"`
	Usage          *publicUsage      `json:"usage,omitempty"`
	Dashboard      *dashboardPayload `json:"dashboard,omitempty"`
}

type publicUsage struct {
	Period        string  `json:"period"`
	Since         string  `json:"since"`
	Calls         int64   `json:"calls"`
	Errors        int64   `json:"errors"`
	Input         int64   `json:"input"`
	Output        int64   `json:"output"`
	CacheRead     int64   `json:"cache_read"`
	Cost          float64 `json:"cost"`
	Credits       float64 `json:"credits,omitempty"`
	HasCredits    bool    `json:"-"`
	CostDisplay   string  `json:"-"`
	InputDisplay  string  `json:"-"`
	OutputDisplay string  `json:"-"`
	CacheDisplay  string  `json:"-"`
}

// ---------- server ----------

type server struct {
	cfg    config
	client *http.Client

	mu     sync.RWMutex
	cached *publicPayload
	stale  bool
}

func (s *server) magpieQuotas(ctx context.Context) (*magpieQuotasResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.MagpieURL+"/v1/magpie/quotas", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.MagpieKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("magpie quotas returned %d", resp.StatusCode)
	}

	var payload magpieQuotasResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

func (s *server) magpieUsage(ctx context.Context) (*magpieUsageResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.MagpieURL+"/v1/magpie/usage?period=7d", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.MagpieKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("magpie usage returned %d", resp.StatusCode)
	}

	var payload magpieUsageResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

func (s *server) alias(authIndex string) string {
	mac := hmac.New(sha256.New, []byte(s.cfg.HashSalt))
	mac.Write([]byte(authIndex))
	return "acct-" + hex.EncodeToString(mac.Sum(nil))[:8]
}

func shanghaiLocation() *time.Location {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*60*60)
	}
	return location
}

func formatShanghai(value time.Time) string {
	return value.In(shanghaiLocation()).Format("1月2日 15:04")
}

func humanizeResetAt(raw string) string {
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	if err != nil {
		return "待刷新"
	}
	reset := parsed.In(shanghaiLocation())
	return reset.Format("2006-01-02 15:04")
}

func humanizeDuration(seconds int64) string {
	if seconds <= 0 {
		return "即将重置"
	}
	days := seconds / 86400
	hours := (seconds % 86400) / 3600
	minutes := (seconds % 3600) / 60
	switch {
	case days > 0:
		return fmt.Sprintf("%d 天 %d 小时后", days, hours)
	case hours > 0:
		return fmt.Sprintf("%d 小时 %d 分钟后", hours, minutes)
	default:
		return fmt.Sprintf("%d 分钟后", minutes)
	}
}

func humanizeTokens(value int64) string {
	switch {
	case value >= 100_000_000:
		return fmt.Sprintf("%.2f 亿", float64(value)/100_000_000)
	case value >= 10_000:
		return fmt.Sprintf("%.1f 万", float64(value)/10_000)
	default:
		return strconv.FormatInt(value, 10)
	}
}

func isCodex(provider string) bool {
	provider = strings.TrimSpace(provider)
	if index := strings.LastIndex(provider, "/"); index >= 0 {
		provider = provider[index+1:]
	}
	return strings.EqualFold(provider, "codex")
}

func humanizePlan(plan string) string {
	plan = strings.TrimSpace(plan)
	switch strings.ToLower(plan) {
	case "pro-20x":
		return "Pro 20x"
	case "pro":
		return "Pro"
	case "plus":
		return "Plus"
	default:
		return plan
	}
}

func toPublic(account magpieAccount, alias string, now time.Time) publicAccount {
	public := publicAccount{
		Alias:       alias,
		Provider:    strings.TrimSpace(account.Provider),
		Available:   account.ReadAt != "",
		RefreshedAt: account.ReadAt,
		Balance:     strings.TrimSpace(account.Balance),
	}
	if plan := strings.TrimSpace(account.Plan); plan != "" {
		public.Plan = humanizePlan(plan)
	}
	if account.Resets != nil {
		public.ResetCredits = account.Resets.Count
	}
	for _, window := range account.Windows {
		// The image-generation lane has no usage reset and is not useful in a coding quota panel.
		if strings.TrimSpace(window.Lane) != "" {
			continue
		}
		used := window.Used
		remaining := window.Remaining
		if remaining < 0 {
			remaining = 0
		}
		item := publicWindow{
			Label:       strings.TrimSpace(window.Name),
			UsedPercent: used,
			Remaining:   remaining,
			ResetAt:     window.ResetsAt,
			Limit:       remaining <= 0,
		}
		item.WindowDisplay = item.Label
		switch strings.ToLower(item.Label) {
		case "7 days":
			item.WindowDisplay = "周额度"
		case "5 hours":
			item.WindowDisplay = "5 小时额度"
		}
		item.ResetDisplay = humanizeResetAt(window.ResetsAt)
		if reset, err := time.Parse(time.RFC3339, strings.TrimSpace(window.ResetsAt)); err == nil {
			item.ResetAfter = max(0, int64(reset.Sub(now).Seconds()))
		}
		item.ResetAfterDisplay = humanizeDuration(item.ResetAfter)
		public.Windows = append(public.Windows, item)
	}
	return public
}

func toPublicUsage(input magpieUsageResponse) *publicUsage {
	usage := &publicUsage{
		Period:    input.Period,
		Since:     input.Since,
		Calls:     input.Calls,
		Errors:    input.Errors,
		Input:     input.Input,
		Output:    input.Output,
		CacheRead: input.CacheRead,
		Cost:      input.Cost,
	}
	if input.Credits != nil {
		usage.Credits = *input.Credits
		usage.HasCredits = true
	}
	usage.InputDisplay = humanizeTokens(input.Input)
	usage.OutputDisplay = humanizeTokens(input.Output)
	usage.CacheDisplay = humanizeTokens(input.CacheRead)
	usage.CostDisplay = fmt.Sprintf("%.2f", input.Cost)
	return usage
}

func (s *server) collect(ctx context.Context) (*publicPayload, error) {
	now := time.Now()
	payload, err := s.magpieQuotas(ctx)
	if err != nil {
		return nil, err
	}
	usage, err := s.magpieUsage(ctx)
	if err != nil {
		return nil, err
	}
	dashboard, err := s.collectDashboard(ctx, now)
	if err != nil {
		return nil, err
	}

	accounts := make([]publicAccount, 0)
	for _, account := range payload.Data {
		if !isCodex(account.Provider) || !strings.EqualFold(strings.TrimSpace(account.Kind), "subscription") {
			continue
		}
		identity := strings.TrimSpace(account.Provider) + "\x00" + strings.TrimSpace(account.User) + "\x00" + strings.TrimSpace(account.Name)
		accounts = append(accounts, toPublic(account, s.alias(identity), now))
	}

	return &publicPayload{
		GeneratedAt:    now.Format(time.RFC3339),
		Accounts:       accounts,
		UpdatedDisplay: formatShanghai(now),
		Usage:          toPublicUsage(*usage),
		Dashboard: &dashboardPayload{
			GeneratedAt:    now.Format(time.RFC3339),
			Updated:        formatShanghai(now),
			Ranges:         dashboard,
			RefreshSeconds: int(s.cfg.RefreshEvery.Seconds()),
		},
	}, nil
}

func (s *server) snapshot() (*publicPayload, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cached == nil {
		return nil, errors.New("no successful collection")
	}
	snapshot := *s.cached
	dashboard := *snapshot.Dashboard
	snapshot.Stale = s.stale
	dashboard.Stale = s.stale
	snapshot.Dashboard = &dashboard
	return &snapshot, nil
}
func (s *server) refresh(ctx context.Context) bool {
	payload, err := s.collect(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stale = err != nil
	if err != nil {
		log.Printf("quota refresh failed: %v", err)
		return false
	}
	payload.Dashboard.NextRefreshAt = time.Now().Add(s.cfg.RefreshEvery).Format(time.RFC3339Nano)
	s.cached = payload
	return true
}
func (s *server) runRefresher(ctx context.Context) {
	for {
		ok := s.refresh(ctx)
		delay := s.cfg.RefreshEvery
		if !ok {
			delay = time.Minute
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *server) authorized(r *http.Request) bool {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return s.validToken(strings.TrimSpace(auth[7:]))
	}
	return s.validToken(r.URL.Query().Get("token"))
}

func (s *server) validToken(token string) bool {
	token = strings.TrimSpace(token)
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.ReadOnlyToken)) == 1
}

func unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "quota unavailable", http.StatusServiceUnavailable)
}

func (s *server) handleAPI(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.writeAPI(w, r)
}

func (s *server) handleDashboardAPI(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	payload, err := s.snapshot()
	if err != nil || payload.Dashboard == nil {
		unavailable(w)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(payload.Dashboard)
}

func (s *server) handleTokenPathAPI(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/api/codex/")
	token = strings.TrimSuffix(token, ".json")
	if !s.validToken(token) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.writeAPI(w, r)
}

func (s *server) writeAPI(w http.ResponseWriter, r *http.Request) {
	payload, err := s.snapshot()
	if err != nil {
		unavailable(w)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(payload)
}

//go:embed dashboard.html
var pageHTML string
var pageTemplate = template.Must(template.New("page").Parse(pageHTML))

func (s *server) handlePage(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	payload, err := s.snapshot()
	if err != nil {
		w.Header().Set("Refresh", "5")
		unavailable(w)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = pageTemplate.Execute(w, payload)
}

func main() {
	healthOnly := flag.Bool("health", false, "check configuration and exit")
	flag.Parse()

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	if *healthOnly {
		fmt.Println("configuration ok")
		return
	}

	srv := &server{
		cfg:    cfg,
		client: &http.Client{Timeout: upstreamTimeout},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/codex/", srv.handleTokenPathAPI)
	mux.HandleFunc("/api/codex/dashboard", srv.handleDashboardAPI)
	mux.HandleFunc("/", srv.handlePage)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.runRefresher(ctx)

	httpServer := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("quota-readonly listening on %s", cfg.Listen)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("http server failed: %v", err)
	}
}
