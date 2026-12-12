package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestHistoryRatesAndLatest(t *testing.T) {
	db, now := seeded(t)
	from := now.Add(-time.Hour)
	for i, s := range []stat{
		{Service: "db", CPU: 50, NetRX: 300, NetTX: 300, BlockRead: 300, BlockWrite: 300},
		{Service: "db", CPU: 1, NetRX: 340, NetTX: 380, BlockRead: 420, BlockWrite: 460},
		{Service: "db", CPU: 2},
	} {
		if err := saveStats(t.Context(), db, from.Add(time.Duration(i)*40*time.Second), []stat{s}); err != nil {
			t.Fatal(err)
		}
	}
	h, err := series(t.Context(), db, "db", from, now)
	if err != nil {
		t.Fatal(err)
	}
	for i, rates := range h.rates {
		if len(rates) != 2 || rates[0][1] != float64(i+1) || rates[1][1] != 0 {
			t.Fatalf("counter %d: %v", i, rates)
		}
	}
	rows, err := latest(t.Context(), db, now)
	if err != nil || len(rows) != 2 || rows[0].Service != "api" || rows[1].Service != "db" || rows[1].CPU != 2 {
		t.Fatalf("latest across sampling gaps: %v, %v", rows, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := latest(ctx, db, now); !errors.Is(err, context.Canceled) {
		t.Errorf("overview did not cancel: %v", err)
	}
	if _, err := series(ctx, db, "db", from, now); !errors.Is(err, context.Canceled) {
		t.Errorf("history did not cancel: %v", err)
	}
}

func TestSeriesIncludesBothEndpointsWithinBudget(t *testing.T) {
	db, now := seeded(t)
	from := now.Add(-time.Hour)
	_, err := db.Exec(`WITH RECURSIVE ticks(i) AS (
		SELECT 0 UNION ALL SELECT i+1 FROM ticks WHERE i < 180
	)
	INSERT INTO samples SELECT ? + 20*i, 'db', 'shop', i, 100, 1000, 20*i, 0, 0, 0, 1
	FROM ticks`, from.Unix())
	if err != nil {
		t.Fatal(err)
	}
	h, err := series(t.Context(), db, "db", from, now)
	if err != nil || len(h.cpu) != 180 || len(h.rates[0]) != 179 ||
		h.cpu[0][1] != 0 || h.cpu[179][1] != 179.5 || h.rates[0][178][1] != 1 {
		t.Fatalf("unexpected bucket boundaries: %v, %v", h, err)
	}
}

func BenchmarkHistory(b *testing.B) {
	db, err := openDB(b.TempDir() + "/metrics.db")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	now := time.Unix(1_800_000_000, 0)
	// Twelve services, one week of 30-second samples.
	_, err = db.Exec(`WITH RECURSIVE ticks(i) AS (
		SELECT 0 UNION ALL SELECT i+1 FROM ticks WHERE i < 20159
	), services(id) AS (
		SELECT 1 UNION ALL SELECT id+1 FROM services WHERE id < 12
	)
	INSERT INTO samples SELECT ? - 30*i, 'api'||id, 'shop', id, 100, 1000, 100, 200, 300, 400, 1
	FROM services, ticks`, now.Unix())
	if err != nil {
		b.Fatal(err)
	}
	b.Run("overview", func(b *testing.B) {
		for b.Loop() {
			rows, err := latest(b.Context(), db, now)
			if err != nil || len(rows) != 12 {
				b.Fatalf("latest: %v, %d rows", err, len(rows))
			}
		}
	})
	b.Run("charts", func(b *testing.B) {
		for b.Loop() {
			if _, err := serviceDoc(b.Context(), db, "api1", true, "7d", now); err != nil {
				b.Fatal(err)
			}
		}
	})
}
