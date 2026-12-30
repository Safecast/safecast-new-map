// classify-airborne sets markers.airborne from height above ground.
//
//	go run ./cmd/tools/classify-airborne -db-conn "postgres://..." -bbox 30,129,46,146  # test area
//	go run ./cmd/tools/classify-airborne -db-conn "postgres://..."                      # everything new
package main

import (
	"context"
	"database/sql"
	"flag"
	"log"
	"strconv"
	"strings"

	_ "github.com/jackc/pgx/v5/stdlib"

	"safecast-new-map/pkg/airborne"
)

func main() {
	conn := flag.String("db-conn", "", "PostgreSQL connection string")
	bbox := flag.String("bbox", "", "minLat,minLon,maxLat,maxLon (does not save progress)")
	flag.Parse()

	db, err := sql.Open("pgx", *conn)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `ALTER TABLE markers ADD COLUMN IF NOT EXISTS airborne BOOLEAN`); err != nil {
		log.Fatal(err)
	}

	opts := airborne.Options{Logf: log.Printf}
	if *bbox != "" {
		var b [4]float64
		parts := strings.Split(*bbox, ",")
		if len(parts) != 4 {
			log.Fatal("-bbox needs four numbers")
		}
		for i, p := range parts {
			if b[i], err = strconv.ParseFloat(strings.TrimSpace(p), 64); err != nil {
				log.Fatal(err)
			}
		}
		opts.BBox = &b
	}
	n, err := airborne.Run(ctx, db, airborne.NewTerrain(), opts)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("done: %d markers flagged; clear the tile cache to redraw overview tiles", n)
}
