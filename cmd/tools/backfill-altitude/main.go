// backfill-altitude re-reads the original bGeigie logs of api.safecast.org
// imports (uploads.source_url) and fills markers.altitude, which earlier
// importers dropped. Resumable: finished uploads are recorded in
// altitude_backfill. Only rows with altitude IS NULL are touched.
//
//	go run ./cmd/tools/backfill-altitude -db-conn "postgres://..." -track dVP1Pd   # test one track
//	go run ./cmd/tools/backfill-altitude -db-conn "postgres://..." -workers 6      # everything
package main

import (
	"bufio"
	"context"
	"database/sql"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

type upload struct {
	id    int64
	track string
	url   string
}

func main() {
	conn := flag.String("db-conn", "", "PostgreSQL connection string")
	workers := flag.Int("workers", 4, "parallel downloads")
	limit := flag.Int("limit", 0, "max uploads to process (0 = all)")
	track := flag.String("track", "", "only this track ID")
	dry := flag.Bool("dry-run", false, "parse and count, do not update")
	newestFirst := flag.Bool("newest-first", false, "process newest uploads first")
	flag.Parse()
	if *conn == "" {
		log.Fatal("-db-conn is required")
	}
	db, err := sql.Open("pgx", *conn)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(*workers + 1)
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS altitude_backfill (
		upload_id BIGINT PRIMARY KEY, track_id TEXT, points INT, rows_updated INT,
		status TEXT, done_at TIMESTAMPTZ DEFAULT now())`); err != nil {
		log.Fatal(err)
	}

	order := "ASC"
	if *newestFirst {
		order = "DESC"
	}
	q := `SELECT u.id, u.track_id, u.source_url FROM uploads u
		WHERE u.source = 'safecast-api' AND u.source_url <> '' AND u.track_id <> ''
		AND NOT EXISTS (SELECT 1 FROM altitude_backfill b WHERE b.upload_id = u.id)`
	args := []any{}
	if *track != "" {
		q += ` AND u.track_id = $1`
		args = append(args, *track)
	}
	q += ` ORDER BY u.id ` + order
	if *limit > 0 {
		q += ` LIMIT ` + strconv.Itoa(*limit)
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		log.Fatal(err)
	}
	var todo []upload
	for rows.Next() {
		var u upload
		if err := rows.Scan(&u.id, &u.track, &u.url); err != nil {
			log.Fatal(err)
		}
		todo = append(todo, u)
	}
	rows.Close()
	log.Printf("%d uploads to process", len(todo))

	var done, updated, failed atomic.Int64
	jobs := make(chan upload)
	var wg sync.WaitGroup
	client := &http.Client{Timeout: 90 * time.Second}
	for i := 0; i < *workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for u := range jobs {
				pts, n, status := process(ctx, db, client, u, *dry)
				if status == "error" {
					failed.Add(1) // not recorded, retried on next run
				} else if !*dry {
					_, err := db.ExecContext(ctx, `INSERT INTO altitude_backfill
						(upload_id, track_id, points, rows_updated, status) VALUES ($1,$2,$3,$4,$5)
						ON CONFLICT (upload_id) DO NOTHING`, u.id, u.track, pts, n, status)
					if err != nil {
						log.Printf("record %d: %v", u.id, err)
					}
				}
				updated.Add(int64(n))
				if d := done.Add(1); d%200 == 0 {
					log.Printf("progress %d/%d uploads, %d rows updated, %d errors", d, len(todo), updated.Load(), failed.Load())
				}
			}
		}()
	}
	for _, u := range todo {
		jobs <- u
	}
	close(jobs)
	wg.Wait()
	log.Printf("finished: %d uploads, %d rows updated, %d errors (rerun to retry)", done.Load(), updated.Load(), failed.Load())
}

func process(ctx context.Context, db *sql.DB, c *http.Client, u upload, dry bool) (points, updated int, status string) {
	var body []byte
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		var code int
		body, code, err = fetch(ctx, c, u.url)
		if err == nil && code == http.StatusOK {
			break
		}
		if err == nil && (code == 403 || code == 404) {
			return 0, 0, "missing"
		}
		if err == nil {
			err = fmt.Errorf("HTTP %d", code)
		}
		time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
	}
	if err != nil {
		log.Printf("upload %d (%s): %v", u.id, u.track, err)
		return 0, 0, "error"
	}
	dates, alts := parseAltitudes(body)
	if len(dates) == 0 {
		return 0, 0, "no-altitude"
	}
	if dry {
		return len(dates), 0, "dry"
	}
	res, err := db.ExecContext(ctx, `UPDATE markers m SET altitude = v.alt
		FROM unnest($1::bigint[], $2::float8[]) AS v(d, alt)
		WHERE m.trackid = $3 AND m.date = v.d AND m.altitude IS NULL`, dates, alts, u.track)
	if err != nil {
		log.Printf("upload %d (%s): update: %v", u.id, u.track, err)
		return 0, 0, "error"
	}
	n, _ := res.RowsAffected()
	return len(dates), int(n), "ok"
}

func fetch(ctx context.Context, c *http.Client, url string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	return b, resp.StatusCode, err
}

// parseAltitudes mirrors the importer: $..RDD lines with an RFC3339 timestamp in
// field 2 and GPS altitude (metres) in field 11 (0-based, e.g. -20.4 in
// $BNRDD,5026,2026-12-11T12:54:02Z,36,4,217,A,5224.1686,N,0519.3160,E,-20.4,A,7,289).
func parseAltitudes(b []byte) (dates []int64, alts []float64) {
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "$") || (!strings.Contains(line, "RDD") && !strings.Contains(line, "CZR")) {
			continue
		}
		if i := strings.IndexByte(line, '*'); i != -1 {
			line = line[:i]
		}
		p := strings.Split(line, ",")
		if len(p) < 12 || !strings.Contains(p[2], "T") {
			continue
		}
		if len(p) > 12 && strings.TrimSpace(p[12]) == "V" { // GPS fix invalid
			continue
		}
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(p[2]))
		if err != nil {
			continue
		}
		a, err := strconv.ParseFloat(strings.TrimSpace(p[11]), 64)
		if err != nil {
			continue
		}
		dates = append(dates, t.Unix())
		alts = append(alts, a)
	}
	return
}
