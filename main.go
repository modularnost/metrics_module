// A metrics history module for the modularnost panel: it polls the core's
// /internal/stats, keeps the numbers in SQLite and sends them as pages of
// blocks (a table, charts) that the panel draws.
//
// The core deliberately keeps no history (architecture.md, ADR 5) вЂ” that is
// this module's whole reason to exist. It has no docker.sock of its own; every
// number here came from GET /internal/stats with the stats:read permission.
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

var (
	core       = or(os.Getenv("PANEL_CORE_URL"), "http://panel:8080")
	moduleName = or(os.Getenv("PANEL_MODULE_NAME"), "metrics")
	dbPath     = or(os.Getenv("DB_PATH"), "/data/metrics.db")
	interval   = dur(os.Getenv("SAMPLE_INTERVAL"), 30*time.Second)
	retention  = dur(os.Getenv("RETENTION"), 7*24*time.Hour)

	// [module, token]. Learned from the core's own requests, the manifest fetch
	// included, so sampling starts within a discovery TTL of either side booting
	// and survives the core changing its secret.
	creds               atomic.Pointer[[2]string]
	checkingCredentials atomic.Bool
)

func or(v, def string) string {
	if v != "" {
		return v
	}
	return def
}

func dur(v string, def time.Duration) time.Duration {
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

// Contract 3 of the panel (docs/modules.md there): the menu entry, and a tab on
// every service's page, both pages of blocks the panel draws. Viewers may see
// the numbers: the panel's own Resources page shows them to a viewer too.
const manifest = `{
  "contract": 3,
  "name": "metrics",
  "version": "0.4.0",
  "contributions": [
    {"slot": "nav", "title": "Metrics", "path": "/", "role": "viewer"},
    {"slot": "service.tab", "title": "Metrics", "path": "/service", "role": "viewer"}
  ],
  "permissions": ["stats:read"]
}`

type stat struct {
	Node       string  `json:"node"`
	Service    string  `json:"service"`
	Stack      string  `json:"stack"`
	Slot       int     `json:"slot"`
	CPU        float64 `json:"cpu"`
	Mem        uint64  `json:"mem"`
	MemLimit   uint64  `json:"mem_limit"`
	NetRX      uint64  `json:"net_rx"`
	NetTX      uint64  `json:"net_tx"`
	BlockRead  uint64  `json:"block_read"`
	BlockWrite uint64  `json:"block_write"`
	Err        string  `json:"err"`
}

// ponytail: one row per service per tick, replicas summed at write time. Raw
// per-replica history would multiply the rows by the replica count to answer
// "which replica is hot" вЂ” which the panel's own Resources page already does.
// Add downsampling into hourly rows when the retention window outgrows a week.
const schema = `
CREATE TABLE IF NOT EXISTS samples (
  ts        INTEGER NOT NULL,
  service   TEXT    NOT NULL,
  stack     TEXT    NOT NULL DEFAULT '',
  cpu       REAL    NOT NULL,
  mem       INTEGER NOT NULL,
  mem_limit INTEGER NOT NULL,
  net_rx    INTEGER NOT NULL DEFAULT 0,
  net_tx    INTEGER NOT NULL DEFAULT 0,
  block_read  INTEGER NOT NULL DEFAULT 0,
  block_write INTEGER NOT NULL DEFAULT 0,
  replicas  INTEGER NOT NULL,
  PRIMARY KEY (service, ts)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS samples_ts ON samples(ts);`

func openDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	if err := migrateSamples(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func migrateSamples(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT name FROM pragma_table_info('samples')")
	if err != nil {
		return err
	}
	defer rows.Close()
	existing := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range []string{"net_rx", "net_tx", "block_read", "block_write"} {
		if existing[name] {
			continue
		}
		if _, err := tx.Exec("ALTER TABLE samples ADD COLUMN " + name + " INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	db, err := openDB(dbPath)
	if err != nil {
		return fmt.Errorf("cannot open %s: %w", dbPath, err)
	}
	defer db.Close()

	var history serviceHistory
	samplingCtx, cancel := context.WithCancel(ctx)
	samplingDone := make(chan struct{})
	go func() {
		defer close(samplingDone)
		sampler(samplingCtx, db, &history)
	}()
	defer func() {
		cancel()
		<-samplingDone
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/manifest", func(w http.ResponseWriter, r *http.Request) {
		remember(r)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, manifest)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	mux.HandleFunc("/service", func(w http.ResponseWriter, r *http.Request) {
		history.servicePage(w, db, r)
	})
	mux.HandleFunc("/{$}", func(w http.ResponseWriter, r *http.Request) {
		overviewPage(w, db, r)
	})

	addr := or(os.Getenv("ADDR"), ":8080")
	log.Printf("metrics-module on %s, core %s, db %s, every %s, keeping %s", addr, core, dbPath, interval, retention)
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       time.Minute,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.ListenAndServe() }()
	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return errors.Join(err, server.Close())
		}
		if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func remember(r *http.Request) {
	candidate := [2]string{r.Header.Get("X-Panel-Module"), r.Header.Get("X-Panel-Token")}
	current := creds.Load()
	if candidate[0] != moduleName || candidate[1] == "" ||
		(current != nil && *current == candidate) || !checkingCredentials.CompareAndSwap(false, true) {
		return
	}
	// Discovery must finish before the core can authorize our callback.
	go func() {
		defer checkingCredentials.Store(false)
		if verifiedCredentials(candidate) {
			creds.Store(&candidate)
		}
	}()
}

func verifiedCredentials(candidate [2]string) bool {
	req, err := http.NewRequest(http.MethodGet, core+"/internal/stats?service=__verify__", nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-Panel-Module", candidate[0])
	req.Header.Set("X-Panel-Token", candidate[1])
	client := &http.Client{
		// Discovery can be waiting for other modules to respond.
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func sampler(ctx context.Context, db *sql.DB, history *serviceHistory) {
	for ctx.Err() == nil {
		if err := sample(ctx, db, history); err != nil && ctx.Err() == nil {
			log.Print(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func sample(ctx context.Context, db *sql.DB, history *serviceHistory) error {
	stats, watched, err := fetchStats(ctx)
	if err != nil {
		return fmt.Errorf("sample skipped: %w", err)
	}
	if err := save(ctx, db, time.Now(), stats); err != nil {
		return fmt.Errorf("sample not stored: %w", err)
	}
	history.clear()
	for _, page := range notificationPages(watched) {
		if err := changed(ctx, page); err != nil && ctx.Err() == nil {
			log.Printf("telling the panel about %s: %v", page, err)
		}
	}
	return nil
}

const maxStatsResponse = 16 << 20

func notificationPages(hint string) []string {
	if hint == "none" {
		return nil
	}
	pages := []string{"/", "/service"}
	values, err := url.ParseQuery(hint)
	if err != nil || len(values["path"]) == 0 {
		return pages
	}
	return slices.DeleteFunc(pages, func(p string) bool { return !slices.Contains(values["path"], p) })
}

func fetchStats(ctx context.Context) ([]stat, string, error) {
	c := creds.Load()
	if c == nil {
		return nil, "", fmt.Errorf("no token yet: the core has not fetched /manifest")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, core+"/internal/stats?page_interest=1", nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("X-Panel-Module", c[0])
	req.Header.Set("X-Panel-Token", c[1])
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, "", fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStatsResponse+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > maxStatsResponse {
		return nil, "", fmt.Errorf("stats response exceeds %d bytes", maxStatsResponse)
	}
	var stats []stat
	if err := json.Unmarshal(body, &stats); err != nil {
		return nil, "", err
	}
	return stats, resp.Header.Get("X-Panel-Watched-Pages"), nil
}

// save folds the per-replica rows into one row per service and drops whatever
// fell out of the retention window.
func save(ctx context.Context, db *sql.DB, now time.Time, stats []stat) error {
	type agg struct {
		stack                 string
		cpu                   float64
		mem, limit            uint64
		netRX, netTX          uint64
		blockRead, blockWrite uint64
		count                 uint64
	}
	byService := map[string]*agg{}
	for _, s := range stats {
		if s.Err != "" || s.Service == "" {
			continue // an unreachable node is not idle; storing it as zero would lie
		}
		a := byService[s.Service]
		if a == nil {
			a = &agg{stack: s.Stack}
			byService[s.Service] = a
		}
		a.cpu += s.CPU
		a.mem += s.Mem
		a.netRX += s.NetRX
		a.netTX += s.NetTX
		a.blockRead += s.BlockRead
		a.blockWrite += s.BlockWrite
		// The limit is per replica вЂ” summing it would claim a service with two
		// unlimited replicas on one node may use that node's memory twice.
		// ponytail: max, so replicas on unequal nodes read as the largest one.
		if s.MemLimit > a.limit {
			a.limit = s.MemLimit
		}
		a.count++
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ins, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO samples
		(ts, service, stack, cpu, mem, mem_limit, net_rx, net_tx, block_read, block_write, replicas)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	ts := now.Unix()
	for name, a := range byService {
		if _, err := ins.ExecContext(ctx, ts, name, a.stack, a.cpu, a.mem, a.limit, a.netRX, a.netTX, a.blockRead, a.blockWrite, a.count); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM samples WHERE ts < ?`, now.Add(-retention).Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

type point struct {
	T int64
	V float64
}

type row struct {
	Service  string
	Stack    string
	CPU      float64
	Mem      uint64
	MemLimit uint64
	Replicas int
	Age      string
}

// latest returns the last stored sample of every service, hungriest first.
func latest(db *sql.DB, now time.Time) ([]row, error) {
	rs, err := db.Query(`
		SELECT s.service, s.stack, s.cpu, s.mem, s.mem_limit, s.replicas, s.ts
		FROM samples s
		JOIN (SELECT service, MAX(ts) ts FROM samples GROUP BY service) m
		  ON m.service = s.service AND m.ts = s.ts`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		var r row
		var ts int64
		if err := rs.Scan(&r.Service, &r.Stack, &r.CPU, &r.Mem, &r.MemLimit, &r.Replicas, &ts); err != nil {
			return nil, err
		}
		r.Age = since(now.Unix() - ts)
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CPU > out[j].CPU })
	return out, rs.Err()
}

func series(db *sql.DB, service string, from, to time.Time, buckets int) (cpu, mem []point, rates [4][]point, err error) {
	width := (to.Unix() - from.Unix()) / int64(buckets)
	if width < 1 {
		width = 1
	}
	rs, err := db.Query(`
		SELECT (ts/?)*? AS b, AVG(cpu), AVG(mem),
		       AVG(net_rx), AVG(net_tx), AVG(block_read), AVG(block_write)
		FROM samples WHERE service = ? AND ts >= ? AND ts <= ?
		GROUP BY b ORDER BY b`, width, width, service, from.Unix(), to.Unix())
	if err != nil {
		return nil, nil, rates, err
	}
	defer rs.Close()
	var previousTime int64
	var previous [4]float64
	for rs.Next() {
		var t int64
		var c, m float64
		var counters [4]float64
		if err := rs.Scan(&t, &c, &m, &counters[0], &counters[1], &counters[2], &counters[3]); err != nil {
			return nil, nil, [4][]point{}, err
		}
		cpu = append(cpu, point{t, c})
		mem = append(mem, point{t, m})
		if previousTime != 0 && t > previousTime {
			for i, current := range counters {
				// A restarted container resets its counter.
				rate := max(0, (current-previous[i])/float64(t-previousTime))
				rates[i] = append(rates[i], point{t, rate})
			}
		}
		previousTime, previous = t, counters
	}
	return cpu, mem, rates, rs.Err()
}

func since(sec int64) string {
	switch {
	case sec < 60:
		return fmt.Sprintf("%ds ago", sec)
	case sec < 3600:
		return fmt.Sprintf("%dm ago", sec/60)
	case sec < 86400:
		return fmt.Sprintf("%dh ago", sec/3600)
	default:
		return fmt.Sprintf("%dd ago", sec/86400)
	}
}

func human(b float64) string {
	const unit = 1024.0
	if b < unit {
		return fmt.Sprintf("%.0f B", b)
	}
	div, exp := unit, 0
	for n := b / unit; n >= unit && exp < 5; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", b/div, "KMGTPE"[exp])
}

func humanU(b uint64) string { return human(float64(b)) }

var ranges = []struct {
	Label string
	D     time.Duration
}{
	{"1h", time.Hour},
	{"6h", 6 * time.Hour},
	{"24h", 24 * time.Hour},
	{"7d", 7 * 24 * time.Hour},
}

func rangeOf(s string) (string, time.Duration) {
	for _, r := range ranges {
		if r.Label == s {
			return r.Label, r.D
		}
	}
	return "6h", 6 * time.Hour
}

// A page is a document of blocks the panel draws (docs/modules.md there); this
// module sends numbers and units, and the panel formats them.
type block map[string]any

type document struct {
	UI     int     `json:"ui"`
	Blocks []block `json:"blocks"`
}

func write(w http.ResponseWriter, d document) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(d)
}

// changed tells the panel that a page of ours is different now.
func changed(ctx context.Context, page string) error {
	c := creds.Load()
	if c == nil {
		return fmt.Errorf("no token yet")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, core+"/internal/ui/changed", bytes.NewBufferString(fmt.Sprintf(`{"path":%q}`, page)))
	if err != nil {
		return err
	}
	req.Header.Set("X-Panel-Module", c[0])
	req.Header.Set("X-Panel-Token", c[1])
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("%s", resp.Status)
	}
	return nil
}

func overviewDoc(rows []row, warn string) document {
	var cpu float64
	var mem uint64
	table := make([]block, 0, len(rows))
	for _, r := range rows {
		cpu += r.CPU
		mem += r.Mem
		memory := humanU(r.Mem)
		if r.MemLimit > 0 {
			memory += " / "
			if r.Replicas > 1 {
				memory += fmt.Sprintf("%d × ", r.Replicas)
			}
			memory += humanU(r.MemLimit)
		}
		table = append(table, block{
			"service":  block{"text": r.Service, "href": block{"path": "/service?name=" + url.QueryEscape(r.Service)}},
			"stack":    r.Stack,
			"replicas": r.Replicas,
			"cpu":      r.CPU,
			"memory":   memory,
			"sampled":  r.Age,
		})
	}
	blocks := []block{}
	if warn != "" {
		blocks = append(blocks, block{"type": "banner", "tone": "warning", "text": warn})
	}
	return document{UI: 1, Blocks: append(blocks,
		block{"type": "stat", "label": "Services", "value": len(rows)},
		block{"type": "stat", "label": "CPU", "value": cpu, "unit": "percent"},
		block{"type": "stat", "label": "Memory", "value": mem, "unit": "bytes"},
		block{"type": "table", "empty": "Nothing sampled yet.", "rows": table, "columns": []block{
			{"key": "service", "title": "Service"},
			{"key": "stack", "title": "Stack"},
			{"key": "replicas", "title": "Replicas", "type": "number"},
			{"key": "cpu", "title": "CPU", "type": "percent"},
			{"key": "memory", "title": "Memory", "align": "right"},
			{"key": "sampled", "title": "Sampled"},
		}},
	)}
}

func overviewPage(w http.ResponseWriter, db *sql.DB, _ *http.Request) {
	rows, err := latest(db, time.Now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	warn := ""
	if creds.Load() == nil {
		warn = "No token yet: waiting for the core to fetch /manifest."
	}
	write(w, overviewDoc(rows, warn))
}

// serviceOf is the service a request asks about, and whether the page is a tab
// on that service: the panel passes ?service= to a tab, our own links use ?name=.
func serviceOf(r *http.Request) (name string, tab bool) {
	if name = r.URL.Query().Get("service"); name != "" {
		return name, true
	}
	return r.URL.Query().Get("name"), false
}

func points(in []point) [][2]float64 {
	out := make([][2]float64, len(in))
	for i, p := range in {
		out[i] = [2]float64{float64(p.T), p.V}
	}
	return out
}

// serviceDoc is one service's history: a range to pick, and a chart per number.
// They share one time axis, so a hover compares every metric at once. A tab
// does not repeat the service's name or link out of it, the panel already does.
func serviceDoc(db *sql.DB, name string, tab bool, rangeLabel string, now time.Time) (document, error) {
	label, d := rangeOf(rangeLabel)
	from := now.Add(-d)
	const buckets = 180

	cpu, mem, rates, err := series(db, name, from, now, buckets)
	if err != nil {
		return document{}, err
	}
	chart := func(title, unit string, pts []point) block {
		return block{"type": "chart", "title": title, "unit": unit, "sync": "time", "from": from.Unix(), "to": now.Unix(),
			"empty": "No samples in this range.", "series": []block{{"name": title, "points": points(pts)}}}
	}
	charts := []block{chart("CPU, % of one core", "percent", cpu), chart("Memory", "bytes", mem)}
	for i, title := range [...]string{"Network receive", "Network transmit", "Block read", "Block write"} {
		charts = append(charts, chart(title, "bytes/s", rates[i]))
	}

	options := make([]block, len(ranges))
	for i, r := range ranges {
		options[i] = block{"value": r.Label, "label": r.Label}
	}
	blocks := []block{}
	if !tab {
		blocks = append(blocks, block{"type": "link", "text": "All services", "href": block{"path": "/"}}, block{"type": "heading", "level": 1, "text": name})
	}
	blocks = append(blocks, block{"type": "choice", "param": "range", "value": label, "options": options})
	return document{UI: 1, Blocks: append(blocks, charts...)}, nil
}

func (h *serviceHistory) servicePage(w http.ResponseWriter, db *sql.DB, r *http.Request) {
	name, tab := serviceOf(r)
	if name == "" {
		write(w, document{UI: 1, Blocks: []block{{"type": "banner", "tone": "warning", "text": "Open a service from the list to see its history."}}})
		return
	}
	label, _ := rangeOf(r.URL.Query().Get("range"))
	body, err := h.get(r.Context(), db, historyKey{service: name, rangeLabel: label, tab: tab}, time.Now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}
