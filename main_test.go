package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func saveStats(ctx context.Context, db *sql.DB, now time.Time, stats []stat) error {
	out := make(samples)
	for _, s := range stats {
		out.add(s)
	}
	return save(ctx, db, now, out)
}

func TestSaveAndSeries(t *testing.T) {
	db, err := openDB(t.TempDir() + "/m.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().Truncate(time.Minute)
	stats := []stat{
		{Node: "n1", Service: "api", Stack: "shop", Slot: 1, CPU: 10, Mem: 100, MemLimit: 1000, NetRX: 100, BlockWrite: 30},
		{Node: "n2", Service: "api", Stack: "shop", Slot: 2, CPU: 5, Mem: 50, MemLimit: 1000, NetRX: 50, BlockWrite: 10},
		{Node: "n2", Service: "db", Stack: "shop", CPU: 1, Mem: 10},
		{Node: "n3", Err: "unreachable"},
	}
	if err := saveStats(t.Context(), db, now, stats); err != nil {
		t.Fatal(err)
	}
	if err := saveStats(t.Context(), db, now.Add(-2*time.Hour), stats); err != nil {
		t.Fatal(err)
	}
	// Older than the retention window: must not survive the next write.
	if err := saveStats(t.Context(), db, now.Add(-retention-time.Hour), stats); err != nil {
		t.Fatal(err)
	}
	if err := saveStats(t.Context(), db, now.Add(time.Second), stats); err != nil {
		t.Fatal(err)
	}

	rows, err := latest(t.Context(), db, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("want api and db (the errored node dropped), got %+v", rows)
	}
	if rows[0].Service != "api" || rows[0].CPU != 15 || rows[0].Replicas != 2 || rows[0].Mem != 150 {
		t.Errorf("replicas not summed, hungriest not first: %+v", rows[0])
	}
	if rows[0].MemLimit != 1000 {
		t.Errorf("the limit is per replica, not a sum: %+v", rows[0])
	}
	var netRX uint64
	if err := db.QueryRow(`SELECT net_rx FROM samples WHERE service = 'api' AND ts = ?`, now.Unix()).Scan(&netRX); err != nil || netRX != 150 {
		t.Fatalf("network counters not summed: %d, %v", netRX, err)
	}

	h, err := series(t.Context(), db, "api", now.Add(-3*time.Hour), now.Add(time.Minute))
	cpu, mem, rates := h.cpu, h.mem, h.rates
	if err != nil {
		t.Fatal(err)
	}
	if len(cpu) != 2 || len(mem) != 2 {
		t.Fatalf("want 2 buckets in range, retained row excluded: cpu=%v mem=%v", cpu, mem)
	}
	if cpu[1][1] != 15 || mem[1][1] != 150 {
		t.Errorf("bucket values wrong: %v %v", cpu[1], mem[1])
	}
	for _, rate := range rates {
		if len(rate) != 1 || rate[0][1] != 0 || rate[0][0] != cpu[1][0] {
			t.Errorf("counter series should handle equal samples: %v", rate)
		}
	}
}

func TestSeriesUsesEachCounterAndClampsResets(t *testing.T) {
	db, err := openDB(t.TempDir() + "/m.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i, s := range []stat{
		{Service: "api", NetRX: 100, NetTX: 100, BlockRead: 250, BlockWrite: 10},
		{Service: "api", NetRX: 110, NetTX: 120, BlockRead: 25, BlockWrite: 50},
	} {
		if err := saveStats(t.Context(), db, time.Unix(100+int64(i)*10, 0), []stat{s}); err != nil {
			t.Fatal(err)
		}
	}
	h, err := series(t.Context(), db, "api", time.Unix(100, 0), time.Unix(110, 0))
	rates := h.rates
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range [...]float64{1, 2, 0, 4} {
		if got := rates[i]; len(got) != 1 || got[0] != ([2]float64{110, want}) {
			t.Errorf("counter %d: got %v, want %v bytes/s at 110", i, got, want)
		}
	}
}

func TestOpenDBUpgradesLegacySamples(t *testing.T) {
	path := t.TempDir() + "/legacy.db"
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`CREATE TABLE samples (
		ts INTEGER NOT NULL, service TEXT NOT NULL, stack TEXT NOT NULL DEFAULT '',
		cpu REAL NOT NULL, mem INTEGER NOT NULL, mem_limit INTEGER NOT NULL,
		replicas INTEGER NOT NULL, PRIMARY KEY (service, ts)
	) WITHOUT ROWID;
	INSERT INTO samples VALUES (100, 'api', '', 1, 2, 3, 4);`)
	legacy.Close()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		db, err := openDB(path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := saveStats(t.Context(), db, time.Unix(101, 0), []stat{{Service: "api", NetRX: 17, NetTX: 23, BlockRead: 31, BlockWrite: 47}}); err != nil {
			t.Fatal(err)
		}
		for _, target := range []struct {
			ts   int
			want [5]int
		}{{100, [5]int{0, 0, 0, 0, 4}}, {101, [5]int{17, 23, 31, 47, 1}}} {
			var got [5]int
			err := db.QueryRow(`SELECT net_rx, net_tx, block_read, block_write, replicas FROM samples WHERE ts = ?`, target.ts).
				Scan(&got[0], &got[1], &got[2], &got[3], &got[4])
			if err != nil || got != target.want {
				t.Fatalf("sample %d: got %v, err %v, want %v", target.ts, got, err, target.want)
			}
		}
	}
}

func TestManifestIsContractFourWithTwoPages(t *testing.T) {
	var m struct {
		Contract      int `json:"contract"`
		Contributions []struct {
			Slot, Path, Role string
		} `json:"contributions"`
		Permissions struct{ Required []string } `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(manifest), &m); err != nil {
		t.Fatal(err)
	}
	slots := map[string]string{}
	for _, c := range m.Contributions {
		slots[c.Slot] = c.Path
		if c.Role != "viewer" {
			t.Errorf("%s: the numbers are what the panel shows a viewer, got role %q", c.Slot, c.Role)
		}
	}
	if m.Contract != 4 || slots["nav"] != "/" || slots["service.tab"] != "/service" || len(m.Permissions.Required) != 1 || m.Permissions.Required[0] != "stats:read" {
		t.Fatalf("%+v", m)
	}
}

func seeded(t *testing.T) (*sql.DB, time.Time) {
	t.Helper()
	db, err := openDB(t.TempDir() + "/m.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Now()
	for i := range 3 {
		s := []stat{{Node: "n1", Service: "api", Stack: "shop", Slot: 1, CPU: float64(i), Mem: 100, MemLimit: 1000, NetRX: uint64(100 * i)},
			{Node: "n2", Service: "api", Stack: "shop", Slot: 2, CPU: 1, Mem: 50, MemLimit: 1000}}
		if err := saveStats(t.Context(), db, now.Add(-time.Duration(2-i)*time.Minute), s); err != nil {
			t.Fatal(err)
		}
	}
	return db, now
}

func TestSamplerCancelsInFlightRequest(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	coreServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer coreServer.Close()
	defer close(release)
	oldCore, oldCreds := core, creds.Swap(&[2]string{"metrics", "test-token"})
	core = coreServer.URL
	t.Cleanup(func() {
		core = oldCore
		creds.Store(oldCreds)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		sampler(ctx, nil, new(serviceHistory))
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("stats request never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sampler did not stop after cancellation")
	}
}

func TestOverviewIsATableOfServicesWithLinksIntoTheModule(t *testing.T) {
	db, now := seeded(t)
	rows, err := latest(t.Context(), db, now)
	if err != nil {
		t.Fatal(err)
	}
	d := overviewDoc(rows, "")
	var table block
	for _, b := range d.Blocks {
		if b["type"] == "table" {
			table = b
		}
	}
	r := table["rows"].([]block)
	if len(r) != 1 || r[0]["replicas"] != 2 || r[0]["memory"] != "150 B / 2 × 1000 B" {
		t.Fatalf("%+v", r)
	}
	if href := r[0]["service"].(block)["href"].(block); href["path"] != "/service?name=api" {
		t.Errorf("a link must open the service page: %+v", href)
	}
	if d.Blocks[0]["type"] != "stat" {
		t.Errorf("no banner while the token is known: %+v", d.Blocks[0])
	}
	if w := overviewDoc(nil, "No token yet"); w.Blocks[0]["type"] != "banner" {
		t.Errorf("a missing token is said first: %+v", w.Blocks[0])
	}
}

func TestServiceDocumentHasAChartPerNumberOnOneAxisAndAPageOfItsOwnWithAWayBack(t *testing.T) {
	db, now := seeded(t)
	standalone, err := serviceDoc(t.Context(), db, "api", false, "1h", now)
	if err != nil {
		t.Fatal(err)
	}
	tab, err := serviceDoc(t.Context(), db, "api", true, "1h", now)
	if err != nil {
		t.Fatal(err)
	}

	titles := func(d document) (charts []string, types []any) {
		for _, b := range d.Blocks {
			types = append(types, b["type"])
			if b["type"] == "chart" {
				charts = append(charts, b["title"].(string))
				if b["sync"] != "time" {
					t.Errorf("charts share one time axis: %+v", b)
				}
			}
		}
		return
	}
	charts, tabTypes := titles(tab)
	if len(charts) != 6 || charts[0] != "CPU, % of one core" || charts[5] != "Block write" {
		t.Errorf("charts: %v", charts)
	}
	// A tab is inside the service's own page: no heading, no link out of it.
	if tabTypes[0] != "choice" {
		t.Errorf("a tab starts with the range: %v", tabTypes)
	}
	if _, types := titles(standalone); types[0] != "link" || types[1] != "heading" || types[2] != "choice" {
		t.Errorf("a page of its own has a way back and a heading: %v", types)
	}

	// Points are [unix seconds, value] pairs.
	cpu := tab.Blocks[1]["series"].([]block)[0]["points"].([][2]float64)
	if len(cpu) != 3 || cpu[0][1] != 1 || cpu[2][1] != 3 { // the replicas are summed: (0+1), (1+1), (2+1)
		t.Errorf("cpu points: %v", cpu)
	}
	if _, err := json.Marshal(tab); err != nil {
		t.Fatal(err)
	}
}

func TestServicePageAsksWhichServiceWhenNoneIsGiven(t *testing.T) {
	db, _ := seeded(t)
	page := func(query string) document {
		rec := httptest.NewRecorder()
		new(serviceHistory).servicePage(rec, db, httptest.NewRequest("GET", "/service?"+query, nil))
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%s: %d %s", query, rec.Code, rec.Body)
		}
		var d document
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := page(""); d.Blocks[0]["type"] != "banner" {
		t.Errorf("no service: %+v", d.Blocks)
	}
	// Only tabs include the service ID.
	if tab := page("name=api&id=abc&stack=shop&range=24h"); tab.UI != 2 || tab.Blocks[0]["value"] != "24h" {
		t.Errorf("tab: %+v", tab.Blocks[0])
	}
	if own := page("name=api"); own.Blocks[0]["type"] != "link" {
		t.Errorf("own page: %+v", own.Blocks[0])
	}
	if d := page("name=api&range=forever"); d.Blocks[2]["value"] != "6h" {
		t.Errorf("an unknown range is six hours: %+v", d.Blocks[2])
	}
}
