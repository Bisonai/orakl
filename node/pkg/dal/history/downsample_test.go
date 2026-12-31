package history

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// queryAllRows is the reference for Query: read every row in range, downsample in Go.
func queryAllRows(tb testing.TB, s *Store, symbols []string, since time.Time, step time.Duration) map[string]Series {
	tb.Helper()
	stepMs := step.Milliseconds()
	sinceMs := floorTo(since.UnixMilli()+stepMs-1, stepMs)
	stmt, err := s.db.Prepare("SELECT bucket_start, value, decimals FROM history WHERE symbol = ? AND bucket_start >= ? ORDER BY bucket_start")
	require.NoError(tb, err)
	defer stmt.Close()
	out := map[string]Series{}
	for _, symbol := range symbols {
		rows, err := stmt.Query(symbol, sinceMs)
		require.NoError(tb, err)
		series := Series{Points: []Point{}}
		for rows.Next() {
			var bucket, value int64
			var decimals string
			if err := rows.Scan(&bucket, &value, &decimals); err != nil { // no require: it would slow the benchmark
				tb.Fatal(err)
			}
			if decimals != series.Decimals {
				series.Points = series.Points[:0]
			}
			p := Point{Time: floorTo(bucket, stepMs), Value: strconv.FormatInt(value, 10)}
			if n := len(series.Points); n > 0 && series.Points[n-1].Time == p.Time {
				series.Points[n-1] = p
			} else {
				series.Points = append(series.Points, p)
			}
			series.Decimals = decimals
		}
		require.NoError(tb, rows.Err())
		require.NoError(tb, rows.Close())
		out[symbol] = series
	}
	return out
}

func TestQueryMatchesFullRead(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, testConfig(t))
	const windows = 400
	tx, err := s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	rng := rand.New(rand.NewPCG(1, 2))
	var symbols []string
	for i := 0; i < 60; i++ {
		symbol := fmt.Sprintf("S%d-USDT", i)
		symbols = append(symbols, symbol)
		missing := []float64{0, 0.02, 0.5, 0.95}[i%4]
		changes := []float64{0, 0.004, 0.05}[i%3] // decimals flip, also back within one step
		decimals := []string{"8", "4"}
		spacing := 5 * time.Minute
		if i%5 == 4 {
			spacing = time.Minute // stored under a shorter interval
		}
		outage := rng.IntN(windows)
		for w := 0; w < windows; w++ {
			if rng.Float64() < changes {
				decimals[0], decimals[1] = decimals[1], decimals[0]
			}
			if rng.Float64() < missing || (w >= outage && w < outage+30) {
				continue
			}
			bucket := floorTo(t0.UnixMilli(), spacing.Milliseconds()) + int64(w)*spacing.Milliseconds()
			_, err := tx.ExecContext(ctx, upsertQuery, symbol, bucket, rng.Int64N(1e12)-1e6, decimals[0], bucket)
			require.NoError(t, err)
		}
	}
	require.NoError(t, tx.Commit())
	symbols = append(symbols, "NONE-USDT")

	for _, step := range []time.Duration{5 * time.Minute, 10 * time.Minute, 35 * time.Minute, time.Hour, 4 * time.Hour, 24 * time.Hour} {
		for _, offset := range []time.Duration{-time.Hour, 0, 7*time.Hour + 13*time.Minute, 33 * time.Hour, 100 * time.Hour} {
			since := t0.Add(offset)
			got, err := s.Query(ctx, symbols, since, step)
			require.NoError(t, err)
			require.Equal(t, queryAllRows(t, s, symbols, since, step), got, "step %s offset %s", step, offset)
		}
	}
}

// TestQueryPlans: every query is a range search on the primary key.
func TestQueryPlans(t *testing.T) {
	s := openStore(t, testConfig(t))
	for query, args := range map[string][]any{
		seriesQuery:      {"A", 0},
		downsampleQuery:  {"A", 0, 3_600_000, 300_000},
		lastInRangeQuery: {"A", 0, 1},
	} {
		rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, args...)
		require.NoError(t, err)
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			plan = append(plan, detail)
		}
		require.NoError(t, rows.Close())
		all := strings.Join(plan, "\n")
		t.Log(all)
		assert.Contains(t, all, "SEARCH history USING PRIMARY KEY (symbol=? AND bucket_start>?")
		assert.NotContains(t, all, "SCAN history")
		assert.NotContains(t, all, "TEMP B-TREE")
	}
}

// BenchmarkQuery: 7 days of 5m windows for 240 symbols, with 0, 2 and 50% of the windows missing.
func BenchmarkQuery(b *testing.B) {
	ctx := context.Background()
	for _, missing := range []float64{0, 0.02, 0.5} {
		s, err := Open(ctx, Config{Path: b.TempDir() + "/" + FileName, Interval: DefaultInterval, Retention: DefaultRetention})
		require.NoError(b, err)
		b.Cleanup(func() { _ = s.Close() })
		rng := rand.New(rand.NewPCG(1, 2))
		start := t0.Truncate(time.Hour)
		symbols := make([]string, 240)
		for i := range symbols {
			symbols[i] = fmt.Sprintf("SYM%03d-USDT", i)
		}
		for w := 0; w < 7*24*12; w++ {
			for i, symbol := range symbols {
				if rng.Float64() >= missing {
					s.Record(symbol, int64(w*i), "8", start.Add(time.Duration(w)*DefaultInterval))
				}
			}
			if w%48 == 47 {
				require.NoError(b, s.Flush(ctx))
			}
		}
		for _, step := range []time.Duration{DefaultInterval, 10 * time.Minute, time.Hour, 4 * time.Hour} {
			name := fmt.Sprintf("missing=%v/step=%s/", missing, step)
			b.Run(name+"all-rows", func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					queryAllRows(b, s, symbols, start, step)
				}
			})
			b.Run(name+"query", func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					_, err := s.Query(ctx, symbols, start, step)
					require.NoError(b, err)
				}
			})
		}
	}
}
