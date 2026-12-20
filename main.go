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
	"crypto/subtle"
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

	// [module, token], verified on discovery and renewed after secret rotation.
	creds               atomic.Pointer[[2]string]
	checkingCredentials atomic.Pointer[credentialCheck]
)

type credentialCheck struct {
	candidate [2]string
	done      chan struct{}
}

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

// Contract 4 of the panel (docs/modules.md there): the menu entry, and a tab on
// every service's page, both pages of blocks the panel draws. Viewers may see
// the numbers: the panel's own Resources page shows them to a viewer too.
const manifest = `{
  "contract": 4,
  "name": "metrics",
  "version": "0.4.1",
  "contributions": [
    {"slot": "nav", "title": "Metrics", "path": "/", "role": "viewer"},
    {"slot": "service.tab", "title": "Metrics", "path": "/service", "role": "viewer"}
  ],
  "permissions": {"required": ["stats:read"]}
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
	db.SetMaxOpenConns(4)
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

	addr := or(os.Getenv("ADDR"), ":8080")
	log.Printf("metrics-module on %s, db %s, every %s, keeping %s", addr, dbPath, interval, retention)
	server := &http.Server{
		Addr:              addr,
		Handler:           handler(db, &history),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    32 << 10,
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

func handler(db *sql.DB, history *serviceHistory) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /manifest", func(w http.ResponseWriter, r *http.Request) {
		remember(r)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, manifest)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	page := func(show func(http.ResponseWriter, *sql.DB, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if !authorized(r) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			show(w, db, r)
		}
	}
	mux.HandleFunc("GET /service", page(history.servicePage))
	mux.HandleFunc("GET /{$}", page(overviewPage))
	return mux
}

func matches(r *http.Request, pair [2]string) bool {
	return r.Header.Get("X-Panel-Module") == pair[0] &&
		subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Panel-Token")), []byte(pair[1])) == 1
}

func authorized(r *http.Request) bool {
	// A page may arrive immediately after discovery, before verification finishes.
	if check := checkingCredentials.Load(); check != nil && matches(r, check.candidate) {
		select {
		case <-check.done:
		case <-r.Context().Done():
			return false
		}
	}
	current := creds.Load()
	return current != nil && matches(r, *current)
}

func remember(r *http.Request) {
	candidate := [2]string{r.Header.Get("X-Panel-Module"), r.Header.Get("X-Panel-Token")}
	current := creds.Load()
	if candidate[0] != moduleName || candidate[1] == "" ||
		(current != nil && matches(r, *current)) {
		return
	}
	check := &credentialCheck{candidate: candidate, done: make(chan struct{})}
	if !checkingCredentials.CompareAndSwap(nil, check) {
		return
	}
	// Discovery must finish before the core can authorize our callback.
	go func() {
		defer close(check.done)
		defer checkingCredentials.Store(nil)
		if verifiedCredentials(candidate) {
			creds.Store(&candidate)
		}
	}()
}

func coreRequest(req *http.Request, pair [2]string, timeout time.Duration) (*http.Response, error) {
	req.Header.Set("X-Panel-Module", pair[0])
	req.Header.Set("X-Panel-Token", pair[1])
	client := &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return client.Do(req)
}

func verifiedCredentials(candidate [2]string) bool {
	req, err := http.NewRequest(http.MethodGet, core+"/internal/self", nil)
	if err != nil {
		return false
	}
	// Discovery can be waiting for other modules to respond.
	resp, err := coreRequest(req, candidate, 15*time.Second)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var self struct {
		ID       string
		Contract int
	}
	return resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&self) == nil && self.ID == candidate[0] && self.Contract == 4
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
	if err != nil || len(values) != 1 || len(values["path"]) == 0 {
		return pages
	}
	for _, path := range values["path"] {
		if !slices.Contains(pages, path) {
			return pages
		}
	}
	return slices.DeleteFunc(pages, func(p string) bool { return !slices.Contains(values["path"], p) })
}

func fetchStats(ctx context.Context) (samples, string, error) {
	c := creds.Load()
	if c == nil {
		return nil, "", fmt.Errorf("no token yet: the core has not fetched /manifest")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, core+"/internal/stats?page_interest=1", nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := coreRequest(req, *c, 30*time.Second)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// A 403 only suspends sampling until stats:read is granted again.
		if resp.StatusCode == http.StatusUnauthorized {
			creds.CompareAndSwap(c, nil)
		}
		return nil, "", coreError("stats", resp)
	}
	stats, err := readStats(resp.Body)
	var hint string
	if hints := resp.Header.Values("X-Panel-Watched-Pages"); len(hints) == 1 {
		hint = hints[0]
	}
	return stats, hint, err
}

// Log only the stable code. Messages and field details may contain private data.
func coreError(operation string, resp *http.Response) error {
	var body struct{ Error struct{ Code string } }
	if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body) == nil && body.Error.Code != "" {
		return fmt.Errorf("%s: HTTP %d (%q)", operation, resp.StatusCode, body.Error.Code)
	}
	return fmt.Errorf("%s: HTTP %d", operation, resp.StatusCode)
}

func readStats(body io.Reader) (samples, error) {
	reader := &io.LimitedReader{R: body, N: maxStatsResponse + 1}
	dec := json.NewDecoder(reader)
	// Stream the items directly into the per-service totals.
	for _, want := range []any{json.Delim('{'), "items", json.Delim('[')} {
		if got, err := dec.Token(); err != nil || got != want {
			return nil, fmt.Errorf("expected a stats object with an items array")
		}
	}
	out := make(samples)
	for dec.More() {
		var row stat
		if err := dec.Decode(&row); err != nil {
			return nil, err
		}
		out.add(row)
	}
	for _, want := range []json.Delim{']', '}'} {
		if got, err := dec.Token(); err != nil || got != want {
			return nil, fmt.Errorf("invalid stats envelope")
		}
	}
	_, err := dec.Token()
	if reader.N == 0 {
		return nil, fmt.Errorf("stats response exceeds %d bytes", maxStatsResponse)
	}
	if err != io.EOF {
		return nil, fmt.Errorf("trailing data after stats")
	}
	return out, nil
}

type aggregate struct {
	stack                 string
	cpu                   float64
	mem, limit            uint64
	netRX, netTX          uint64
	blockRead, blockWrite uint64
	count                 uint64
}

type samples map[string]*aggregate

func (byService samples) add(s stat) {
	if s.Err != "" || s.Service == "" {
		return // an unreachable node is not idle
	}
	a := byService[s.Service]
	if a == nil {
		a = &aggregate{stack: s.Stack}
		byService[s.Service] = a
	}
	a.cpu += s.CPU
	a.mem += s.Mem
	a.netRX += s.NetRX
	a.netTX += s.NetTX
	a.blockRead += s.BlockRead
	a.blockWrite += s.BlockWrite
	// The memory limit is per replica. On unequal nodes show the largest one.
	a.limit = max(a.limit, s.MemLimit)
	a.count++
}

func save(ctx context.Context, db *sql.DB, now time.Time, byService samples) error {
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
func latest(ctx context.Context, db *sql.DB, now time.Time) ([]row, error) {
	// Seek to each service and its last row via the (service, ts) primary key.
	// GROUP BY service would scan the entire retention window on every refresh.
	rs, err := db.QueryContext(ctx, `
		WITH RECURSIVE names(name) AS (
			SELECT MIN(service) FROM samples
			UNION ALL
			SELECT (SELECT MIN(service) FROM samples WHERE service > name)
			FROM names WHERE name IS NOT NULL
		)
		SELECT service, stack, cpu, mem, mem_limit, replicas, ts
		FROM names CROSS JOIN samples
		WHERE service = name AND ts = (SELECT MAX(ts) FROM samples WHERE service = name)`)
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

type history struct {
	cpu, mem [][2]float64
	rates    [4][][2]float64
}

// Aggregate all six charts in one snapshot. Include the right endpoint in the
// last bucket so a full range never produces an extra point.
func series(ctx context.Context, db *sql.DB, service string, from, to time.Time) (history, error) {
	const buckets = 180
	width := max(1, (to.Unix()-from.Unix()+buckets-1)/buckets)
	rs, err := db.QueryContext(ctx, `
		SELECT ROUND(AVG(ts)), AVG(cpu), AVG(mem),
		       AVG(net_rx), AVG(net_tx), AVG(block_read), AVG(block_write)
		FROM samples WHERE service = ?4 AND ts BETWEEN ?1 AND ?5
		GROUP BY MIN((ts-?1)/?2, ?3) ORDER BY 1`, from.Unix(), width, buckets-1, service, to.Unix())
	if err != nil {
		return history{}, err
	}
	defer rs.Close()
	var h history
	var last float64
	var prev [4]float64
	for rs.Next() {
		var ts, cpu, mem float64
		var counters [4]float64
		if err := rs.Scan(&ts, &cpu, &mem, &counters[0], &counters[1], &counters[2], &counters[3]); err != nil {
			return history{}, err
		}
		if len(h.cpu) != 0 {
			for i, value := range counters {
				// A container restart can reset a cumulative Docker counter.
				rate := max(0, value-prev[i]) / (ts - last)
				h.rates[i] = append(h.rates[i], [2]float64{ts, rate})
			}
		}
		h.cpu = append(h.cpu, [2]float64{ts, cpu})
		h.mem = append(h.mem, [2]float64{ts, mem})
		last, prev = ts, counters
	}
	return h, rs.Err()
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
	req.Header.Set("Content-Type", "application/json")
	resp, err := coreRequest(req, *c, 10*time.Second)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return coreError("notify", resp)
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
	return document{UI: 2, Blocks: append(blocks,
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

func overviewPage(w http.ResponseWriter, db *sql.DB, r *http.Request) {
	rows, err := latest(r.Context(), db, time.Now())
	if err != nil {
		log.Printf("read overview: %v", err)
		http.Error(w, "metrics unavailable", http.StatusInternalServerError)
		return
	}
	warn := ""
	if creds.Load() == nil {
		warn = "No token yet: waiting for the core to fetch /manifest."
	}
	write(w, overviewDoc(rows, warn))
}

// The stats API and existing SQLite rows identify a service by name.
// Only service tabs carry an ID. The stack is display context.
func serviceOf(r *http.Request) (name string, tab bool) {
	query := r.URL.Query()
	return query.Get("name"), query.Get("id") != ""
}

// serviceDoc is one service's history: a range to pick, and a chart per number.
// They share one time axis, so a hover compares every metric at once. A tab
// does not repeat the service's name or link out of it, the panel already does.
func serviceDoc(ctx context.Context, db *sql.DB, name string, tab bool, rangeLabel string, now time.Time) (document, error) {
	label, d := rangeOf(rangeLabel)
	from := now.Add(-d)
	h, err := series(ctx, db, name, from, now)
	if err != nil {
		return document{}, err
	}
	chart := func(title, unit string, pts [][2]float64) block {
		if pts == nil {
			pts = [][2]float64{}
		}
		return block{"type": "chart", "title": title, "unit": unit, "sync": "time", "from": from.Unix(), "to": now.Unix(),
			"empty": "No samples in this range.", "series": []block{{"name": title, "points": pts}}}
	}
	charts := []block{chart("CPU, % of one core", "percent", h.cpu), chart("Memory", "bytes", h.mem)}
	for i, title := range []string{"Network receive", "Network transmit", "Block read", "Block write"} {
		charts = append(charts, chart(title, "bytes/s", h.rates[i]))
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
	return document{UI: 2, Blocks: append(blocks, charts...)}, nil
}

func (h *serviceHistory) servicePage(w http.ResponseWriter, db *sql.DB, r *http.Request) {
	name, tab := serviceOf(r)
	if name == "" {
		write(w, document{UI: 2, Blocks: []block{{"type": "banner", "tone": "warning", "text": "Open a service from the list to see its history."}}})
		return
	}
	label, _ := rangeOf(r.URL.Query().Get("range"))
	body, err := h.get(r.Context(), db, historyKey{service: name, rangeLabel: label, tab: tab}, time.Now())
	if err != nil {
		log.Printf("read history: %v", err)
		http.Error(w, "metrics unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}
