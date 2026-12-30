// detect-baggage flags airport X-ray scanner readings; see pkg/baggage.
//
//	go run ./cmd/tools/detect-baggage -db-conn 'postgres://…'
package main

import (
	"context"
	"database/sql"
	"flag"
	"log"

	_ "github.com/jackc/pgx/v5/stdlib"

	"safecast-new-map/pkg/baggage"
)

func main() {
	conn := flag.String("db-conn", "", "PostgreSQL connection string")
	flag.Parse()
	db, err := sql.Open("pgx", *conn)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`ALTER TABLE markers ADD COLUMN IF NOT EXISTS xray BOOLEAN`); err != nil {
		log.Fatal(err)
	}
	n, err := baggage.Run(context.Background(), db, log.Printf)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("done: %d markers changed", n)
}
