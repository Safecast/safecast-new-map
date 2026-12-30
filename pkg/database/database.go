package database

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Database represents the interface for interacting with the database.
type Database struct {
	DB          *sql.DB             // The underlying SQL database connection
	idGenerator chan int64          // Channel for generating unique IDs
	Driver      string              // Normalized driver name so SQL builders can stay declarative
	pipeline    *serializedPipeline // Serialises reads and writes for single-writer engines with workload-aware queues
	upkeep      *duckDBMaintenance  // Coordinates background maintenance for DuckDB so imports end with a compact file
	duckTempDir string              // Per-database temp directory rooted beside the database file so spills stay colocated
	duckCleanup func() error        // Cleanup hook that removes the temp directory when the process shuts down
	// ReadOnly is true when PostgreSQL reports transaction_read_only=on.
	// Startup must not create schema, seed rows, or build indexes on this connection.
	ReadOnly bool
}

// realtimeConverter is configured by the safecastrealtime package to translate
// raw Safecast units into µSv/h.  Keeping the dependency injected avoids an
// import cycle and mirrors the Go Proverb "The bigger the interface, the
// weaker the abstraction" by exposing only the function we need.
var realtimeConverter func(float64, string) (float64, bool)

// SetRealtimeConverter stores the helper used to convert Safecast realtime
// units.  We call it from main when the realtime feature is enabled so other
// database code can stay agnostic of specific detector logic.
func SetRealtimeConverter(fn func(float64, string) (float64, bool)) {
	realtimeConverter = fn
}

// NewDatabase opens DB and configures connection pooling.
// For SQLite/Chai we force single-connection mode (no concurrent DB access).
func NewDatabase(config Config) (*Database, error) {
	driverName := strings.ToLower(strings.TrimSpace(config.DBType))
	var (
		dsn                string
		applySQLitePragmas bool
		duckMemoryLimit    string
		duckTempDir        string
		duckCleanup        func() error
	)

	switch driverName {
	case "sqlite":
		applySQLitePragmas = true
		dsn = config.DBPath
		if dsn == "" {
			dsn = fmt.Sprintf("database-%d.%s", config.Port, driverName)
		}
	case "chai":
		// Chai is a separate driver that happens to reuse sqlite-style DSNs.
		// We still keep the single-connection behaviour but intentionally
		// skip SQLite-specific PRAGMA tuning so the driver can manage its
		// own transaction and caching strategy.
		dsn = config.DBPath
		if dsn == "" {
			dsn = fmt.Sprintf("database-%d.%s", config.Port, driverName)
		}
	case "duckdb":
		// файл создастся при первом открытии
		dsn = config.DBPath
		if dsn == "" {
			dsn = fmt.Sprintf("database-%d.duckdb", config.Port)
		}
		duckMemoryLimit = deriveDuckDBMemoryLimit(log.Printf)
		duckTempDir, duckCleanup = prepareDuckDBTempDir(dsn, log.Printf)
	case "pgx":
		if strings.TrimSpace(config.DBConn) != "" {
			dsn = config.DBConn
		} else {
			dsn = fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=%s",
				config.DBUser, config.DBPass, config.DBHost, config.DBPort, config.DBName, config.PGSSLMode)
		}
	case "clickhouse":
		dsn = ClickHouseDSNFromConfig(config)
	default:
		return nil, fmt.Errorf("unsupported database type: %s", config.DBType)
	}

	// DuckDB can take noticeable time to open large files before PingContext even
	// runs. We start progress logging before sql.Open so operators see immediate
	// feedback instead of a blank terminal. A dedicated context keeps the
	// goroutine cancelable without reaching for mutexes, sticking to the Go
	// proverb "Don't communicate by sharing memory; share memory by communicating".
	var (
		progressStop   func()
		progressCancel context.CancelFunc
	)
	if driverName == "duckdb" {
		var progressCtx context.Context
		progressCtx, progressCancel = context.WithCancel(context.Background())
		progressStop = startDuckDBStartupProgress(progressCtx, dsn, log.Printf)
	}

	db, err := sql.Open(driverName, dsn)
	if err != nil {
		if progressCancel != nil {
			progressCancel()
		}
		if progressStop != nil {
			progressStop()
		}
		return nil, fmt.Errorf("error opening the database: %v", err)
	}

	// === CRITICAL: tune single-user engines so imports and UI reads can coexist ===
	switch driverName {
	case "sqlite", "chai":
		// Allow a handful of concurrent readers while keeping writes funnelled through
		// WAL so imports stay ahead of UI polls. Multiple connections avoid a single
		// blocked query from stalling the importer, following "A little copying is"
		// "better than a little dependency" by leaning on SQLite's own lock manager
		// instead of layering mutexes in Go.
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(4)
		// Never recycle the pooled connections (keeps them stable for the whole process).
		db.SetConnMaxLifetime(0)
		// Tuning WAL/synchronous/busy_timeout keeps inserts fast enough for realtime uploads.
		if applySQLitePragmas {
			tuneCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if err := tuneSQLiteLikeConnection(tuneCtx, db, log.Printf); err != nil {
				log.Printf("sqlite tuning skipped: %v", err)
			}
			cancel()
		} else {
			log.Printf("sqlite tuning skipped: driver %s manages pragmas itself", driverName)
		}
	case "duckdb":
		// DuckDB performs all writes through a single transaction log and does not
		// currently benefit from multiple concurrent writers.  We cap it to one
		// connection so realtime refreshes avoid unique-key races while staying in
		// line with "Clear is better than clever".
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		db.SetConnMaxLifetime(0)
		tuneCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		tuneCfg := duckDBTuneConfig{memoryLimit: duckMemoryLimit, tempDirectory: duckTempDir}
		if err := tuneDuckDBConnection(tuneCtx, db, log.Printf, tuneCfg); err != nil {
			log.Printf("duckdb tuning skipped: %v", err)
		}
		cancel()
	case "pgx":
		// Pool size is chosen after Ping, once we know if the session is read-only.
		// Connection lifetime: recycle after 5 minutes to handle server-side changes.
		db.SetConnMaxLifetime(5 * time.Minute)
		// Idle timeout: return connections to pool after 2 minutes of inactivity.
		db.SetConnMaxIdleTime(2 * time.Minute)
	case "clickhouse":
		// ClickHouse benefits from parallel connections for concurrent queries.
		// Configure pool for efficient handling of simultaneous map tile requests.
		maxConns := runtime.NumCPU() * 4
		if maxConns < 16 {
			maxConns = 16
		}
		db.SetMaxOpenConns(maxConns)
		db.SetMaxIdleConns(maxConns)
		db.SetConnMaxLifetime(5 * time.Minute)
		db.SetConnMaxIdleTime(2 * time.Minute)
		log.Printf("ClickHouse connection pool tuned: MaxOpenConns=%d (4×%d CPU cores)", maxConns, runtime.NumCPU())
	}

	// Cheap liveness probe with timeout so we don't hang at startup
	// DuckDB can spend noticeable time replaying its log when the file is large,
	// so we extend the timeout and emit periodic progress derived from process
	// read counters. The reporting goroutine stays channel-driven to avoid any
	// locking while still giving operators visibility into startup momentum.
	var pingTimeout = 2 * time.Second
	if driverName == "duckdb" {
		pingTimeout = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		if progressCancel != nil {
			progressCancel()
		}
		if progressStop != nil {
			progressStop()
		}
		_ = db.Close()
		return nil, fmt.Errorf("error connecting to the database: %v", err)
	}
	if progressCancel != nil {
		progressCancel()
	}
	if progressStop != nil {
		progressStop()
	}

	// A read-only development session must not open the live server's full pool.
	// The check runs after Ping because transaction_read_only is a property of
	// the connected role, not only of the DSN.
	var readOnly bool
	if driverName == "pgx" {
		readOnly = postgresSessionReadOnly(db)
		maxConns := runtime.NumCPU() * 4
		if maxConns < 16 {
			maxConns = 16
		}
		if readOnly {
			// Keep the read-only pool small on a shared live database, while
			// leaving room for 3 concurrent tile renders plus 1 uncontended
			// connection for sub-millisecond probes, date spans, and watermark checks.
			maxConns = 4
			log.Printf("PostgreSQL session is read-only; MaxOpenConns=%d", maxConns)
		} else {
			log.Printf("PostgreSQL connection pool tuned: MaxOpenConns=%d (4×%d CPU cores), idle_timeout=2m, lifetime=5m", maxConns, runtime.NumCPU())
		}
		db.SetMaxOpenConns(maxConns)
		db.SetMaxIdleConns(maxConns)
	}

	log.Printf("Using database driver: %s with DSN: %s", driverName, redactDSN(dsn))

	// Bootstrap ID generator from the highest ID across tables so each row
	// receives a unique primary key. We query both markers and realtime data
	// because the generator is shared. Errors are ignored to keep startup
	// robust even when tables are missing.
	var (
		maxMarkers  sql.NullInt64
		maxRealtime sql.NullInt64
	)
	_ = db.QueryRow(`SELECT MAX(id) FROM markers`).Scan(&maxMarkers)
	_ = db.QueryRow(`SELECT MAX(id) FROM realtime_measurements`).Scan(&maxRealtime)
	initialID := int64(1)
	if maxMarkers.Valid && maxMarkers.Int64 >= initialID {
		initialID = maxMarkers.Int64 + 1
	}
	if maxRealtime.Valid && maxRealtime.Int64 >= initialID {
		initialID = maxRealtime.Int64 + 1
	}
	idChannel := startIDGenerator(initialID)

	var pipeline *serializedPipeline
	if driverName == "duckdb" || driverName == "sqlite" || driverName == "chai" {
		// Single-writer engines benefit from a serialized pipeline so realtime uploads,
		// archive imports, and UI reads can time-share the connection without tripping
		// over unique constraints. Channels keep the coordination honest and avoid
		// mutexes, leaning into Go's concurrency primitives.
		pipeline = startSerializedPipeline(db)
	}

	databaseInstance := &Database{
		DB:          db,
		idGenerator: idChannel,
		Driver:      driverName,
		pipeline:    pipeline,
		duckTempDir: duckTempDir,
		duckCleanup: duckCleanup,
		ReadOnly:    readOnly,
	}

	if driverName == "duckdb" {
		// DuckDB benefits from an automatic post-import maintenance pass so startup stays fast even after
		// multi-gigabyte TGZ loads. We keep the worker channel-local to avoid shared mutable state.
		databaseInstance.upkeep = startDuckDBMaintenance(databaseInstance)
	}

	return databaseInstance, nil
}

// postgresSessionReadOnly reports whether this connection cannot write.
// PostgreSQL answers "on" when the DSN sets default_transaction_read_only or
// the role itself is read-only. A failed check stays false so a normal server
// still initializes its schema.
func postgresSessionReadOnly(db *sql.DB) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var value string
	if err := db.QueryRowContext(ctx, "SHOW transaction_read_only").Scan(&value); err != nil {
		log.Printf("transaction_read_only check skipped: %v", err)
		return false
	}
	return strings.EqualFold(strings.TrimSpace(value), "on")
}

// startDuckDBStartupProgress logs periodic startup telemetry while DuckDB opens a
// large file. We approximate progress using process read counters versus the file
// size. The loop runs off a channel-friendly select so the goroutine stays easy to
// reason about and can exit cleanly when the caller cancels the context or signals
// completion via the returned stop function.
func startDuckDBStartupProgress(ctx context.Context, dsn string, logf func(string, ...any)) func() {
	if logf == nil {
		logf = log.Printf
	}

	done := make(chan struct{})
	go func() {
		dbPath := duckDBFilePath(dsn)
		totalSize := duckDBFileSize(dbPath)
		startIO := processReadBytes()
		start := time.Now()

		// Emit an immediate line so operators know progress tracking is active.
		logf("DuckDB startup: monitoring %s (%s)", dbPath, formatBytes(totalSize))

		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				logf("DuckDB startup progress stopped after %s: %v", time.Since(start).Truncate(time.Millisecond), ctx.Err())
				return
			case <-ticker.C:
				currentIO := processReadBytes()
				consumed := currentIO - startIO
				if consumed < 0 {
					consumed = 0
				}

				percent := 0.0
				if totalSize > 0 && consumed > 0 {
					percent = math.Min(100, (float64(consumed)/float64(totalSize))*100)
				}

				etaText := ""
				if percent > 0 {
					remaining := time.Duration(float64(time.Since(start)) * (100 - percent) / percent)
					etaText = fmt.Sprintf(", ETA ~%s", remaining.Truncate(time.Second))
				}

				logf("DuckDB startup: approx %.1f%% read (%s/%s), elapsed=%s%s", percent, formatBytes(consumed), formatBytes(totalSize), time.Since(start).Truncate(time.Second), etaText)
			}
		}
	}()

	return func() {
		select {
		case <-done:
			// already closed
		default:
			close(done)
		}
	}
}

// duckDBFilePath derives a filesystem path from the DSN so we can report size
// and progress. DuckDB DSNs are simple file names with optional query strings,
// so trimming parameters keeps the log concise while resolving relative paths
// for clarity.
func duckDBFilePath(dsn string) string {
	cleaned := strings.TrimSpace(dsn)
	if cleaned == "" {
		return ""
	}

	if idx := strings.Index(cleaned, "?"); idx >= 0 {
		cleaned = cleaned[:idx]
	}

	if abs, err := filepath.Abs(cleaned); err == nil {
		return abs
	}
	return cleaned
}

// duckDBFileSize returns the file size or zero when unavailable. Keeping this
// small helper separate keeps the progress loop tidy and makes it easy to extend
// with additional diagnostics later without touching the goroutine.
func duckDBFileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// processReadBytes inspects /proc/self/io to estimate how much data the process
// has read so far. It falls back to zero on non-Linux systems or when the file is
// missing so startup still proceeds without extra dependencies or locks.
func processReadBytes() int64 {
	f, err := os.Open("/proc/self/io")
	if err != nil {
		return 0
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "read_bytes:") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}

		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		return value
	}

	return 0
}

// formatBytes renders bytes into a human-friendly string without pulling in
// external dependencies. This keeps log lines readable while following "A little
// copying is better than a little dependency".
func formatBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%dB", n)
	}

	units := []string{"KB", "MB", "GB", "TB"}
	value := float64(n)
	for _, unit := range units {
		value /= 1024
		if value < 1024 {
			return fmt.Sprintf("%.1f%s", value, unit)
		}
	}

	return fmt.Sprintf("%.1fPB", value/1024)
}

// duckDBTuneConfig carries runtime knobs that must be applied early so DuckDB stays within
// resource budgets. Using a struct keeps the call sites readable while letting us extend
// settings without threading more parameters through the stack.
type duckDBTuneConfig struct {
	memoryLimit   string
	tempDirectory string
}

// deriveDuckDBMemoryLimit clamps DuckDB to 20% of the host's memory so huge tables do not
// evict the kernel page cache. We parse /proc/meminfo to avoid new dependencies and log the
// decision to honour the proverb "Clear is better than clever" for operators watching
// startup output.
func deriveDuckDBMemoryLimit(logf func(string, ...any)) string {
	if logf == nil {
		logf = log.Printf
	}

	total := detectTotalMemoryBytes()
	if total <= 0 {
		logf("duckdb memory limit skipped: unable to detect system memory")
		return ""
	}

	limit := total / 5
	const floor = int64(256 * 1024 * 1024)
	if limit < floor {
		limit = floor
	}

	logf("duckdb memory limit set to %s (20%% of %s)", formatBytes(limit), formatBytes(total))
	return formatDuckDBMemoryLimit(limit)
}

// detectTotalMemoryBytes reads the host's reported memory on Linux systems. We stick to a
// tiny scanner instead of extra packages to keep the binary lean and easy to audit.
func detectTotalMemoryBytes() int64 {
	file, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}

		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0
		}

		// MemTotal is reported in kB.
		return value * 1024
	}

	return 0
}

// formatDuckDBMemoryLimit renders the byte value into the unit notation DuckDB expects.
// Keeping the conversion tiny avoids importing extra formatters while staying explicit.
func formatDuckDBMemoryLimit(bytes int64) string {
	if bytes <= 0 {
		return ""
	}

	mb := bytes / (1024 * 1024)
	if mb < 1 {
		mb = 1
	}

	return fmt.Sprintf("%dMB", mb)
}

// prepareDuckDBTempDir anchors DuckDB's temp directory beside the database file so large
// sorts spill to the same filesystem. We create and clean the directory eagerly to honour
// the proverb "A little copying is better than a little dependency" while keeping resource
// ownership obvious.
func prepareDuckDBTempDir(dsn string, logf func(string, ...any)) (string, func() error) {
	if logf == nil {
		logf = log.Printf
	}

	basePath := duckDBFilePath(dsn)
	if strings.TrimSpace(basePath) == "" {
		return "", nil
	}

	parent := filepath.Dir(basePath)
	tmp := filepath.Join(parent, "tmp")
	if err := os.RemoveAll(tmp); err != nil {
		logf("duckdb temp directory pre-clean failed: %v", err)
	}

	if err := os.MkdirAll(tmp, 0o755); err != nil {
		logf("duckdb temp directory creation failed: %v", err)
		return "", nil
	}

	logf("duckdb temp spill directory ready: %s", tmp)
	return tmp, func() error {
		return os.RemoveAll(tmp)
	}
}

// tuneSQLiteLikeConnection applies WAL/synchronous/busy pragmas for SQLite-like engines.
// We keep the steps portable and run them through a small channel pipeline so the
// work happens outside the caller goroutine, following "Don't communicate by sharing
// memory; share memory by communicating".
func tuneSQLiteLikeConnection(ctx context.Context, db *sql.DB, logf func(string, ...any)) error {
	type pragma struct {
		label     string
		query     string
		expectRow bool
	}

	steps := []pragma{
		{label: "journal_mode", query: "PRAGMA journal_mode=WAL;", expectRow: true},
		{label: "synchronous", query: "PRAGMA synchronous=NORMAL;"},
		{label: "temp_store", query: "PRAGMA temp_store=MEMORY;"},
		{label: "cache_size", query: "PRAGMA cache_size=-20000;"},
		{label: "busy_timeout", query: "PRAGMA busy_timeout=5000;"},
	}

	jobs := make(chan pragma)
	errs := make(chan error, 1)

	go func() {
		defer close(errs)
		for step := range jobs {
			select {
			case <-ctx.Done():
				errs <- ctx.Err()
				return
			default:
			}

			if step.expectRow {
				var mode string
				if err := db.QueryRowContext(ctx, step.query).Scan(&mode); err != nil {
					errs <- fmt.Errorf("apply %s: %w", step.label, err)
					return
				}
				logf("SQLite tuning %s -> %s", step.label, mode)
				continue
			}

			if _, err := db.ExecContext(ctx, step.query); err != nil {
				errs <- fmt.Errorf("apply %s: %w", step.label, err)
				return
			}
			logf("SQLite tuning %s applied", step.label)
		}
		errs <- nil
	}()

	go func() {
		defer close(jobs)
		for _, step := range steps {
			jobs <- step
		}
	}()

	if err := <-errs; err != nil {
		return err
	}
	return nil
}

// tuneDuckDBConnection applies light-weight pragmas that keep imports CPU-bound rather than
// pausing on checkpoints. We keep the steps portable by driving them through channels so the
// caller remains responsive, and we only touch settings DuckDB documents as safe at runtime.
func tuneDuckDBConnection(ctx context.Context, db *sql.DB, logf func(string, ...any), cfg duckDBTuneConfig) error {
	// Use available CPUs for vectorised operations; defaults can be conservative inside containers.
	threads := runtime.NumCPU()
	if threads < 1 {
		threads = 1
	}

	type pragma struct {
		label string
		query string
	}

	steps := []pragma{
		{label: "threads", query: fmt.Sprintf("PRAGMA threads=%d;", threads)},
		// DuckDB checkpoints can stall long-running imports. Raising the threshold lets the bulk
		// transaction flush once at commit time instead of pausing mid-stream.
		{label: "checkpoint_threshold", query: "PRAGMA checkpoint_threshold='1GB';"},
	}

	if strings.TrimSpace(cfg.memoryLimit) != "" {
		steps = append(steps, pragma{label: "memory_limit", query: fmt.Sprintf("PRAGMA memory_limit='%s';", cfg.memoryLimit)})
	}

	if strings.TrimSpace(cfg.tempDirectory) != "" {
		steps = append(steps, pragma{label: "temp_directory", query: fmt.Sprintf("PRAGMA temp_directory='%s';", cfg.tempDirectory)})
	}

	jobs := make(chan pragma)
	errs := make(chan error, 1)

	go func() {
		defer close(errs)
		for step := range jobs {
			select {
			case <-ctx.Done():
				errs <- ctx.Err()
				return
			default:
			}

			if _, err := db.ExecContext(ctx, step.query); err != nil {
				errs <- fmt.Errorf("apply %s: %w", step.label, err)
				return
			}
			logf("DuckDB tuning %s applied", step.label)
		}
		errs <- nil
	}()

	go func() {
		defer close(jobs)
		for _, step := range steps {
			jobs <- step
		}
	}()

	if err := <-errs; err != nil {
		return err
	}
	return nil
}

// runDuckDBMaintenance applies the same optimize/checkpoint/vacuum cycle we recommended in
// docs so heavy imports leave the file compacted for the next startup. We keep it sequential
// and routed through the serialized connection to avoid overlapping maintenance with reader
// traffic.
func runDuckDBMaintenance(ctx context.Context, db *sql.DB, logf func(string, ...any)) error {
	if logf == nil {
		logf = log.Printf
	}

	type step struct {
		label string
		query string
	}

	steps := []step{
		{label: "optimize", query: "PRAGMA optimize;"},
		{label: "checkpoint", query: "CHECKPOINT;"},
		{label: "vacuum", query: "VACUUM;"},
	}

	for _, st := range steps {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		started := time.Now()
		if _, err := db.ExecContext(ctx, st.query); err != nil {
			return fmt.Errorf("duckdb %s: %w", st.label, err)
		}
		logf("DuckDB maintenance %s finished in %s", st.label, time.Since(started).Truncate(time.Second))
	}

	return nil
}

// EnsureIndexesAsync builds non-critical indexes in background, politely.
// - No pinned connections (important for sqlite/chai with MaxOpenConns(1)).
// - No pre-checks: just CREATE INDEX IF NOT EXISTS.
// - Retries with exponential backoff on "database is locked"/"SQLITE_BUSY".
func (db *Database) EnsureIndexesAsync(ctx context.Context, cfg Config, logf func(string, ...any)) {
	type idx struct{ name, sql string }

	indexes := desiredIndexesPortable(cfg.DBType)
	if len(indexes) == 0 {
		return
	}

	// single worker: avoids DDL self-contention and keeps app responsive
	worker := func() {
		logf("⏳ background index build scheduled (engine=%s). Listeners are up; pages may be slower until indexes are ready.", cfg.DBType)

		if err := db.backfillTracksTable(ctx, cfg.DBType); err != nil {
			logf("❌ track registry backfill failed: %v", err)
		} else {
			logf("✅ track registry ready for fast pagination")
		}

		for _, it := range indexes {
			start := time.Now()
			logf("▶️  start index %s", it.name)

			// polite retry loop for SQLite/Chai "busy"/locks; portable for others too
			backoff := 50 * time.Millisecond
			for {
				// respect outer context: if cancelled — stop gracefully
				select {
				case <-ctx.Done():
					logf("⏹️  stop index builder due to context cancel: %v", ctx.Err())
					return
				default:
				}

				_, err := db.DB.ExecContext(ctx, it.sql)
				if err == nil {
					logf("✅ index %s ready in %s", it.name, time.Since(start).Truncate(time.Millisecond))
					break
				}

				msg := strings.ToLower(err.Error())
				// treat "already exists" style as success (race, or double run)
				if strings.Contains(msg, "already exists") ||
					strings.Contains(msg, "duplicate key value") ||
					strings.Contains(msg, "sqlstate 23505") {
					logf("⏭️  index %s appears to exist. continue.", it.name)
					break
				}

				// busy/locked → backoff and retry
				if strings.Contains(msg, "database is locked") ||
					strings.Contains(msg, "sqlite_busy") ||
					strings.Contains(msg, "resource busy") ||
					strings.Contains(msg, "locked") {
					// cap backoff to 1s, keep it gentle to not starve uploads
					time.Sleep(backoff)
					if backoff < time.Second {
						backoff *= 2
						if backoff > time.Second {
							backoff = time.Second
						}
					}
					continue
				}

				// other errors: log and continue with next index
				logf("❌ index %s failed after %s: %v", it.name, time.Since(start).Truncate(time.Millisecond), err)
				break
			}
		}
	}

	// run in background
	go worker()
}

// desiredIndexesPortable declares the set of indexes we want to have for each engine.
// Keep definitions portable where possible. PostgreSQL can build indexes
// concurrently because the worker executes each statement outside a transaction.
func desiredIndexesPortable(dbType string) []struct{ name, sql string } {
	low := strings.ToLower(dbType)
	switch low {

	case "pgx":
		// PostgreSQL: primary composite indexes that accelerate map/bounds queries.
		return []struct{ name, sql string }{
			// 1) Composite first — biggest wins for rendering/bounds
			{"idx_markers_zoom_bounds",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_bounds ON markers (zoom, lat, lon)`},
			{"idx_markers_trackid_zoom_bounds",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_zoom_bounds ON markers (trackID, zoom, lat, lon)`},
			// Include speed for one-pass range plans
			{"idx_markers_zoom_bounds_speed",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_bounds_speed ON markers (zoom, lat, lon, speed)`},
			// Probe for duplicates detection/identity by lat/lon/date/doseRate
			{"idx_markers_identity_probe",
				`CREATE INDEX IF NOT EXISTS idx_markers_identity_probe ON markers (lat, lon, date, doseRate)`},
			// 2) Selective singles
			{"idx_markers_trackid",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid ON markers (trackID)`},
			// Date-first variant accelerates archive/year pagination that filters primarily by time.
			{"idx_markers_date_trackid",
				`CREATE INDEX IF NOT EXISTS idx_markers_date_trackid ON markers (date, trackID)`},
			{"idx_markers_date_trackid_id",
				`CREATE INDEX IF NOT EXISTS idx_markers_date_trackid_id ON markers (date, trackID, id)`},
			// Dedicated date helpers keep slider filtering responsive even with WAL on.
			{"idx_markers_trackid_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_date ON markers (trackID, date)`},
			{"idx_markers_trackid_id",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_id ON markers (trackID, id)`},
			{"idx_markers_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_date ON markers (date)`},
			{"idx_markers_zoom_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_date ON markers (zoom, date)`},
			{"idx_markers_airborne",
				`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_markers_airborne ON markers (id) WHERE airborne`},
			{"idx_markers_speed",
				`CREATE INDEX IF NOT EXISTS idx_markers_speed ON markers (speed)`},
			{"idx_tracks_trackid",
				`CREATE INDEX IF NOT EXISTS idx_tracks_trackid ON tracks (trackID)`},
			// Realtime history: keep per-device scans and bounds responsive.
			{"idx_realtime_device_fetched",
				`CREATE INDEX IF NOT EXISTS idx_realtime_device_fetched ON realtime_measurements (device_id, fetched_at)`},
			// Descending variant keeps ORDER BY device_id, fetched_at DESC plans from falling back to incremental sorts
			// when lat/lon filters are broad. Most engines accept the SQL standard DESC clause, so we mirror it across
			// drivers to keep performance predictable while staying portable.
			{"idx_realtime_device_fetched_desc",
				`CREATE INDEX IF NOT EXISTS idx_realtime_device_fetched_desc ON realtime_measurements (device_id, fetched_at DESC)`},
			{"idx_realtime_bounds",
				`CREATE INDEX IF NOT EXISTS idx_realtime_bounds ON realtime_measurements (lat, lon, fetched_at)`},
			// GetLatestRealtimeByBounds filters by measurement time even at world zoom.
			// Keep sensor writes flowing while indexing existing history.
			{"idx_realtime_measured_at",
				`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_realtime_measured_at ON realtime_measurements (measured_at)`},
		}

	case "duckdb":
		// DuckDB: same useful composite/single indexes as for PostgreSQL.
		// Do NOT create an extra UNIQUE index — we already have table-level UNIQUE constraint in schema.
		return []struct{ name, sql string }{
			{"idx_markers_zoom_bounds",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_bounds ON markers (zoom, lat, lon)`},
			{"idx_markers_trackid_zoom_bounds",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_zoom_bounds ON markers (trackID, zoom, lat, lon)`},
			{"idx_markers_zoom_bounds_speed",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_bounds_speed ON markers (zoom, lat, lon, speed)`},
			{"idx_markers_identity_probe",
				`CREATE INDEX IF NOT EXISTS idx_markers_identity_probe ON markers (lat, lon, date, doseRate)`},
			{"idx_markers_trackid",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid ON markers (trackID)`},
			// Date-first variant accelerates archive/year pagination that filters primarily by time.
			{"idx_markers_date_trackid",
				`CREATE INDEX IF NOT EXISTS idx_markers_date_trackid ON markers (date, trackID)`},
			{"idx_markers_date_trackid_id",
				`CREATE INDEX IF NOT EXISTS idx_markers_date_trackid_id ON markers (date, trackID, id)`},
			// Dedicated date helpers keep slider filtering responsive even with WAL on.
			{"idx_markers_trackid_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_date ON markers (trackID, date)`},
			{"idx_markers_trackid_id",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_id ON markers (trackID, id)`},
			{"idx_markers_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_date ON markers (date)`},
			{"idx_markers_zoom_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_date ON markers (zoom, date)`},
			{"idx_markers_speed",
				`CREATE INDEX IF NOT EXISTS idx_markers_speed ON markers (speed)`},
			{"idx_tracks_trackid",
				`CREATE INDEX IF NOT EXISTS idx_tracks_trackid ON tracks (trackID)`},
			// Realtime history: keep per-device scans and bounds responsive.
			{"idx_realtime_device_fetched",
				`CREATE INDEX IF NOT EXISTS idx_realtime_device_fetched ON realtime_measurements (device_id, fetched_at)`},
			// Keep the descending helper for engines that support SQL-standard direction so ORDER BY fetched_at DESC can
			// reuse the index instead of resorting. DuckDB accepts the syntax and benefits from it.
			{"idx_realtime_device_fetched_desc",
				`CREATE INDEX IF NOT EXISTS idx_realtime_device_fetched_desc ON realtime_measurements (device_id, fetched_at DESC)`},
			{"idx_realtime_bounds",
				`CREATE INDEX IF NOT EXISTS idx_realtime_bounds ON realtime_measurements (lat, lon, fetched_at)`},
		}

	case "sqlite", "chai":
		// SQLite/Chai: keep a UNIQUE index (no table-level UNIQUE constraint there).
		return []struct{ name, sql string }{
			{"idx_markers_unique",
				`CREATE UNIQUE INDEX IF NOT EXISTS idx_markers_unique ON markers (doseRate, date, lon, lat, countRate, zoom, speed, trackID)`},
			{"idx_markers_zoom_bounds",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_bounds ON markers (zoom, lat, lon)`},
			{"idx_markers_trackid_zoom_bounds",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_zoom_bounds ON markers (trackID, zoom, lat, lon)`},
			{"idx_markers_zoom_bounds_speed",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_bounds_speed ON markers (zoom, lat, lon, speed)`},
			{"idx_markers_identity_probe",
				`CREATE INDEX IF NOT EXISTS idx_markers_identity_probe ON markers (lat, lon, date, doseRate)`},
			{"idx_markers_trackid",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid ON markers (trackID)`},
			// Date-first variant accelerates archive/year pagination that filters primarily by time.
			{"idx_markers_date_trackid",
				`CREATE INDEX IF NOT EXISTS idx_markers_date_trackid ON markers (date, trackID)`},
			{"idx_markers_date_trackid_id",
				`CREATE INDEX IF NOT EXISTS idx_markers_date_trackid_id ON markers (date, trackID, id)`},
			// Dedicated date helpers keep slider filtering responsive even with WAL on.
			{"idx_markers_trackid_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_date ON markers (trackID, date)`},
			{"idx_markers_trackid_id",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_id ON markers (trackID, id)`},
			{"idx_markers_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_date ON markers (date)`},
			{"idx_markers_zoom_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_date ON markers (zoom, date)`},
			{"idx_markers_speed",
				`CREATE INDEX IF NOT EXISTS idx_markers_speed ON markers (speed)`},
			{"idx_tracks_trackid",
				`CREATE INDEX IF NOT EXISTS idx_tracks_trackid ON tracks (trackID)`},
			// Realtime history: keep per-device scans and bounds responsive.
			{"idx_realtime_device_fetched",
				`CREATE INDEX IF NOT EXISTS idx_realtime_device_fetched ON realtime_measurements (device_id, fetched_at)`},
			// Directional helper keeps DESC ordering cheap for engines that honour the clause (SQLite/Chai accept it and
			// benefit from predictable plans; other engines that ignore direction will still create a usable index).
			{"idx_realtime_device_fetched_desc",
				`CREATE INDEX IF NOT EXISTS idx_realtime_device_fetched_desc ON realtime_measurements (device_id, fetched_at DESC)`},
			{"idx_realtime_bounds",
				`CREATE INDEX IF NOT EXISTS idx_realtime_bounds ON realtime_measurements (lat, lon, fetched_at)`},
		}

	case "clickhouse":
		// MergeTree handles ordering internally; explicit secondary indexes are unnecessary here.
		return nil

	default:
		// Fallback: behave like SQLite/Chai (portable everywhere that supports IF NOT EXISTS).
		return []struct{ name, sql string }{
			{"idx_markers_unique",
				`CREATE UNIQUE INDEX IF NOT EXISTS idx_markers_unique ON markers (doseRate, date, lon, lat, countRate, zoom, speed, trackID)`},
			{"idx_markers_zoom_bounds",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_bounds ON markers (zoom, lat, lon)`},
			{"idx_markers_trackid_zoom_bounds",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_zoom_bounds ON markers (trackID, zoom, lat, lon)`},
			{"idx_markers_zoom_bounds_speed",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_bounds_speed ON markers (zoom, lat, lon, speed)`},
			{"idx_markers_identity_probe",
				`CREATE INDEX IF NOT EXISTS idx_markers_identity_probe ON markers (lat, lon, date, doseRate)`},
			{"idx_markers_trackid",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid ON markers (trackID)`},
			// Date-first variant accelerates archive/year pagination that filters primarily by time.
			{"idx_markers_date_trackid",
				`CREATE INDEX IF NOT EXISTS idx_markers_date_trackid ON markers (date, trackID)`},
			{"idx_markers_date_trackid_id",
				`CREATE INDEX IF NOT EXISTS idx_markers_date_trackid_id ON markers (date, trackID, id)`},
			// Dedicated date helpers keep slider filtering responsive even with WAL on.
			{"idx_markers_trackid_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_date ON markers (trackID, date)`},
			{"idx_markers_trackid_id",
				`CREATE INDEX IF NOT EXISTS idx_markers_trackid_id ON markers (trackID, id)`},
			{"idx_markers_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_date ON markers (date)`},
			{"idx_markers_zoom_date",
				`CREATE INDEX IF NOT EXISTS idx_markers_zoom_date ON markers (zoom, date)`},
			{"idx_markers_speed",
				`CREATE INDEX IF NOT EXISTS idx_markers_speed ON markers (speed)`},
			// Realtime history: keep per-device scans and bounds responsive.
			{"idx_realtime_device_fetched",
				`CREATE INDEX IF NOT EXISTS idx_realtime_device_fetched ON realtime_measurements (device_id, fetched_at)`},
			// Directional helper keeps DESC ordering cheap for engines that honour the clause (SQLite/Chai accept it and
			// benefit from predictable plans; other engines that ignore direction will still create a usable index).
			{"idx_realtime_device_fetched_desc",
				`CREATE INDEX IF NOT EXISTS idx_realtime_device_fetched_desc ON realtime_measurements (device_id, fetched_at DESC)`},
			{"idx_realtime_bounds",
				`CREATE INDEX IF NOT EXISTS idx_realtime_bounds ON realtime_measurements (lat, lon, fetched_at)`},
		}
	}
}

// indexExistsPortable checks index presence using portable catalog queries.
// We keep it engine-specific but simple, and do this at app level (= not
// relying on engine-specific CREATE options).
func (db *Database) indexExistsPortable(ctx context.Context, dbType, indexName string) (bool, error) {
	switch strings.ToLower(dbType) {
	case "pgx":
		// Look for an index with this name in any schema on search_path.
		// pg_class.relkind = 'i' means "index".
		const q = `
SELECT 1
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'i'
  AND c.relname = $1
  AND n.nspname = ANY (current_schemas(true))
LIMIT 1`
		var one int
		err := db.DB.QueryRowContext(ctx, q, indexName).Scan(&one)
		if err == sql.ErrNoRows {
			return false, nil
		}
		return err == nil, err

	case "sqlite", "chai":
		// Standard SQLite catalog
		const q = `SELECT name FROM sqlite_master WHERE type='index' AND name=? LIMIT 1`
		var name string
		err := db.DB.QueryRowContext(ctx, q, indexName).Scan(&name)
		if err == sql.ErrNoRows {
			return false, nil
		}
		return err == nil, err

	default:
		// Unknown engine: assume not exists to try creation;
		// caller will catch "already exists" text if any.
		return false, nil
	}
}

// InitSchema creates minimal required schema synchronously so that
// the app can accept traffic immediately. Heavy indexes are built later
// by EnsureIndexesAsync in background.
func (db *Database) InitSchema(cfg Config) error {
	var (
		schema     string
		statements []string
	)

	switch strings.ToLower(cfg.DBType) {
	case "pgx":
		// PostgreSQL — standard types, named UNIQUE to target by ON CONFLICT
		schema = `
CREATE TABLE IF NOT EXISTS markers (
  id          BIGSERIAL PRIMARY KEY,
  doseRate    DOUBLE PRECISION,
  date        BIGINT,
  lon         DOUBLE PRECISION,
  lat         DOUBLE PRECISION,
  countRate   DOUBLE PRECISION,
  zoom        INTEGER,
  speed       DOUBLE PRECISION,
  trackID     TEXT,
  altitude    DOUBLE PRECISION,
  detector    TEXT,
  radiation   TEXT,
  temperature DOUBLE PRECISION,
  humidity    DOUBLE PRECISION,
  device_id   TEXT,
  transport   TEXT,
  device_name TEXT,
  tube        TEXT,
  country     TEXT,
  has_spectrum BOOLEAN DEFAULT FALSE,
  geom        GEOMETRY(POINT, 4326),
  CONSTRAINT markers_unique UNIQUE (doseRate,date,lon,lat,countRate,zoom,speed,trackID)
);

-- Create PostGIS spatial index for optimal spatial query performance
CREATE INDEX IF NOT EXISTS idx_markers_geom_gist ON markers USING GIST(geom);

-- Create function to automatically update geom column when lat/lon changes
CREATE OR REPLACE FUNCTION update_marker_geom()
RETURNS TRIGGER AS $$
BEGIN
  IF NEW.lat IS NOT NULL AND NEW.lon IS NOT NULL THEN
    NEW.geom := ST_SetSRID(ST_MakePoint(NEW.lon, NEW.lat), 4326);
  ELSE
    NEW.geom := NULL;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- Create trigger to automatically populate geom column
DROP TRIGGER IF EXISTS trigger_update_marker_geom ON markers;
CREATE TRIGGER trigger_update_marker_geom
  BEFORE INSERT OR UPDATE OF lat, lon ON markers
  FOR EACH ROW
  EXECUTE FUNCTION update_marker_geom();

CREATE TABLE IF NOT EXISTS tracks (
  trackID     TEXT PRIMARY KEY
);

CREATE TABLE IF NOT EXISTS realtime_measurements (
  id          BIGSERIAL PRIMARY KEY,
  device_id   TEXT,
  transport   TEXT,
  device_name TEXT,
  tube        TEXT,
  country     TEXT,
  value       DOUBLE PRECISION,
  unit        TEXT,
  lat         DOUBLE PRECISION,
  lon         DOUBLE PRECISION,
  measured_at BIGINT,
  fetched_at  BIGINT,
  extra       TEXT,
  CONSTRAINT realtime_unique UNIQUE (device_id,measured_at)
);

CREATE TABLE IF NOT EXISTS short_links (
  id         BIGSERIAL PRIMARY KEY,
  code       TEXT UNIQUE NOT NULL,
  target     TEXT UNIQUE NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_short_links_target_lookup
  ON short_links (target);
CREATE INDEX IF NOT EXISTS idx_short_links_created
  ON short_links (created_at);

CREATE TABLE IF NOT EXISTS spectra (
  id              BIGSERIAL PRIMARY KEY,
  marker_id       BIGINT NOT NULL REFERENCES markers(id) ON DELETE CASCADE,
  channels        TEXT,
  channel_count   INTEGER DEFAULT 1024,
  energy_min_kev  DOUBLE PRECISION,
  energy_max_kev  DOUBLE PRECISION,
  live_time_sec   DOUBLE PRECISION,
  real_time_sec   DOUBLE PRECISION,
  device_model    TEXT,
  calibration     TEXT,
  source_format   TEXT,
  filename        TEXT,
  raw_data        BYTEA,
  created_at      TIMESTAMPTZ DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_spectra_marker_id ON spectra(marker_id);

CREATE TABLE IF NOT EXISTS uploads (
  id              BIGSERIAL PRIMARY KEY,
  filename        TEXT NOT NULL,
  file_type       TEXT,
  track_id        TEXT,
  file_size       BIGINT,
  upload_ip       TEXT,
  created_at      TIMESTAMPTZ DEFAULT NOW(),
  recording_date  TIMESTAMPTZ,
  source          TEXT,
  source_id       TEXT,
  source_url      TEXT,
  user_id         TEXT,
  username        TEXT,
  internal_user_id TEXT,
  detector        TEXT,
  name            TEXT,
  notes           TEXT,
  comment         TEXT,
  safecast_import_id TEXT,
  submitted_to_safecast_at TIMESTAMPTZ,
  safecast_submit_error TEXT
);

CREATE INDEX IF NOT EXISTS idx_uploads_track_id ON uploads(track_id);
CREATE INDEX IF NOT EXISTS idx_uploads_created_at ON uploads(created_at);
CREATE INDEX IF NOT EXISTS idx_uploads_user_id ON uploads(user_id);
CREATE INDEX IF NOT EXISTS idx_uploads_username ON uploads(username);
CREATE INDEX IF NOT EXISTS idx_uploads_internal_user_id ON uploads(internal_user_id);

-- Authentication tables
CREATE TABLE IF NOT EXISTS users (
  id              BIGSERIAL PRIMARY KEY,
  email           TEXT UNIQUE NOT NULL,
  password_hash   TEXT NOT NULL,
  username        VARCHAR(50) UNIQUE,
  email_verified  BOOLEAN DEFAULT FALSE,
  created_at      TIMESTAMPTZ DEFAULT NOW(),
  updated_at      TIMESTAMPTZ DEFAULT NOW(),
  last_login_at   TIMESTAMPTZ,
  is_active       BOOLEAN DEFAULT TRUE,
  is_admin        BOOLEAN DEFAULT FALSE,
  external_id     TEXT,
  external_source TEXT,
  requires_password_setup BOOLEAN DEFAULT FALSE,
  api_key         TEXT,
  safecast_api_key TEXT,
  safecast_user_id TEXT
);

CREATE INDEX IF NOT EXISTS idx_users_email ON users(email);
CREATE INDEX IF NOT EXISTS idx_users_username ON users(username);
CREATE INDEX IF NOT EXISTS idx_users_external_id ON users(external_id);
CREATE INDEX IF NOT EXISTS idx_users_api_key ON users(api_key);

CREATE TABLE IF NOT EXISTS sessions (
  id           TEXT PRIMARY KEY,
  user_id      BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at   TIMESTAMPTZ DEFAULT NOW(),
  expires_at   TIMESTAMPTZ NOT NULL,
  ip_address   TEXT,
  user_agent   TEXT,
  last_activity_at TIMESTAMPTZ DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS password_reset_tokens (
  id         BIGSERIAL PRIMARY KEY,
  user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  token      TEXT UNIQUE NOT NULL,
  created_at TIMESTAMPTZ DEFAULT NOW(),
  expires_at TIMESTAMPTZ NOT NULL,
  used       BOOLEAN DEFAULT FALSE,
  used_at    TIMESTAMPTZ,
  ip_address TEXT
);

CREATE INDEX IF NOT EXISTS idx_password_reset_tokens_token ON password_reset_tokens(token);
CREATE INDEX IF NOT EXISTS idx_password_reset_tokens_user_id ON password_reset_tokens(user_id);

CREATE TABLE IF NOT EXISTS email_verification_tokens (
  id         BIGSERIAL PRIMARY KEY,
  user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  token      TEXT UNIQUE NOT NULL,
  created_at TIMESTAMPTZ DEFAULT NOW(),
  expires_at TIMESTAMPTZ NOT NULL,
  used       BOOLEAN DEFAULT FALSE,
  used_at    TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_email_verification_tokens_token ON email_verification_tokens(token);
CREATE INDEX IF NOT EXISTS idx_email_verification_tokens_user_id ON email_verification_tokens(user_id);

-- Translations table
CREATE TABLE IF NOT EXISTS translations (
  id              BIGSERIAL PRIMARY KEY,
  language_code   VARCHAR(10) NOT NULL,
  key             VARCHAR(255) NOT NULL,
  value           TEXT NOT NULL,
  updated_at      TIMESTAMPTZ DEFAULT NOW(),
  CONSTRAINT translations_unique UNIQUE (language_code, key)
);

CREATE INDEX IF NOT EXISTS idx_translations_lang ON translations(language_code);
CREATE INDEX IF NOT EXISTS idx_translations_key ON translations(key);

CREATE TABLE IF NOT EXISTS tour_steps (
  id BIGSERIAL PRIMARY KEY,
  step_key VARCHAR(64) NOT NULL UNIQUE,
  sort_order INTEGER NOT NULL,
  selector TEXT NOT NULL,
  center BOOLEAN NOT NULL DEFAULT FALSE,
  enabled BOOLEAN NOT NULL DEFAULT TRUE,
  require_login BOOLEAN,
  require_admin BOOLEAN,
  show_if_feature VARCHAR(64),
  viewport VARCHAR(16) NOT NULL DEFAULT 'any',
  first_time_only BOOLEAN NOT NULL DEFAULT FALSE,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  CONSTRAINT tour_steps_viewport_check CHECK (viewport IN ('any', 'desktop', 'mobile'))
);

CREATE INDEX IF NOT EXISTS idx_tour_steps_order ON tour_steps(sort_order);

CREATE TABLE IF NOT EXISTS ai_hints (
  id BIGSERIAL PRIMARY KEY,
  model VARCHAR(64) NOT NULL UNIQUE,
  display_name TEXT NOT NULL,
  capabilities JSONB NOT NULL DEFAULT '[]'::jsonb,
  system_prompt TEXT NOT NULL DEFAULT '',
  tools JSONB NOT NULL DEFAULT '{}'::jsonb,
  global_formatting_rules JSONB NOT NULL DEFAULT '{}'::jsonb,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  deleted_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_ai_hints_model ON ai_hints(model);
CREATE INDEX IF NOT EXISTS idx_ai_hints_deleted_at ON ai_hints(deleted_at);

CREATE TABLE IF NOT EXISTS ai_hints_history (
  id BIGSERIAL PRIMARY KEY,
  model VARCHAR(64) NOT NULL,
  snapshot JSONB NOT NULL,
  change_kind VARCHAR(32) NOT NULL,
  changed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ai_hints_history_model ON ai_hints_history(model);
CREATE INDEX IF NOT EXISTS idx_ai_hints_history_changed_at ON ai_hints_history(changed_at DESC);
`

	case "sqlite", "chai":
		// Portable SQLite/Chai side — explicit INTEGER PK
		schema = `
CREATE TABLE IF NOT EXISTS markers (
  id          INTEGER PRIMARY KEY,
  doseRate    REAL,
  date        BIGINT,
  lon         REAL,
  lat         REAL,
  countRate   REAL,
  zoom        INTEGER,
  speed       REAL,
  trackID     TEXT,
  altitude    REAL,
  detector    TEXT,
  radiation   TEXT,
  temperature REAL,
  humidity    REAL,
  device_id   TEXT,
  transport   TEXT,
  device_name TEXT,
  tube        TEXT,
  country     TEXT,
  has_spectrum INTEGER DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_markers_unique
  ON markers (doseRate,date,lon,lat,countRate,zoom,speed,trackID);

CREATE TABLE IF NOT EXISTS tracks (
  trackID     TEXT PRIMARY KEY
);

CREATE TABLE IF NOT EXISTS realtime_measurements (
  id          INTEGER PRIMARY KEY,
  device_id   TEXT,
  transport   TEXT,
  device_name TEXT,
  tube        TEXT,
  country     TEXT,
  value       REAL,
  unit        TEXT,
  lat         REAL,
  lon         REAL,
  measured_at BIGINT,
  fetched_at  BIGINT,
  extra       TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_realtime_unique
  ON realtime_measurements (device_id,measured_at);

CREATE TABLE IF NOT EXISTS short_links (
  id         INTEGER PRIMARY KEY,
  code       TEXT NOT NULL UNIQUE,
  target     TEXT NOT NULL UNIQUE,
  created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_short_links_target_lookup
  ON short_links (target);
CREATE INDEX IF NOT EXISTS idx_short_links_created
  ON short_links (created_at);

CREATE TABLE IF NOT EXISTS spectra (
  id              INTEGER PRIMARY KEY,
  marker_id       BIGINT NOT NULL,
  channels        TEXT,
  channel_count   INTEGER DEFAULT 1024,
  energy_min_kev  REAL,
  energy_max_kev  REAL,
  live_time_sec   REAL,
  real_time_sec   REAL,
  device_model    TEXT,
  calibration     TEXT,
  source_format   TEXT,
  filename        TEXT,
  raw_data        BLOB,
  created_at      BIGINT NOT NULL,
  FOREIGN KEY (marker_id) REFERENCES markers(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_spectra_marker_id ON spectra(marker_id);

CREATE TABLE IF NOT EXISTS uploads (
  id              INTEGER PRIMARY KEY,
  filename        TEXT NOT NULL,
  file_type       TEXT,
  track_id        TEXT,
  file_size       INTEGER,
  upload_ip       TEXT,
  created_at      BIGINT NOT NULL,
  recording_date  BIGINT,
  source          TEXT,
  source_id       TEXT,
  source_url      TEXT,
  user_id         TEXT,
  username        TEXT,
  internal_user_id TEXT,
  detector        TEXT,
  name            TEXT,
  notes           TEXT,
  comment         TEXT,
  safecast_import_id TEXT,
  submitted_to_safecast_at INTEGER,
  safecast_submit_error TEXT
);
CREATE INDEX IF NOT EXISTS idx_uploads_track_id ON uploads(track_id);
CREATE INDEX IF NOT EXISTS idx_uploads_created_at ON uploads(created_at);
CREATE INDEX IF NOT EXISTS idx_uploads_user_id ON uploads(user_id);
CREATE INDEX IF NOT EXISTS idx_uploads_username ON uploads(username);
CREATE INDEX IF NOT EXISTS idx_uploads_internal_user_id ON uploads(internal_user_id);

-- Authentication tables
CREATE TABLE IF NOT EXISTS users (
  id              INTEGER PRIMARY KEY,
  email           TEXT UNIQUE NOT NULL,
  password_hash   TEXT NOT NULL,
  username        VARCHAR(50) UNIQUE,
  email_verified  INTEGER DEFAULT 0,
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  last_login_at   INTEGER,
  is_active       INTEGER DEFAULT 1,
  is_admin        INTEGER DEFAULT 0,
  external_id     TEXT,
  external_source TEXT,
  requires_password_setup INTEGER DEFAULT 0,
  api_key         TEXT,
  safecast_api_key TEXT,
  safecast_user_id TEXT
);

CREATE INDEX IF NOT EXISTS idx_users_email ON users(email);
CREATE INDEX IF NOT EXISTS idx_users_username ON users(username);
CREATE INDEX IF NOT EXISTS idx_users_external_id ON users(external_id);
CREATE INDEX IF NOT EXISTS idx_users_api_key ON users(api_key);

CREATE TABLE IF NOT EXISTS sessions (
  id           TEXT PRIMARY KEY,
  user_id      INTEGER NOT NULL,
  created_at   INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL,
  ip_address   TEXT,
  user_agent   TEXT,
  last_activity_at INTEGER NOT NULL,
  FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS password_reset_tokens (
  id         INTEGER PRIMARY KEY,
  user_id    INTEGER NOT NULL,
  token      TEXT UNIQUE NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used       INTEGER DEFAULT 0,
  used_at    INTEGER,
  ip_address TEXT,
  FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_password_reset_tokens_token ON password_reset_tokens(token);
CREATE INDEX IF NOT EXISTS idx_password_reset_tokens_user_id ON password_reset_tokens(user_id);

CREATE TABLE IF NOT EXISTS email_verification_tokens (
  id         INTEGER PRIMARY KEY,
  user_id    INTEGER NOT NULL,
  token      TEXT UNIQUE NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used       INTEGER DEFAULT 0,
  used_at    INTEGER,
  FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_email_verification_tokens_token ON email_verification_tokens(token);
CREATE INDEX IF NOT EXISTS idx_email_verification_tokens_user_id ON email_verification_tokens(user_id);

-- Translations table
CREATE TABLE IF NOT EXISTS translations (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  language_code   TEXT NOT NULL,
  key             TEXT NOT NULL,
  value           TEXT NOT NULL,
  updated_at      TEXT DEFAULT (datetime('now')),
  CONSTRAINT translations_unique UNIQUE (language_code, key)
);

CREATE INDEX IF NOT EXISTS idx_translations_lang ON translations(language_code);
CREATE INDEX IF NOT EXISTS idx_translations_key ON translations(key);

CREATE TABLE IF NOT EXISTS tour_steps (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  step_key TEXT NOT NULL UNIQUE,
  sort_order INTEGER NOT NULL,
  selector TEXT NOT NULL,
  center INTEGER NOT NULL DEFAULT 0,
  enabled INTEGER NOT NULL DEFAULT 1,
  require_login INTEGER,
  require_admin INTEGER,
  show_if_feature TEXT,
  viewport TEXT NOT NULL DEFAULT 'any',
  first_time_only INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT DEFAULT (datetime('now')),
  CONSTRAINT tour_steps_viewport_check CHECK (viewport IN ('any', 'desktop', 'mobile'))
);

CREATE INDEX IF NOT EXISTS idx_tour_steps_order ON tour_steps(sort_order);

CREATE TABLE IF NOT EXISTS ai_hints (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  model TEXT NOT NULL UNIQUE,
  display_name TEXT NOT NULL,
  capabilities TEXT NOT NULL DEFAULT '[]',
  system_prompt TEXT NOT NULL DEFAULT '',
  tools TEXT NOT NULL DEFAULT '{}',
  global_formatting_rules TEXT NOT NULL DEFAULT '{}',
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  updated_at TEXT NOT NULL DEFAULT (datetime('now')),
  deleted_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_ai_hints_model ON ai_hints(model);
CREATE INDEX IF NOT EXISTS idx_ai_hints_deleted_at ON ai_hints(deleted_at);

CREATE TABLE IF NOT EXISTS ai_hints_history (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  model TEXT NOT NULL,
  snapshot TEXT NOT NULL,
  change_kind TEXT NOT NULL,
  changed_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_ai_hints_history_model ON ai_hints_history(model);
CREATE INDEX IF NOT EXISTS idx_ai_hints_history_changed_at ON ai_hints_history(changed_at DESC);
`

	case "duckdb":
		// DuckDB — no SERIAL/AUTOINCREMENT; use a sequence + DEFAULT nextval(...).
		// Both CREATE SEQUENCE IF NOT EXISTS and ON CONFLICT are supported.
		// We also keep a named UNIQUE to match our upsert policy.
		// Ref: DuckDB docs for sequences & ON CONFLICT.
		schema = `
CREATE SEQUENCE IF NOT EXISTS markers_id_seq START 1;
CREATE TABLE IF NOT EXISTS markers (
  id          BIGINT PRIMARY KEY DEFAULT nextval('markers_id_seq'),
  doseRate    DOUBLE,
  date        BIGINT,
  lon         DOUBLE,
  lat         DOUBLE,
  countRate   DOUBLE,
  zoom        INTEGER,
  speed       DOUBLE,
  trackID     TEXT,
  altitude    DOUBLE,
  detector    TEXT,
  radiation   TEXT,
  temperature DOUBLE,
  humidity    DOUBLE,
  device_id   TEXT,
  transport   TEXT,
  device_name TEXT,
  tube        TEXT,
  country     TEXT,
  has_spectrum BOOLEAN DEFAULT FALSE,
  CONSTRAINT markers_unique UNIQUE (doseRate,date,lon,lat,countRate,zoom,speed,trackID)
);

CREATE TABLE IF NOT EXISTS tracks (
  trackID     TEXT PRIMARY KEY
);

CREATE SEQUENCE IF NOT EXISTS realtime_measurements_id_seq START 1;
CREATE TABLE IF NOT EXISTS realtime_measurements (
  id          BIGINT PRIMARY KEY DEFAULT nextval('realtime_measurements_id_seq'),
  device_id   TEXT,
  transport   TEXT,
  device_name TEXT,
  tube        TEXT,
  country     TEXT,
  value       DOUBLE,
  unit        TEXT,
  lat         DOUBLE,
  lon         DOUBLE,
  measured_at BIGINT,
  fetched_at  BIGINT,
  extra       TEXT,
  CONSTRAINT realtime_unique UNIQUE (device_id,measured_at)
);

CREATE SEQUENCE IF NOT EXISTS short_links_id_seq START 1;
CREATE TABLE IF NOT EXISTS short_links (
  id         BIGINT PRIMARY KEY DEFAULT nextval('short_links_id_seq'),
  code       TEXT UNIQUE NOT NULL,
  target     TEXT UNIQUE NOT NULL,
  created_at TIMESTAMP NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_short_links_target_lookup
  ON short_links (target);
CREATE INDEX IF NOT EXISTS idx_short_links_created
  ON short_links (created_at);

CREATE SEQUENCE IF NOT EXISTS spectra_id_seq START 1;
CREATE TABLE IF NOT EXISTS spectra (
  id              BIGINT PRIMARY KEY DEFAULT nextval('spectra_id_seq'),
  marker_id       BIGINT NOT NULL,
  channels        TEXT,
  channel_count   INTEGER DEFAULT 1024,
  energy_min_kev  DOUBLE,
  energy_max_kev  DOUBLE,
  live_time_sec   DOUBLE,
  real_time_sec   DOUBLE,
  device_model    TEXT,
  calibration     TEXT,
  source_format   TEXT,
  filename        TEXT,
  raw_data        BLOB,
  created_at      TIMESTAMP DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_spectra_marker_id ON spectra(marker_id);

CREATE SEQUENCE IF NOT EXISTS uploads_id_seq START 1;
CREATE TABLE IF NOT EXISTS uploads (
  id              BIGINT PRIMARY KEY DEFAULT nextval('uploads_id_seq'),
  filename        TEXT NOT NULL,
  file_type       TEXT,
  track_id        TEXT,
  file_size       BIGINT,
  upload_ip       TEXT,
  created_at      TIMESTAMP DEFAULT NOW(),
  recording_date  TIMESTAMP,
  source          TEXT,
  source_id       TEXT,
  source_url      TEXT,
  user_id         TEXT,
  username        TEXT,
  internal_user_id TEXT,
  detector        TEXT,
  name            TEXT,
  notes           TEXT,
  comment         TEXT,
  safecast_import_id TEXT,
  submitted_to_safecast_at TIMESTAMP,
  safecast_submit_error TEXT
);
CREATE INDEX IF NOT EXISTS idx_uploads_track_id ON uploads(track_id);
CREATE INDEX IF NOT EXISTS idx_uploads_created_at ON uploads(created_at);
CREATE INDEX IF NOT EXISTS idx_uploads_user_id ON uploads(user_id);
CREATE INDEX IF NOT EXISTS idx_uploads_username ON uploads(username);
CREATE INDEX IF NOT EXISTS idx_uploads_internal_user_id ON uploads(internal_user_id);

-- Authentication tables
CREATE SEQUENCE IF NOT EXISTS users_id_seq START 1;
CREATE TABLE IF NOT EXISTS users (
  id              BIGINT PRIMARY KEY DEFAULT nextval('users_id_seq'),
  email           TEXT UNIQUE NOT NULL,
  password_hash   TEXT NOT NULL,
  username        VARCHAR(50) UNIQUE,
  email_verified  BOOLEAN DEFAULT FALSE,
  created_at      TIMESTAMP DEFAULT NOW(),
  updated_at      TIMESTAMP DEFAULT NOW(),
  last_login_at   TIMESTAMP,
  is_active       BOOLEAN DEFAULT TRUE,
  is_admin        BOOLEAN DEFAULT FALSE,
  external_id     TEXT,
  external_source TEXT,
  requires_password_setup BOOLEAN DEFAULT FALSE,
  api_key         TEXT,
  safecast_api_key TEXT,
  safecast_user_id TEXT
);

CREATE INDEX IF NOT EXISTS idx_users_email ON users(email);
CREATE INDEX IF NOT EXISTS idx_users_username ON users(username);
CREATE INDEX IF NOT EXISTS idx_users_external_id ON users(external_id);
CREATE INDEX IF NOT EXISTS idx_users_api_key ON users(api_key);

CREATE TABLE IF NOT EXISTS sessions (
  id           TEXT PRIMARY KEY,
  user_id      BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at   TIMESTAMP DEFAULT NOW(),
  expires_at   TIMESTAMP NOT NULL,
  ip_address   TEXT,
  user_agent   TEXT,
  last_activity_at TIMESTAMP DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions(expires_at);

CREATE SEQUENCE IF NOT EXISTS password_reset_tokens_id_seq START 1;
CREATE TABLE IF NOT EXISTS password_reset_tokens (
  id         BIGINT PRIMARY KEY DEFAULT nextval('password_reset_tokens_id_seq'),
  user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  token      TEXT UNIQUE NOT NULL,
  created_at TIMESTAMP DEFAULT NOW(),
  expires_at TIMESTAMP NOT NULL,
  used       BOOLEAN DEFAULT FALSE,
  used_at    TIMESTAMP,
  ip_address TEXT
);

CREATE INDEX IF NOT EXISTS idx_password_reset_tokens_token ON password_reset_tokens(token);
CREATE INDEX IF NOT EXISTS idx_password_reset_tokens_user_id ON password_reset_tokens(user_id);

CREATE SEQUENCE IF NOT EXISTS email_verification_tokens_id_seq START 1;
CREATE TABLE IF NOT EXISTS email_verification_tokens (
  id         BIGINT PRIMARY KEY DEFAULT nextval('email_verification_tokens_id_seq'),
  user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  token      TEXT UNIQUE NOT NULL,
  created_at TIMESTAMP DEFAULT NOW(),
  expires_at TIMESTAMP NOT NULL,
  used       BOOLEAN DEFAULT FALSE,
  used_at    TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_email_verification_tokens_token ON email_verification_tokens(token);
CREATE INDEX IF NOT EXISTS idx_email_verification_tokens_user_id ON email_verification_tokens(user_id);

CREATE SEQUENCE IF NOT EXISTS tour_steps_id_seq START 1;
CREATE TABLE IF NOT EXISTS tour_steps (
  id BIGINT PRIMARY KEY DEFAULT nextval('tour_steps_id_seq'),
  step_key TEXT NOT NULL UNIQUE,
  sort_order INTEGER NOT NULL,
  selector TEXT NOT NULL,
  center BOOLEAN NOT NULL DEFAULT FALSE,
  enabled BOOLEAN NOT NULL DEFAULT TRUE,
  require_login BOOLEAN,
  require_admin BOOLEAN,
  show_if_feature TEXT,
  viewport TEXT NOT NULL DEFAULT 'any',
  first_time_only BOOLEAN NOT NULL DEFAULT FALSE,
  updated_at TIMESTAMP DEFAULT NOW(),
  CONSTRAINT tour_steps_viewport_check CHECK (viewport IN ('any', 'desktop', 'mobile'))
);

CREATE INDEX IF NOT EXISTS idx_tour_steps_order ON tour_steps(sort_order);

CREATE SEQUENCE IF NOT EXISTS ai_hints_id_seq START 1;
CREATE TABLE IF NOT EXISTS ai_hints (
  id BIGINT PRIMARY KEY DEFAULT nextval('ai_hints_id_seq'),
  model TEXT NOT NULL UNIQUE,
  display_name TEXT NOT NULL,
  capabilities JSON NOT NULL DEFAULT '[]',
  system_prompt TEXT NOT NULL DEFAULT '',
  tools JSON NOT NULL DEFAULT '{}',
  global_formatting_rules JSON NOT NULL DEFAULT '{}',
  created_at TIMESTAMP NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMP NOT NULL DEFAULT NOW(),
  deleted_at TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_ai_hints_model ON ai_hints(model);
CREATE INDEX IF NOT EXISTS idx_ai_hints_deleted_at ON ai_hints(deleted_at);

CREATE SEQUENCE IF NOT EXISTS ai_hints_history_id_seq START 1;
CREATE TABLE IF NOT EXISTS ai_hints_history (
  id BIGINT PRIMARY KEY DEFAULT nextval('ai_hints_history_id_seq'),
  model TEXT NOT NULL,
  snapshot JSON NOT NULL,
  change_kind TEXT NOT NULL,
  changed_at TIMESTAMP NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ai_hints_history_model ON ai_hints_history(model);
CREATE INDEX IF NOT EXISTS idx_ai_hints_history_changed_at ON ai_hints_history(changed_at DESC);
`

	case "clickhouse":
		statements = []string{
			`CREATE TABLE IF NOT EXISTS markers (
  id          UInt64,
  doseRate    Float64,
  date        Int64,
  lon         Float64,
  lat         Float64,
  countRate   Float64,
  zoom        Int32,
  speed       Float64,
  trackID     String,
  altitude    Float64,
  detector    String,
  radiation   String,
  temperature Float64,
  humidity    Float64,
  device_id   String,
  transport   String,
  device_name String,
  tube        String,
  country     String,
  has_spectrum UInt8 DEFAULT 0,
  airborne    Nullable(Bool),
  xray        Nullable(Bool)
) ENGINE = MergeTree()
ORDER BY (trackID, date, id);`,
			`CREATE TABLE IF NOT EXISTS tracks (
  trackID     String
) ENGINE = ReplacingMergeTree()
ORDER BY (trackID);`,
			`CREATE TABLE IF NOT EXISTS realtime_measurements (
  id          UInt64,
  device_id   String,
  transport   String,
  device_name String,
  tube        String,
  country     String,
  value       Float64,
  unit        String,
  lat         Float64,
  lon         Float64,
  measured_at Int64,
  fetched_at  Int64,
  extra       String
) ENGINE = MergeTree()
ORDER BY (device_id, measured_at);`,
			`CREATE TABLE IF NOT EXISTS short_links (
  id         UInt64,
  code       String,
  target     String,
  created_at DateTime DEFAULT now()
) ENGINE = MergeTree()
ORDER BY (code);`,
			`CREATE TABLE IF NOT EXISTS spectra (
  id              UInt64,
  marker_id       UInt64,
  channels        String,
  channel_count   UInt32 DEFAULT 1024,
  energy_min_kev  Float64,
  energy_max_kev  Float64,
  live_time_sec   Float64,
  real_time_sec   Float64,
  device_model    String,
  calibration     String,
  source_format   String,
  filename        String,
  raw_data        String,
  created_at      DateTime DEFAULT now()
) ENGINE = MergeTree()
ORDER BY (marker_id, id);`,
			`CREATE TABLE IF NOT EXISTS uploads (
  id         UInt64,
  filename   String,
  file_type  String,
  track_id   String,
  file_size  Int64,
  upload_ip  String,
  created_at DateTime DEFAULT now(),
  recording_date DateTime,
  source     String,
  source_id  String,
  source_url String,
  user_id    String,
  username   String,
  internal_user_id String,
  detector   String
) ENGINE = MergeTree()
ORDER BY (created_at, id);`,
		}

	default:
		return fmt.Errorf("unsupported database type: %s", cfg.DBType)
	}

	if len(statements) > 0 {
		if err := execStatements(db.DB, statements); err != nil {
			return fmt.Errorf("init schema: %w", err)
		}
	} else {
		if _, err := db.DB.Exec(schema); err != nil {
			return fmt.Errorf("init schema: %w", err)
		}
	}

	// Ensure optional columns exist even for older databases.
	if err := db.ensureMarkerMetadataColumns(cfg.DBType); err != nil {
		return fmt.Errorf("add marker metadata column: %w", err)
	}
	if err := db.ensureRealtimeMetadataColumns(cfg.DBType); err != nil {
		return fmt.Errorf("add realtime metadata column: %w", err)
	}
	// Create spectral data indexes after has_spectrum column is added
	if err := db.ensureSpectralDataIndexes(cfg.DBType); err != nil {
		return fmt.Errorf("create spectral data indexes: %w", err)
	}
	// Add source tracking columns to uploads table for import deduplication
	if err := db.ensureUploadsMetadataColumns(cfg.DBType); err != nil {
		return fmt.Errorf("add uploads metadata columns: %w", err)
	}
	// Add api.safecast.org credential columns to users table
	if err := db.ensureUsersSafecastColumns(cfg.DBType); err != nil {
		return fmt.Errorf("add users safecast columns: %w", err)
	}

	return nil
}

// execStatements executes a slice of DDL statements sequentially so engines that
// do not support multi-statement Exec calls (e.g. ClickHouse HTTP) still boot
// correctly. We trim whitespace to stay tolerant of blank entries.
func execStatements(db *sql.DB, stmts []string) error {
	for _, raw := range stmts {
		stmt := strings.TrimSpace(raw)
		if stmt == "" {
			continue
		}
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// ensureRealtimeMetadataColumns upgrades realtime_measurements with optional metadata columns.
// Each column is added lazily so existing installations keep their history without manual SQL.
// ensureMarkerMetadataColumns upgrades the markers table with optional telemetry columns.
// We add altitude, detector type, radiation channel, temperature, humidity, and live metadata
// lazily so historical databases built before this format continue working without manual SQL.
func (db *Database) ensureMarkerMetadataColumns(dbType string) error {
	type column struct {
		name string
		def  string
	}
	required := []column{
		{name: "altitude", def: "altitude DOUBLE PRECISION"},
		{name: "detector", def: "detector TEXT"},
		{name: "radiation", def: "radiation TEXT"},
		{name: "temperature", def: "temperature DOUBLE PRECISION"},
		{name: "humidity", def: "humidity DOUBLE PRECISION"},
		{name: "device_id", def: "device_id TEXT"},
		{name: "transport", def: "transport TEXT"},
		{name: "device_name", def: "device_name TEXT"},
		{name: "tube", def: "tube TEXT"},
		{name: "country", def: "country TEXT"},
		{name: "has_spectrum", def: "has_spectrum INTEGER DEFAULT 0"},
		// Height-rule override of the speed filter; see pkg/airborne.
		{name: "airborne", def: "airborne BOOLEAN"},
		// Airport baggage scanner reading; see pkg/baggage.
		{name: "xray", def: "xray BOOLEAN"},
	}

	switch strings.ToLower(dbType) {
	case "pgx", "duckdb":
		for _, col := range required {
			stmt := fmt.Sprintf("ALTER TABLE markers ADD COLUMN IF NOT EXISTS %s", col.def)
			if _, err := db.DB.Exec(stmt); err != nil {
				return err
			}
		}
		return nil

	case "clickhouse":
		// ClickHouse schema already ships with the extended columns, so no ALTER needed.
		return nil

	default:
		rows, err := db.DB.Query(`PRAGMA table_info(markers);`)
		if err != nil {
			return fmt.Errorf("describe markers: %w", err)
		}
		defer rows.Close()

		present := make(map[string]bool)
		for rows.Next() {
			var (
				cid     int
				name    string
				ctype   string
				notnull int
				dflt    sql.NullString
				pk      int
			)
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				return fmt.Errorf("scan markers pragma: %w", err)
			}
			present[name] = true
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate markers pragma: %w", err)
		}

		for _, col := range required {
			if present[col.name] {
				continue
			}
			stmt := fmt.Sprintf("ALTER TABLE markers ADD COLUMN %s", col.def)
			if _, err := db.DB.Exec(stmt); err != nil {
				return err
			}
		}
		return nil
	}
}

func (db *Database) ensureRealtimeMetadataColumns(dbType string) error {
	type column struct {
		name string
		def  string
	}
	required := []column{
		{name: "transport", def: "transport TEXT"},
		{name: "device_name", def: "device_name TEXT"},
		{name: "tube", def: "tube TEXT"},
		{name: "country", def: "country TEXT"},
		{name: "extra", def: "extra TEXT"},
	}

	switch strings.ToLower(dbType) {
	case "pgx", "duckdb":
		// Engines with IF NOT EXISTS syntax can add columns individually without prior inspection.
		for _, col := range required {
			stmt := fmt.Sprintf("ALTER TABLE realtime_measurements ADD COLUMN IF NOT EXISTS %s", col.def)
			if _, err := db.DB.Exec(stmt); err != nil {
				return err
			}
		}
		return nil

	case "clickhouse":
		// Tables created for ClickHouse already contain the optional metadata columns.
		return nil

	default:
		// SQLite-style engines require manual detection before issuing ALTER TABLE statements.
		rows, err := db.DB.Query(`PRAGMA table_info(realtime_measurements);`)
		if err != nil {
			return fmt.Errorf("describe realtime_measurements: %w", err)
		}
		defer rows.Close()

		present := make(map[string]bool)
		for rows.Next() {
			var (
				cid     int
				name    string
				ctype   string
				notnull int
				dflt    sql.NullString
				pk      int
			)
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				return fmt.Errorf("scan pragma: %w", err)
			}
			present[name] = true
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate pragma: %w", err)
		}

		for _, col := range required {
			if present[col.name] {
				continue
			}
			stmt := fmt.Sprintf("ALTER TABLE realtime_measurements ADD COLUMN %s", col.def)
			if _, err := db.DB.Exec(stmt); err != nil {
				return err
			}
		}
		return nil
	}
}

// ensureSpectralDataIndexes creates indexes for spectral data after columns have been migrated.
// This runs after ensureMarkerMetadataColumns so the has_spectrum column exists.
func (db *Database) ensureSpectralDataIndexes(dbType string) error {
	var indexStmt string

	switch strings.ToLower(dbType) {
	case "pgx":
		indexStmt = "CREATE INDEX IF NOT EXISTS idx_markers_has_spectrum ON markers(has_spectrum) WHERE has_spectrum = TRUE"
	case "duckdb":
		// DuckDB does not support partial indexes (indexes with WHERE clauses)
		indexStmt = "CREATE INDEX IF NOT EXISTS idx_markers_has_spectrum ON markers(has_spectrum)"
	case "sqlite", "chai":
		indexStmt = "CREATE INDEX IF NOT EXISTS idx_markers_has_spectrum ON markers(has_spectrum) WHERE has_spectrum = 1"
	case "clickhouse":
		// ClickHouse uses a different index strategy
		return nil
	default:
		indexStmt = "CREATE INDEX IF NOT EXISTS idx_markers_has_spectrum ON markers(has_spectrum) WHERE has_spectrum = 1"
	}

	if _, err := db.DB.Exec(indexStmt); err != nil {
		return fmt.Errorf("create has_spectrum index: %w", err)
	}

	return nil
}

// heldContentType is the binary column type for the engine.
func heldContentType(dbType string) string {
	switch strings.ToLower(dbType) {
	case "pgx":
		return "BYTEA"
	case "clickhouse":
		return "String"
	default: // sqlite, duckdb
		return "BLOB"
	}
}

// ensureUploadsMetadataColumns upgrades the uploads table with source tracking columns.
// We add source and source_id lazily so existing installations keep working without manual SQL.
func (db *Database) ensureUploadsMetadataColumns(dbType string) error {
	type column struct {
		name string
		def  string
	}
	required := []column{
		{name: "source", def: "source TEXT"},
		{name: "source_id", def: "source_id TEXT"},
		{name: "name", def: "name TEXT"},
		{name: "notes", def: "notes TEXT"},
		{name: "comment", def: "comment TEXT"},
		{name: "safecast_import_id", def: "safecast_import_id TEXT"},
		{name: "submitted_to_safecast_at", def: "submitted_to_safecast_at TIMESTAMPTZ"},
		{name: "safecast_submit_error", def: "safecast_submit_error TEXT"},
		{name: "status", def: "status TEXT"},                 // NULL = accepted (legacy rows)
		{name: "hold_reasons", def: "hold_reasons TEXT"},     // comma-separated uploadrules codes
		{name: "hold_high", def: "hold_high INTEGER"},        // 1 = high-radiation alert
		{name: "hold_lat", def: "hold_lat DOUBLE PRECISION"}, // median position, for corroboration
		{name: "hold_lon", def: "hold_lon DOUBLE PRECISION"},
		{name: "hold_p99", def: "hold_p99 DOUBLE PRECISION"}, // p99 dose rate (uSv/h)
		{name: "held_content", def: "held_content " + heldContentType(dbType)}, // file bytes while held; cleared on decision
	}

	switch strings.ToLower(dbType) {
	case "pgx", "duckdb":
		// Engines with IF NOT EXISTS syntax can add columns individually without prior inspection.
		for _, col := range required {
			stmt := fmt.Sprintf("ALTER TABLE uploads ADD COLUMN IF NOT EXISTS %s", col.def)
			if _, err := db.DB.Exec(stmt); err != nil {
				return err
			}
		}

		// Add index for source tracking
		indexStmt := "CREATE INDEX IF NOT EXISTS idx_uploads_source_id ON uploads(source, source_id)"
		if _, err := db.DB.Exec(indexStmt); err != nil {
			return fmt.Errorf("create uploads source index: %w", err)
		}

		return nil

	case "clickhouse":
		for _, col := range required {
			stmt := fmt.Sprintf("ALTER TABLE uploads ADD COLUMN IF NOT EXISTS %s String", col.name)
			if _, err := db.DB.Exec(stmt); err != nil {
				return err
			}
		}
		return nil

	default:
		// SQLite-style engines require manual detection before issuing ALTER TABLE statements.
		rows, err := db.DB.Query(`PRAGMA table_info(uploads);`)
		if err != nil {
			return fmt.Errorf("describe uploads: %w", err)
		}
		defer rows.Close()

		present := make(map[string]bool)
		for rows.Next() {
			var (
				cid     int
				name    string
				ctype   string
				notnull int
				dflt    sql.NullString
				pk      int
			)
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				return fmt.Errorf("scan pragma: %w", err)
			}
			present[name] = true
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate pragma: %w", err)
		}

		for _, col := range required {
			if present[col.name] {
				continue
			}
			stmt := fmt.Sprintf("ALTER TABLE uploads ADD COLUMN %s", col.def)
			if _, err := db.DB.Exec(stmt); err != nil {
				return err
			}
		}

		// Add index for source tracking
		indexStmt := "CREATE INDEX IF NOT EXISTS idx_uploads_source_id ON uploads(source, source_id)"
		if _, err := db.DB.Exec(indexStmt); err != nil {
			return fmt.Errorf("create uploads source index: %w", err)
		}

		return nil
	}
}

// ensureUsersSafecastColumns upgrades the users table with api.safecast.org credential
// columns, added lazily so existing installations keep working without manual SQL.
func (db *Database) ensureUsersSafecastColumns(dbType string) error {
	type column struct {
		name string
		def  string
	}
	required := []column{
		{name: "safecast_api_key", def: "safecast_api_key TEXT"},
		{name: "safecast_user_id", def: "safecast_user_id TEXT"},
	}

	switch strings.ToLower(dbType) {
	case "pgx", "duckdb":
		for _, col := range required {
			stmt := fmt.Sprintf("ALTER TABLE users ADD COLUMN IF NOT EXISTS %s", col.def)
			if _, err := db.DB.Exec(stmt); err != nil {
				return err
			}
		}
		return nil

	case "clickhouse":
		for _, col := range required {
			stmt := fmt.Sprintf("ALTER TABLE users ADD COLUMN IF NOT EXISTS %s String", col.name)
			if _, err := db.DB.Exec(stmt); err != nil {
				return err
			}
		}
		return nil

	default:
		// SQLite-style engines require manual detection before issuing ALTER TABLE statements.
		rows, err := db.DB.Query(`PRAGMA table_info(users);`)
		if err != nil {
			return fmt.Errorf("describe users: %w", err)
		}
		defer rows.Close()

		present := make(map[string]bool)
		for rows.Next() {
			var (
				cid     int
				name    string
				ctype   string
				notnull int
				dflt    sql.NullString
				pk      int
			)
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				return fmt.Errorf("scan pragma: %w", err)
			}
			present[name] = true
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate pragma: %w", err)
		}

		for _, col := range required {
			if present[col.name] {
				continue
			}
			stmt := fmt.Sprintf("ALTER TABLE users ADD COLUMN %s", col.def)
			if _, err := db.DB.Exec(stmt); err != nil {
				return err
			}
		}

		return nil
	}
}

// MarkerBatchProgress reports how many markers a bulk insert has flushed so operators can track
// forward momentum. We keep a mode flag to distinguish fast-path multi-row execution from fallback
// duplicate handling, making stall investigations simpler when archives contain unexpected overlap.
type MarkerBatchProgress struct {
	Total    int
	Done     int
	Batch    int
	Mode     string
	Duration time.Duration
}

// serializedExecutor routes Exec calls through the serialized pipeline so single-writer
// engines can interleave large imports with web reads. We avoid mutexes entirely,
// leaning on the channel scheduler to keep work fair.
type serializedExecutor struct {
	db   *Database
	lane WorkloadKind
}

func (s serializedExecutor) Exec(query string, args ...interface{}) (sql.Result, error) {
	return s.ExecContext(context.Background(), query, args...)
}

func (s serializedExecutor) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	var res sql.Result
	err := s.db.withSerializedConnectionFor(ctx, s.lane, func(ctx context.Context, conn *sql.DB) error {
		var err error
		res, err = conn.ExecContext(ctx, query, args...)
		return err
	})
	return res, err
}

// InsertMarkersBulk inserts markers in batches using multi-row VALUES.
// - Portable: only standard SQL and database/sql, no vendor extensions.
// - Fast: far fewer statements, WAL and B-Tree updates coalesce better.
// - Safe: still respects the unique key via ON CONFLICT DO NOTHING.
//
// Go-proverbs applied:
//   - "A little copying is better than a little dependency" — we build SQL by hand.
//   - "Don't communicate by sharing memory; share memory by communicating" — idGenerator via channel.
//   - "Make the zero value useful" — batch<=0 falls back to 500.
//   - "The bigger the interface, the weaker the abstraction" — DuckDB wraps in one transaction instead of
//     leaking SAVEPOINT assumptions per chunk.
//
// Context is threaded through so stalled archive entries can abandon long-running
// database calls instead of blocking later work. We check cancellation between
// batches and rely on ExecContext to let drivers break out promptly. When the
// serialized pipeline is enabled we funnel each batch through the provided
// workload lane so long TGZ imports cannot monopolize the single DuckDB writer
// and block web reads or one-off uploads.
func (db *Database) InsertMarkersBulk(ctx context.Context, tx *sql.Tx, markers []Marker, dbType string, batch int, progress chan<- MarkerBatchProgress, lane WorkloadKind) (err error) {
	if len(markers) == 0 {
		return nil
	}

	if ctx == nil {
		ctx = context.Background()
	}

	if batch <= 0 {
		batch = 500
	}

	driver := normalizeDBType(dbType)
	serialized := db.serializedEnabled() && db.pipeline != nil

	if driver == "duckdb" {
		// DuckDB imports degrade when the UNIQUE index receives random inserts across a
		// multi-hundred-gigabyte table. Sorting markers by the unique key before batching
		// keeps B-Tree page splits predictable and lets the engine append through the index
		// instead of thrashing it. We also collapse duplicates while the slice is ordered so
		// ON CONFLICT rarely triggers and each chunk stays as small as possible.
		markers = orderDuckDBMarkers(markers)
	} else if driver == "clickhouse" {
		// ClickHouse benefits from early duplicate trimming to keep the later existence
		// probes small and deterministic even when archives contain overlapping segments.
		markers = deduplicateMarkers(markers)
	}

	if driver == "duckdb" {
		// Columnar engines thrive on wide batches, but widening beyond a few hundred markers has
		// shown to slow our tgz imports. We keep the DuckDB chunk size at or below a lean ceiling
		// so VALUES lists stay small and responsive while still allowing callers to request even
		// smaller batches when latency matters. The helper keeps the choice centralized and easy
		// to reason about.
		batch = tuneDuckDBBatchSize(batch, len(markers))
	}

	var (
		exec   sqlExecutor
		txn    *sql.Tx
		autoTx *sql.Tx
		total  = len(markers)
		done   int
	)

	if tx != nil {
		txn = tx
		exec = tx
	} else if serialized {
		exec = serializedExecutor{db: db, lane: lane}
	} else {
		exec = db.DB
	}

	if driver == "duckdb" && txn == nil && !serialized {
		// DuckDB spends significant time creating and committing tiny transactions when imports
		// run chunk-by-chunk. Starting a single transaction up front keeps checkpoints rare and
		// removes per-chunk overhead without relying on SAVEPOINT support.
		started, beginErr := db.DB.Begin()
		if beginErr != nil {
			return fmt.Errorf("begin duckdb bulk tx: %w", beginErr)
		}
		txn = started
		exec = started
		autoTx = started
	}

	defer func() {
		if autoTx == nil {
			return
		}
		if err != nil {
			_ = autoTx.Rollback()
			return
		}
		if commitErr := autoTx.Commit(); commitErr != nil {
			err = fmt.Errorf("commit duckdb bulk tx: %w", commitErr)
		}
	}()

	ph := func(n int) string {
		if driver == "pgx" {
			return fmt.Sprintf("$%d", n)
		}
		return "?"
	}

	// Fast-path: when importing a single track into ClickHouse we can assemble one INSERT for
	// the whole payload. DuckDB struggled with giant VALUES blocks and stalled when tgz imports
	// fanned out tens of thousands of placeholders, so we keep it on the chunked path to
	// respect context timeouts. ClickHouse benefits from the one-shot INSERT because it avoids
	// repeating duplicate probes and keeps the HTTP round-trips low.
	if trackID, ok := singleTrack(markers); ok && driver == "clickhouse" {
		fastStart := time.Now()
		fastMarkers := markers
		usable, filterErr := db.filterClickHouseNewMarkers(markers)
		if filterErr != nil {
			return fmt.Errorf("clickhouse marker exists check: %w", filterErr)
		}
		if len(usable) == 0 {
			return nil
		}
		fastMarkers = usable
		if err := db.insertMarkersSingleStatement(ctx, exec, fastMarkers, driver); err == nil {
			if progress != nil {
				select {
				case progress <- MarkerBatchProgress{Total: len(fastMarkers), Done: len(fastMarkers), Batch: len(fastMarkers), Mode: fmt.Sprintf("track:%s", trackID), Duration: time.Since(fastStart)}:
				default:
				}
			}
			return nil
		}
	}

	// PostgreSQL imports suffer when each chunk creates and drops a fresh temporary
	// table because the catalog churn compounds with database size. By running one
	// long-lived COPY session per bulk call we keep throughput closer to linear even
	// on very large datasets. We attempt the streaming COPY path up front so callers
	// keep the familiar progress reporting while avoiding per-chunk schema churn. If
	// the server rejects COPY we gracefully fall back to the multi-row VALUES path
	// below so archive imports continue instead of stalling.
	if driver == "pgx" && tx == nil {
		copyErr := db.insertMarkersPostgreSQLCopyBatched(ctx, markers, batch, progress)
		if copyErr == nil {
			return nil
		}
		// Preserve the previous behaviour on COPY errors to keep imports resilient
		// even when PostgreSQL blocks temporary tables or COPY on the connection.
	}

	i := 0
	for i < len(markers) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		chunkExec := exec

		end := i + batch
		if end > len(markers) {
			end = len(markers)
		}
		chunk := markers[i:end]

		chunkStart := time.Now()
		mode := "bulk"

		var sb strings.Builder
		args := make([]interface{}, 0, len(chunk)*14) // 14 covers SQLite/Chai worst-case with id

		switch driver {
		case "pgx":
			// PostgreSQL: BIGSERIAL fills id, so we only ship the payload columns.
			sb.WriteString("INSERT INTO markers (doseRate,date,lon,lat,countRate,zoom,speed,trackID,altitude,detector,radiation,temperature,humidity) VALUES ")
			argn := 0
			const cols = 13
			for j, m := range chunk {
				if j > 0 {
					sb.WriteString(",")
				}
				sb.WriteString("(")
				for k := 0; k < cols; k++ {
					if k > 0 {
						sb.WriteString(",")
					}
					argn++
					sb.WriteString(ph(argn))
				}
				sb.WriteString(")")
				args = append(args,
					m.DoseRate, m.Date, m.Lon, m.Lat,
					m.CountRate, m.Zoom, m.Speed, m.TrackID,
					nullableFloat64(m.AltitudeValid, m.Altitude),
					m.Detector, m.Radiation,
					nullableFloat64(m.TemperatureValid, m.Temperature),
					nullableFloat64(m.HumidityValid, m.Humidity),
				)
			}
			sb.WriteString(" ON CONFLICT ON CONSTRAINT markers_unique DO NOTHING")

		case "clickhouse":
			usable, err := db.filterClickHouseNewMarkers(chunk)
			if err != nil {
				return fmt.Errorf("clickhouse marker exists check: %w", err)
			}
			if len(usable) == 0 {
				i = end
				continue
			}

			sb.WriteString("INSERT INTO markers (id,doseRate,date,lon,lat,countRate,zoom,speed,trackID,altitude,detector,radiation,temperature,humidity) VALUES ")
			argn := 0
			const cols = 14
			for j, m := range usable {
				if j > 0 {
					sb.WriteString(",")
				}
				sb.WriteString("(")
				for k := 0; k < cols; k++ {
					if k > 0 {
						sb.WriteString(",")
					}
					argn++
					sb.WriteString(ph(argn))
				}
				sb.WriteString(")")
				args = append(args,
					m.ID, m.DoseRate, m.Date, m.Lon, m.Lat,
					m.CountRate, m.Zoom, m.Speed, m.TrackID,
					nullableFloat64(m.AltitudeValid, m.Altitude),
					m.Detector, m.Radiation,
					nullableFloat64(m.TemperatureValid, m.Temperature),
					nullableFloat64(m.HumidityValid, m.Humidity),
				)
			}

		default:
			// SQLite / Chai: keep explicit ids to avoid PRIMARY KEY clashes when aggregating zooms.
			sb.WriteString("INSERT INTO markers (id,doseRate,date,lon,lat,countRate,zoom,speed,trackID,altitude,detector,radiation,temperature,humidity) VALUES ")
			argn := 0
			const cols = 14
			for j, m := range chunk {
				if j > 0 {
					sb.WriteString(",")
				}
				if m.ID == 0 {
					m.ID = <-db.idGenerator
					chunk[j].ID = m.ID
				}
				sb.WriteString("(")
				for k := 0; k < cols; k++ {
					if k > 0 {
						sb.WriteString(",")
					}
					argn++
					sb.WriteString(ph(argn))
				}
				sb.WriteString(")")
				args = append(args,
					m.ID, m.DoseRate, m.Date, m.Lon, m.Lat,
					m.CountRate, m.Zoom, m.Speed, m.TrackID,
					nullableFloat64(m.AltitudeValid, m.Altitude),
					m.Detector, m.Radiation,
					nullableFloat64(m.TemperatureValid, m.Temperature),
					nullableFloat64(m.HumidityValid, m.Humidity),
				)
			}
			sb.WriteString(" ON CONFLICT DO NOTHING")
		}

		if sb.Len() == 0 {
			i = end
			continue
		}
		if _, err := chunkExec.ExecContext(ctx, sb.String(), args...); err != nil {
			// DuckDB may surface duplicates even with ON CONFLICT because older releases treat
			// constraint violations as fatal during multi-row VALUES. To keep imports flowing we
			// retry row-by-row and ignore the offending duplicates instead of aborting the entire
			// batch. This mirrors "Don't panic" while keeping the code portable across engines.
			if driver == "duckdb" && duckDBIsConflict(err) {
				mode = "fallback"
				for _, marker := range chunk {
					if err := ctx.Err(); err != nil {
						return err
					}
					if saveErr := db.SaveMarkerAtomic(ctx, chunkExec, marker, driver); saveErr != nil && !duckDBIsConflict(saveErr) {
						return fmt.Errorf("duckdb bulk fallback: %w", saveErr)
					}
				}
				done += len(chunk)
				i = end
				if progress != nil {
					select {
					case progress <- MarkerBatchProgress{Total: total, Done: done, Batch: len(chunk), Mode: mode, Duration: time.Since(chunkStart)}:
					default:
					}
				}
				continue
			}
			return fmt.Errorf("bulk exec: %w", err)
		}
		done += len(chunk)
		if progress != nil {
			select {
			case progress <- MarkerBatchProgress{Total: total, Done: done, Batch: len(chunk), Mode: mode, Duration: time.Since(chunkStart)}:
			default:
			}
		}
		i = end
	}
	return nil
}

// deduplicateMarkers collapses markers that would collide on the UNIQUE constraint so DuckDB
// never needs to resolve duplicate rows inside the same INSERT statement. This keeps imports
// streaming without surfacing driver-specific errors when archives contain repeated points.
func deduplicateMarkers(markers []Marker) []Marker {
	if len(markers) < 2 {
		return markers
	}

	type key struct {
		doseRate  float64
		date      int64
		lon       float64
		lat       float64
		countRate float64
		zoom      int
		speed     float64
		trackID   string
	}

	seen := make(map[key]struct{}, len(markers))
	unique := make([]Marker, 0, len(markers))

	for _, m := range markers {
		k := key{
			doseRate:  m.DoseRate,
			date:      m.Date,
			lon:       m.Lon,
			lat:       m.Lat,
			countRate: m.CountRate,
			zoom:      m.Zoom,
			speed:     m.Speed,
			trackID:   m.TrackID,
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		unique = append(unique, m)
	}

	return unique
}

// orderDuckDBMarkers sorts markers by the UNIQUE index layout and removes duplicates in one pass.
// DuckDB keeps large UNIQUE indexes balanced when new rows arrive in roughly ascending order; the
// deterministic sort makes tgz imports behave like append-only workloads instead of random writes
// across the 300+ GiB table. We avoid mutexes and lean on slices so the work remains CPU-bound and
// predictable even on huge archives.
func orderDuckDBMarkers(markers []Marker) []Marker {
	if len(markers) < 2 {
		return markers
	}

	ordered := append([]Marker(nil), markers...)
	sort.Slice(ordered, func(i, j int) bool {
		return lessMarkerByUniqueKey(ordered[i], ordered[j])
	})

	compact := ordered[:0]
	var prev Marker
	for i, m := range ordered {
		if i > 0 && sameMarkerUniqueKey(m, prev) {
			continue
		}
		compact = append(compact, m)
		prev = m
	}

	return compact
}

// lessMarkerByUniqueKey orders markers according to the markers_unique constraint so B-Tree inserts
// naturally walk forward through the index instead of scattering writes. Keeping the comparison
// separate from the sort call documents the intended ordering and makes future schema tweaks easy to
// propagate in one place.
func lessMarkerByUniqueKey(a Marker, b Marker) bool {
	switch {
	case a.DoseRate != b.DoseRate:
		return a.DoseRate < b.DoseRate
	case a.Date != b.Date:
		return a.Date < b.Date
	case a.Lon != b.Lon:
		return a.Lon < b.Lon
	case a.Lat != b.Lat:
		return a.Lat < b.Lat
	case a.CountRate != b.CountRate:
		return a.CountRate < b.CountRate
	case a.Zoom != b.Zoom:
		return a.Zoom < b.Zoom
	case a.Speed != b.Speed:
		return a.Speed < b.Speed
	default:
		return a.TrackID < b.TrackID
	}
}

// sameMarkerUniqueKey checks whether two markers would collide on the UNIQUE constraint. A dedicated
// helper keeps the equality logic in sync with lessMarkerByUniqueKey, so the deduplication step after
// sorting remains correct even if the schema evolves.
func sameMarkerUniqueKey(a Marker, b Marker) bool {
	return a.DoseRate == b.DoseRate &&
		a.Date == b.Date &&
		a.Lon == b.Lon &&
		a.Lat == b.Lat &&
		a.CountRate == b.CountRate &&
		a.Zoom == b.Zoom &&
		a.Speed == b.Speed &&
		a.TrackID == b.TrackID
}

// tuneDuckDBBatchSize keeps DuckDB batches compact so VALUES lists remain responsive even when tgz
// imports carry tens of thousands of markers. We cap the size to a lean ceiling while still honoring
// caller hints for even smaller chunks. Channels are unnecessary here because the calculation is
// deterministic and side-effect free.
func tuneDuckDBBatchSize(requested int, total int) int {
	const (
		defaultBatch = 256 // backstop when callers leave the value unset
		softCeiling  = 256 // keep statements tight; larger values slowed tgz uploads
	)

	size := requested
	if size <= 0 {
		size = defaultBatch
	}
	// DuckDB benefits from compact batches; we cap aggressively so statements stay quick to
	// execute and do not overwhelm the planner with long VALUES tuples.
	if size > softCeiling {
		size = softCeiling
	}

	if total > 0 && size > total {
		size = total
	}
	return size
}

// singleTrack reports whether the full marker slice belongs to one track. We keep the
// helper tiny so archive imports can decide between one giant INSERT and chunked
// batches without sprinkling identical loops across the codebase.
func singleTrack(markers []Marker) (string, bool) {
	if len(markers) == 0 {
		return "", false
	}
	base := markers[0].TrackID
	for _, m := range markers[1:] {
		if m.TrackID != base {
			return "", false
		}
	}
	return base, true
}

// insertMarkersSingleStatement assembles one INSERT with all provided markers. We only
// use it for engines that do not explode with thousands of placeholders per statement
// (DuckDB and ClickHouse) and when the caller already filtered duplicates. The helper
// keeps the bulk path deterministic: either the single shot succeeds, or the caller
// falls back to the chunked variant without sharing mutable state.
func (db *Database) insertMarkersSingleStatement(ctx context.Context, exec sqlExecutor, markers []Marker, driver string) error {
	if len(markers) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	ph := func(n int) string {
		return "?"
	}

	var sb strings.Builder
	args := make([]interface{}, 0, len(markers)*14)

	switch driver {
	case "duckdb":
		sb.WriteString("INSERT INTO markers (id,doseRate,date,lon,lat,countRate,zoom,speed,trackID,altitude,detector,radiation,temperature,humidity) VALUES ")
		for i, m := range markers {
			if i > 0 {
				sb.WriteString(",")
			}
			if m.ID == 0 {
				m.ID = <-db.idGenerator
				markers[i].ID = m.ID
			}
			sb.WriteString("(")
			for k := 0; k < 14; k++ {
				if k > 0 {
					sb.WriteString(",")
				}
				sb.WriteString(ph(len(args) + k + 1))
			}
			sb.WriteString(")")
			args = append(args,
				m.ID, m.DoseRate, m.Date, m.Lon, m.Lat,
				m.CountRate, m.Zoom, m.Speed, m.TrackID,
				nullableFloat64(m.AltitudeValid, m.Altitude),
				m.Detector, m.Radiation,
				nullableFloat64(m.TemperatureValid, m.Temperature),
				nullableFloat64(m.HumidityValid, m.Humidity),
			)
		}
		sb.WriteString(" ON CONFLICT DO NOTHING")
	case "clickhouse":
		sb.WriteString("INSERT INTO markers (id,doseRate,date,lon,lat,countRate,zoom,speed,trackID,altitude,detector,radiation,temperature,humidity) VALUES ")
		for i, m := range markers {
			if i > 0 {
				sb.WriteString(",")
			}
			if m.ID == 0 {
				m.ID = <-db.idGenerator
				markers[i].ID = m.ID
			}
			sb.WriteString("(")
			for k := 0; k < 14; k++ {
				if k > 0 {
					sb.WriteString(",")
				}
				sb.WriteString(ph(len(args) + k + 1))
			}
			sb.WriteString(")")
			args = append(args,
				m.ID, m.DoseRate, m.Date, m.Lon, m.Lat,
				m.CountRate, m.Zoom, m.Speed, m.TrackID,
				nullableFloat64(m.AltitudeValid, m.Altitude),
				m.Detector, m.Radiation,
				nullableFloat64(m.TemperatureValid, m.Temperature),
				nullableFloat64(m.HumidityValid, m.Humidity),
			)
		}
	default:
		return fmt.Errorf("single-statement bulk unsupported for driver %s", driver)
	}

	if _, err := exec.ExecContext(ctx, sb.String(), args...); err != nil {
		if driver == "duckdb" && duckDBIsConflict(err) {
			// DuckDB occasionally reports conflicts even with ON CONFLICT. We treat that as a
			// benign situation so callers can fall back to the chunked path without losing progress.
			return nil
		}
		return err
	}
	return nil
}

// filterClickHouseNewMarkers weeds out duplicates already persisted in ClickHouse using a pool of
// goroutines. ClickHouse lacks portable ON CONFLICT semantics, so we probe for existing rows in
// parallel and only return markers that still need insertion. Channels replace mutexes to keep the
// synchronization simple and follow "Don't communicate by sharing memory; share memory by
// communicating".
func (db *Database) filterClickHouseNewMarkers(chunk []Marker) ([]Marker, error) {
	if len(chunk) == 0 {
		return nil, nil
	}

	unique := deduplicateMarkers(chunk)
	workers := runtime.NumCPU()
	if workers < 2 {
		workers = 2
	}
	if workers > 8 {
		workers = 8
	}
	if workers > len(unique) {
		workers = len(unique)
	}

	type result struct {
		marker Marker
		err    error
		ok     bool
	}

	jobs := make(chan Marker)
	out := make(chan result)
	stop := make(chan struct{})
	done := make(chan struct{}, workers)

	worker := func() {
		defer func() { done <- struct{}{} }()
		for m := range jobs {
			select {
			case <-stop:
				return
			default:
			}

			exists, err := db.markerExistsClickHouse(m)
			if err != nil {
				select {
				case out <- result{err: err}:
				case <-stop:
				}
				return
			}
			if exists {
				continue
			}
			if m.ID == 0 {
				m.ID = <-db.idGenerator
			}
			select {
			case out <- result{marker: m, ok: true}:
			case <-stop:
				return
			}
		}
	}

	for i := 0; i < workers; i++ {
		go worker()
	}

	go func() {
		defer close(jobs)
		for _, m := range unique {
			select {
			case <-stop:
				return
			case jobs <- m:
			}
		}
	}()

	go func() {
		for i := 0; i < workers; i++ {
			<-done
		}
		close(out)
	}()

	usable := make([]Marker, 0, len(unique))
	for res := range out {
		if res.err != nil {
			close(stop)
			return nil, res.err
		}
		if res.ok {
			usable = append(usable, res.marker)
		}
	}

	return usable, nil
}

// SaveMarkerAtomic inserts a marker and silently ignores duplicates.
//
//   - PostgreSQL (pgx) – опираемся на BIGSERIAL, id не передаём;
//   - SQLite и Chai   – если id == 0, берём следующий из idGenerator.
//     Это устраняет ошибку, когда все агрегатные маркеры имели id-0
//     и вторая вставка ломалась на UNIQUE PRIMARY KEY.
func (db *Database) SaveMarkerAtomic(
	ctx context.Context,
	exec sqlExecutor, m Marker, dbType string,
) error {

	if ctx == nil {
		ctx = context.Background()
	}

	driver := normalizeDBType(dbType)

	switch driver {

	// ──────────────────────────── PostgreSQL (pgx) ───────────
	case "pgx":
		_, err := exec.ExecContext(ctx, `
INSERT INTO markers
      (doseRate,date,lon,lat,countRate,zoom,speed,trackID,altitude,detector,radiation,temperature,humidity)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
ON CONFLICT ON CONSTRAINT markers_unique DO NOTHING`,
			m.DoseRate, m.Date, m.Lon, m.Lat,
			m.CountRate, m.Zoom, m.Speed, m.TrackID,
			nullableFloat64(m.AltitudeValid, m.Altitude),
			m.Detector, m.Radiation,
			nullableFloat64(m.TemperatureValid, m.Temperature),
			nullableFloat64(m.HumidityValid, m.Humidity))
		return err

	case "clickhouse":
		exists, err := db.markerExistsClickHouse(m)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
		if m.ID == 0 {
			m.ID = <-db.idGenerator
		}
		_, err = exec.ExecContext(ctx, `
INSERT INTO markers
      (id,doseRate,date,lon,lat,countRate,zoom,speed,trackID,altitude,detector,radiation,temperature,humidity)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			m.ID, m.DoseRate, m.Date, m.Lon, m.Lat,
			m.CountRate, m.Zoom, m.Speed, m.TrackID,
			nullableFloat64(m.AltitudeValid, m.Altitude),
			m.Detector, m.Radiation,
			nullableFloat64(m.TemperatureValid, m.Temperature),
			nullableFloat64(m.HumidityValid, m.Humidity))
		return err

		// ─────────────────────── SQLite / Chai / другие ─────────
	default:
		if m.ID == 0 {
			// берём следующий уникальный id из генератора
			m.ID = <-db.idGenerator
		}
		_, err := exec.ExecContext(ctx, `
INSERT INTO markers
      (id,doseRate,date,lon,lat,countRate,zoom,speed,trackID,altitude,detector,radiation,temperature,humidity)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT DO NOTHING`,
			m.ID, m.DoseRate, m.Date, m.Lon, m.Lat,
			m.CountRate, m.Zoom, m.Speed, m.TrackID,
			nullableFloat64(m.AltitudeValid, m.Altitude),
			m.Detector, m.Radiation,
			nullableFloat64(m.TemperatureValid, m.Temperature),
			nullableFloat64(m.HumidityValid, m.Humidity))
		if driver == "duckdb" && duckDBIsConflict(err) {
			// DuckDB occasionally reports constraint violations even when ON CONFLICT is
			// present. We treat those as benign so imports do not halt on duplicates.
			return nil
		}
		return err
	}
}

// SyncPostgreSQLSequence resets markers_id_seq to MAX(id)+1 when the sequence has fallen
// behind the table's actual max id. This happens when rows are bulk-loaded with explicit ids
// (e.g. historical Safecast API imports), causing subsequent BIGSERIAL inserts to collide
// on markers_pkey. Safe to call on every startup: it is a no-op when the sequence is ahead.
func (db *Database) SyncPostgreSQLSequence(ctx context.Context, logf func(string, ...any)) {
	if db == nil || db.DB == nil {
		return
	}
	var maxID int64
	if err := db.DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM markers").Scan(&maxID); err != nil {
		logf("sequence sync: could not read MAX(id): %v", err)
		return
	}
	var lastValue int64
	if err := db.DB.QueryRowContext(ctx, "SELECT last_value FROM markers_id_seq").Scan(&lastValue); err != nil {
		logf("sequence sync: could not read sequence: %v", err)
		return
	}
	if maxID >= lastValue {
		newVal := maxID + 1
		if _, err := db.DB.ExecContext(ctx, "SELECT setval('markers_id_seq', $1, true)", newVal); err != nil {
			logf("sequence sync: setval failed: %v", err)
			return
		}
		logf("sequence sync: reset markers_id_seq from %d to %d (MAX id was %d)", lastValue, newVal, maxID)
	}
}

// nullableFloat64 converts optional measurement fields into SQL-friendly values so we
// persist NULL when a sensor never reported altitude, temperature, or humidity.
func nullableFloat64(valid bool, value float64) any {
	if !valid {
		return nil
	}
	return value
}

// markerExistsClickHouse checks for duplicates because MergeTree tables do not enforce unique keys.
// We rely on the same composite uniqueness used for SQLite to keep behaviour consistent.
func (db *Database) markerExistsClickHouse(m Marker) (bool, error) {
	if db == nil || db.DB == nil {
		return false, fmt.Errorf("database unavailable")
	}
	const q = `SELECT 1 FROM markers WHERE doseRate = ? AND date = ? AND lon = ? AND lat = ? AND countRate = ? AND zoom = ? AND speed = ? AND trackID = ? LIMIT 1`
	var one int
	err := db.DB.QueryRow(q,
		m.DoseRate, m.Date, m.Lon, m.Lat,
		m.CountRate, m.Zoom, m.Speed, m.TrackID,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// realtimeExistsClickHouse prevents duplicate realtime rows without relying on UNIQUE constraints.
func (db *Database) realtimeExistsClickHouse(deviceID string, measuredAt int64) (bool, error) {
	if db == nil || db.DB == nil {
		return false, fmt.Errorf("database unavailable")
	}
	const q = `SELECT 1 FROM realtime_measurements WHERE device_id = ? AND measured_at = ? LIMIT 1`
	var one int
	err := db.DB.QueryRow(q, deviceID, measuredAt).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// duckDBIsConflict detects duplicate-key errors reported by DuckDB so callers can retry safely.
// DuckDB tends to use user-facing phrases like "duplicate key" inside a Constraint Error message.
func duckDBIsConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "duplicate key") || strings.Contains(msg, "constraint error") {
		return true
	}

	// DuckDB reports intra-statement collisions with a dedicated error string when
	// multiple rows try to update the same target during ON CONFLICT handling.
	return strings.Contains(msg, "update the same row twice")
}

// InsertRealtimeMeasurement stores live device data and skips duplicates.
// A little copying is better than a little dependency, so we build SQL by hand.
func (db *Database) InsertRealtimeMeasurement(m RealtimeMeasurement, dbType string) error {
	return db.withSerializedConnectionFor(context.Background(), WorkloadRealtime, func(ctx context.Context, conn *sql.DB) error {
		switch strings.ToLower(dbType) {
		case "pgx":
			_, err := conn.ExecContext(ctx, `
INSERT INTO realtime_measurements
      (device_id,transport,device_name,tube,country,value,unit,lat,lon,measured_at,fetched_at,extra)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
ON CONFLICT ON CONSTRAINT realtime_unique DO NOTHING`,
				m.DeviceID, m.Transport, m.DeviceName, m.Tube, m.Country,
				m.Value, m.Unit, m.Lat, m.Lon, m.MeasuredAt, m.FetchedAt, m.Extra)
			return err

		case "duckdb":
			// DuckDB currently refuses to update indexed columns inside an ON CONFLICT branch.
			// To keep markers fresh we replace the row inside a transaction: delete the stale
			// entry and insert the latest reading.  Concurrent writers may collide, so we
			// retry politely when DuckDB reports a duplicate-key race, mirroring "Don't panic"
			// by keeping the logic straightforward and resilient.
			const maxDuckDBRetries = 3
			var lastConflict error

			for attempt := 0; attempt < maxDuckDBRetries; attempt++ {
				tx, err := conn.BeginTx(ctx, nil)
				if err != nil {
					return fmt.Errorf("begin duckdb realtime tx: %w", err)
				}

				if _, execErr := tx.ExecContext(ctx, `DELETE FROM realtime_measurements WHERE device_id = ? AND measured_at = ?`, m.DeviceID, m.MeasuredAt); execErr != nil {
					_ = tx.Rollback()
					return fmt.Errorf("duckdb delete realtime: %w", execErr)
				}

				if _, execErr := tx.ExecContext(ctx, `
INSERT INTO realtime_measurements
      (device_id,transport,device_name,tube,country,value,unit,lat,lon,measured_at,fetched_at,extra)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
					m.DeviceID, m.Transport, m.DeviceName, m.Tube, m.Country,
					m.Value, m.Unit, m.Lat, m.Lon, m.MeasuredAt, m.FetchedAt, m.Extra); execErr != nil {
					_ = tx.Rollback()
					if duckDBIsConflict(execErr) {
						lastConflict = execErr
						continue
					}
					return fmt.Errorf("duckdb insert realtime: %w", execErr)
				}

				if commitErr := tx.Commit(); commitErr != nil {
					_ = tx.Rollback()
					if duckDBIsConflict(commitErr) {
						lastConflict = commitErr
						continue
					}
					return fmt.Errorf("duckdb commit realtime: %w", commitErr)
				}
				return nil
			}
			if lastConflict != nil {
				return fmt.Errorf("duckdb realtime conflict after retries: %w", lastConflict)
			}
			return fmt.Errorf("duckdb realtime conflict without error context")

		case "clickhouse":
			exists, err := db.realtimeExistsClickHouse(m.DeviceID, m.MeasuredAt)
			if err != nil {
				return err
			}
			if exists {
				return nil
			}
			if m.ID == 0 {
				m.ID = <-db.idGenerator
			}
			_, err = conn.ExecContext(ctx, `
INSERT INTO realtime_measurements
      (id,device_id,transport,device_name,tube,country,value,unit,lat,lon,measured_at,fetched_at,extra)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				m.ID, m.DeviceID, m.Transport, m.DeviceName, m.Tube, m.Country,
				m.Value, m.Unit, m.Lat, m.Lon, m.MeasuredAt, m.FetchedAt, m.Extra)
			return err

		default:
			if m.ID == 0 {
				m.ID = <-db.idGenerator
			}
			_, err := conn.ExecContext(ctx, `
INSERT INTO realtime_measurements
      (id,device_id,transport,device_name,tube,country,value,unit,lat,lon,measured_at,fetched_at,extra)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(device_id,measured_at) DO NOTHING`,
				m.ID, m.DeviceID, m.Transport, m.DeviceName, m.Tube, m.Country,
				m.Value, m.Unit, m.Lat, m.Lon, m.MeasuredAt, m.FetchedAt, m.Extra)
			return err
		}
	})
}

// InsertRealtimeMeasurements stores many readings efficiently. For PostgreSQL it
// uses chunked multi-row INSERTs (one round-trip per chunk) so backfilling a
// device's full history doesn't fan out into thousands of serialized writes.
// Other drivers fall back to the per-row path, which is correct if slower.
func (db *Database) InsertRealtimeMeasurements(ms []RealtimeMeasurement, dbType string) error {
	if len(ms) == 0 {
		return nil
	}
	if strings.ToLower(dbType) != "pgx" {
		for _, m := range ms {
			if err := db.InsertRealtimeMeasurement(m, dbType); err != nil {
				return err
			}
		}
		return nil
	}

	const cols = 12
	const chunkRows = 500 // 500*12 = 6000 params, well under Postgres' 65535 limit
	return db.withSerializedConnectionFor(context.Background(), WorkloadRealtime, func(ctx context.Context, conn *sql.DB) error {
		for start := 0; start < len(ms); start += chunkRows {
			end := start + chunkRows
			if end > len(ms) {
				end = len(ms)
			}
			chunk := ms[start:end]

			var sb strings.Builder
			sb.WriteString(`INSERT INTO realtime_measurements (device_id,transport,device_name,tube,country,value,unit,lat,lon,measured_at,fetched_at,extra) VALUES `)
			args := make([]any, 0, len(chunk)*cols)
			for i, m := range chunk {
				if i > 0 {
					sb.WriteByte(',')
				}
				base := i * cols
				fmt.Fprintf(&sb, "($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
					base+1, base+2, base+3, base+4, base+5, base+6,
					base+7, base+8, base+9, base+10, base+11, base+12)
				args = append(args, m.DeviceID, m.Transport, m.DeviceName, m.Tube, m.Country,
					m.Value, m.Unit, m.Lat, m.Lon, m.MeasuredAt, m.FetchedAt, m.Extra)
			}
			sb.WriteString(` ON CONFLICT ON CONSTRAINT realtime_unique DO NOTHING`)

			if _, err := conn.ExecContext(ctx, sb.String(), args...); err != nil {
				return fmt.Errorf("batch insert realtime: %w", err)
			}
		}
		return nil
	})
}

// GetLatestRealtimeByBounds returns the newest reading per device within bounds.
// We keep SQL portable and filter duplicates in Go, following "Clear is better than clever".
func (db *Database) GetLatestRealtimeByBounds(ctx context.Context, minLat, minLon, maxLat, maxLon float64, dbType string) ([]Marker, error) {
	var query string
	switch strings.ToLower(dbType) {
	case "pgx", "duckdb":
		query = `
SELECT id,device_id,transport,device_name,tube,country,value,unit,lat,lon,measured_at,extra
FROM realtime_measurements
WHERE lat BETWEEN $1 AND $2 AND lon BETWEEN $3 AND $4 AND measured_at >= $5
ORDER BY device_id,fetched_at DESC;`
	default:
		query = `
SELECT id,device_id,transport,device_name,tube,country,value,unit,lat,lon,measured_at,extra
FROM realtime_measurements
WHERE lat BETWEEN ? AND ? AND lon BETWEEN ? AND ? AND measured_at >= ?
ORDER BY device_id,fetched_at DESC;`
	}

	var out []Marker
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, serializedWaitFloor)
	defer cancel()

	err := db.withSerializedConnectionFor(ctx, WorkloadWebRead, func(jobCtx context.Context, conn *sql.DB) error {
		// Viewports range from a street to the whole world. Cache the types,
		// but let PostgreSQL plan for the current bounds and cutoff each time.
		var args []any
		if strings.EqualFold(dbType, "pgx") {
			args = append(args, pgx.QueryExecModeCacheDescribe)
		}
		cutoff := time.Now().Add(-24 * time.Hour).Unix()
		args = append(args, minLat, maxLat, minLon, maxLon, cutoff)
		rows, err := conn.QueryContext(jobCtx, query, args...)
		if err != nil {
			return fmt.Errorf("query realtime: %w", err)
		}
		defer rows.Close()

		now := time.Now().Unix()
		const daySeconds = int64((24 * time.Hour) / time.Second)

		seen := make(map[string]bool)
		for rows.Next() {
			var (
				rowID                                        int64
				id, transport, name, tube, country, extraRaw string
				val                                          float64
				unit                                         string
				lat, lon                                     float64
				measured                                     int64
			)
			if err := rows.Scan(&rowID, &id, &transport, &name, &tube, &country, &val, &unit, &lat, &lon, &measured, &extraRaw); err != nil {
				return fmt.Errorf("scan realtime: %w", err)
			}
			if lat == 0 && lon == 0 {
				continue // skip bogus locations at the equator
			}
			if val <= 0 {
				continue // ignore non-positive readings
			}
			if now-measured > daySeconds {
				continue // drop devices that have been silent for more than a day
			}
			if seen[id] {
				continue // keep the newest reading only once per device
			}

			var (
				doseRate float64
				ok       bool
			)
			if realtimeConverter != nil {
				doseRate, ok = realtimeConverter(val, unit)
			}
			if !ok {
				continue
			}

			var extras map[string]float64
			trimmed := strings.TrimSpace(extraRaw)
			if trimmed != "" {
				if err := json.Unmarshal([]byte(trimmed), &extras); err != nil {
					log.Printf("parse realtime extra for %s: %v", id, err)
				}
			}

			seen[id] = true
			marker := Marker{
				ID:         rowID,
				DoseRate:   doseRate,
				Date:       measured,
				Lon:        lon,
				Lat:        lat,
				CountRate:  0,
				Zoom:       0,
				Speed:      -1,
				TrackID:    "live:" + id,
				DeviceID:   id,
				DeviceName: name,
				Transport:  transport,
				Tube:       tube,
				Country:    country,
				LiveExtra:  extras,
			}
			out = append(out, marker)
		}

		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate realtime: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetRealtimeHistory returns all realtime measurements for a device since the requested timestamp.
// Callers can reuse the raw transport/name metadata to describe the sensor while charting the values.
func (db *Database) GetRealtimeHistory(deviceID string, since int64, dbType string) ([]RealtimeMeasurement, error) {
	if deviceID == "" {
		return nil, fmt.Errorf("device id required")
	}

	var query string
	switch strings.ToLower(dbType) {
	case "pgx", "duckdb":
		query = `
SELECT device_id,transport,device_name,tube,country,value,unit,lat,lon,measured_at,fetched_at,extra
FROM realtime_measurements
WHERE device_id = $1 AND measured_at >= $2
ORDER BY measured_at ASC;`
	default:
		query = `
SELECT device_id,transport,device_name,tube,country,value,unit,lat,lon,measured_at,fetched_at,extra
FROM realtime_measurements
WHERE device_id = ? AND measured_at >= ?
ORDER BY measured_at ASC;`
	}

	var out []RealtimeMeasurement
	err := db.withSerializedConnectionFor(context.Background(), WorkloadWebRead, func(ctx context.Context, conn *sql.DB) error {
		rows, err := conn.QueryContext(ctx, query, deviceID, since)
		if err != nil {
			return fmt.Errorf("realtime history: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var m RealtimeMeasurement
			if err := rows.Scan(
				&m.DeviceID,
				&m.Transport,
				&m.DeviceName,
				&m.Tube,
				&m.Country,
				&m.Value,
				&m.Unit,
				&m.Lat,
				&m.Lon,
				&m.MeasuredAt,
				&m.FetchedAt,
				&m.Extra,
			); err != nil {
				return fmt.Errorf("scan realtime history: %w", err)
			}
			out = append(out, m)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate realtime history: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PromoteStaleRealtime moves device histories from the realtime table into the
// regular markers table when a device has been offline for more than a day and
// changed its position.  This keeps long tracks for mobile devices while
// leaving stationary sensors in place.  The cutoff value is a Unix timestamp
// (seconds) – any device whose newest fetched_at is older is eligible.
func (db *Database) PromoteStaleRealtime(cutoff int64, dbType string) error {
	var ids []string
	gatherErr := db.withSerializedConnectionFor(context.Background(), WorkloadArchive, func(ctx context.Context, conn *sql.DB) error {
		var q string
		switch strings.ToLower(dbType) {
		case "pgx", "duckdb":
			q = `SELECT device_id FROM realtime_measurements GROUP BY device_id HAVING max(fetched_at) <= $1`
		default:
			q = `SELECT device_id FROM realtime_measurements GROUP BY device_id HAVING max(fetched_at) <= ?`
		}

		rows, err := conn.QueryContext(ctx, q, cutoff)
		if err != nil {
			return fmt.Errorf("stale list: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return fmt.Errorf("scan stale: %w", err)
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if gatherErr != nil {
		return gatherErr
	}

	ctx := context.Background()

	// PostgreSQL rejects "?" placeholders, so we pre-render the VALUES list with the
	// correct placeholder syntax for the current driver once and reuse it for every
	// realtime marker promotion. This keeps the insert statement portable without
	// sprinkling switch statements through the loop.
	var staleMarkerInsert string
	{
		// Keep the placeholder count aligned with the 19 insert columns so drivers
		// never see mismatched argument errors when reusing the rendered statement.
		ph := make([]string, 19)
		for i := range ph {
			ph[i] = placeholder(db.Driver, i+1)
		}
		staleMarkerInsert = fmt.Sprintf(`
INSERT INTO markers
      (id,doseRate,date,lon,lat,countRate,zoom,speed,trackID,altitude,detector,radiation,temperature,humidity,device_id,transport,device_name,tube,country)
VALUES (%s)`, strings.Join(ph, ","))
	}
	for _, id := range ids {
		ms, err := db.fetchRealtimeByDevice(id, dbType)
		if err != nil {
			return err
		}
		if !moved(ms) {
			continue
		}

		if err := db.withSerializedConnectionFor(ctx, WorkloadArchive, func(ctx context.Context, conn *sql.DB) error {
			var tx *sql.Tx
			var exec sqlExecutor
			switch db.Driver {
			case "pgx":
				var err error
				tx, err = conn.BeginTx(ctx, nil)
				if err != nil {
					return fmt.Errorf("begin tx: %w", err)
				}
				exec = tx
			default:
				exec = conn
			}

			for _, m := range ms {
				var (
					doseRate float64
					ok       bool
				)
				if realtimeConverter != nil {
					doseRate, ok = realtimeConverter(m.Value, m.Unit)
				}
				if !ok {
					continue
				}

				markerID := <-db.idGenerator
				trackID := "live:" + m.DeviceID
				if _, err := exec.ExecContext(ctx, staleMarkerInsert,
					markerID, doseRate, m.MeasuredAt, m.Lon, m.Lat,
					0, 0, -1, trackID,
					nil, "", "", nil, nil,
					m.DeviceID, m.Transport, m.DeviceName, m.Tube, m.Country,
				); err != nil {
					if tx != nil {
						_ = tx.Rollback()
					}
					return fmt.Errorf("insert stale marker: %w", err)
				}
			}

			if err := db.deleteRealtimeDevice(exec, id, dbType); err != nil {
				if tx != nil {
					_ = tx.Rollback()
				}
				return err
			}

			if tx != nil {
				if err := tx.Commit(); err != nil {
					_ = tx.Rollback()
					return fmt.Errorf("commit promote: %w", err)
				}
			}

			return nil
		}); err != nil {
			return err
		}
	}

	return nil
}

// fetchRealtimeByDevice returns all realtime rows for a given device.
func (db *Database) fetchRealtimeByDevice(id, dbType string) ([]RealtimeMeasurement, error) {
	var q string
	switch strings.ToLower(dbType) {
	case "pgx", "duckdb":
		q = `SELECT device_id,transport,value,unit,lat,lon,measured_at,fetched_at FROM realtime_measurements WHERE device_id=$1`
	default:
		q = `SELECT device_id,transport,value,unit,lat,lon,measured_at,fetched_at FROM realtime_measurements WHERE device_id=?`
	}
	var out []RealtimeMeasurement
	err := db.withSerializedConnectionFor(context.Background(), WorkloadRealtime, func(ctx context.Context, conn *sql.DB) error {
		rows, err := conn.QueryContext(ctx, q, id)
		if err != nil {
			return fmt.Errorf("fetch realtime: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var m RealtimeMeasurement
			if err := rows.Scan(&m.DeviceID, &m.Transport, &m.Value, &m.Unit, &m.Lat, &m.Lon, &m.MeasuredAt, &m.FetchedAt); err != nil {
				return fmt.Errorf("scan realtime row: %w", err)
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// deleteRealtimeDevice removes all realtime rows for the given device.
func (db *Database) deleteRealtimeDevice(exec sqlExecutor, id, dbType string) error {
	var q string
	switch strings.ToLower(dbType) {
	case "pgx", "duckdb":
		q = `DELETE FROM realtime_measurements WHERE device_id=$1`
	default:
		q = `DELETE FROM realtime_measurements WHERE device_id=?`
	}
	_, err := exec.Exec(q, id)
	return err
}

// moved reports whether a set of realtime measurements changed location.
// A tiny epsilon avoids floating‑point noise.
func moved(ms []RealtimeMeasurement) bool {
	if len(ms) == 0 {
		return false
	}
	const eps = 0.0001
	baseLat, baseLon := ms[0].Lat, ms[0].Lon
	for _, m := range ms[1:] {
		if math.Abs(m.Lat-baseLat) > eps || math.Abs(m.Lon-baseLon) > eps {
			return true
		}
	}
	return false
}

// sqlExecutor is satisfied by both *sql.Tx and *sql.DB while carrying context-aware
// execution so imports can cancel long statements on timeout.
type sqlExecutor interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
}

// GetMarkersByZoomAndBounds retrieves markers filtered by zoom level and geographical bounds.
// The caller supplies a context so web requests can cancel ongoing scans and free the serialized
// DuckDB lane for imports while still bounding the maximum wait via WithTimeout.
func (db *Database) GetMarkersByZoomAndBounds(ctx context.Context, zoom int, minLat, minLon, maxLat, maxLon float64, dbType string) ([]Marker, error) {
	// The helper below keeps all marker lookups flowing through the serialized
	// pipeline. This mirrors the Go proverb "Don't communicate by sharing
	// memory; share memory by communicating" by letting the channel scheduler
	// juggle imports and web reads without mutexes.
	spatialWhere, _ := buildSpatialWhereClause(dbType, 2)
	where := fmt.Sprintf("zoom = %s AND %s", placeholder(dbType, 1), spatialWhere)

	var args []interface{}
	if strings.ToLower(dbType) == "pgx" {
		// PostGIS: zoom, minLon, minLat, maxLon, maxLat
		args = []interface{}{zoom, minLon, minLat, maxLon, maxLat}
	} else {
		// Standard: zoom, minLat, maxLat, minLon, maxLon
		args = []interface{}{zoom, minLat, maxLat, minLon, maxLon}
	}
	return db.queryMarkers(ctx, where, args, dbType, WorkloadWebRead)
}

// GetMarkersByTrackID retrieves markers filtered by trackID.
func (db *Database) GetMarkersByTrackID(ctx context.Context, trackID string, dbType string) ([]Marker, error) {
	where := fmt.Sprintf("trackID = %s",
		placeholder(dbType, 1))

	return db.queryMarkers(ctx, where, []interface{}{trackID}, dbType, WorkloadWebRead)
}

// GetMarkersByTrackIDAndBounds retrieves markers filtered by trackID and geographical bounds.
func (db *Database) GetMarkersByTrackIDAndBounds(ctx context.Context, trackID string, minLat, minLon, maxLat, maxLon float64, dbType string) ([]Marker, error) {
	spatialWhere, _ := buildSpatialWhereClause(dbType, 2)
	where := fmt.Sprintf("trackID = %s AND %s", placeholder(dbType, 1), spatialWhere)

	var args []interface{}
	if strings.ToLower(dbType) == "pgx" {
		// PostGIS: trackID, minLon, minLat, maxLon, maxLat
		args = []interface{}{trackID, minLon, minLat, maxLon, maxLat}
	} else {
		// Standard: trackID, minLat, maxLat, minLon, maxLon
		args = []interface{}{trackID, minLat, maxLat, minLon, maxLon}
	}
	return db.queryMarkers(ctx, where, args, dbType, WorkloadWebRead)
}

// GetMarkersByTrackIDZoomAndBounds исправленный вариант
func (db *Database) GetMarkersByTrackIDZoomAndBounds(
	ctx context.Context,
	trackID string,
	zoom int,
	minLat, minLon, maxLat, maxLon float64,
	dbType string,
) ([]Marker, error) {
	spatialWhere, _ := buildSpatialWhereClause(dbType, 3)
	where := fmt.Sprintf("trackID = %s AND zoom = %s AND %s",
		placeholder(dbType, 1), placeholder(dbType, 2), spatialWhere)

	var args []interface{}
	if strings.ToLower(dbType) == "pgx" {
		// PostGIS: trackID, zoom, minLon, minLat, maxLon, maxLat
		args = []interface{}{trackID, zoom, minLon, minLat, maxLon, maxLat}
	} else {
		// Standard: trackID, zoom, minLat, maxLat, minLon, maxLon
		args = []interface{}{trackID, zoom, minLat, maxLat, minLon, maxLon}
	}
	return db.queryMarkers(ctx, where, args, dbType, WorkloadWebRead)
}

// SpeedRange задаёт замкнутый диапазон [Min, Max] скорости.
type SpeedRange struct{ Min, Max float64 }

// GetMarkersByZoomBoundsSpeed — z/bounds/date/speed фильтр.
// Мини-оптимизация: если несколько speedRanges образуют один непрерывный
// интервал, склеиваем их в ОДИН "speed BETWEEN lo AND hi", чтобы планировщик
// использовал составной индекс (zoom,lat,lon,speed).
func (db *Database) GetMarkersByZoomBoundsSpeed(
	ctx context.Context,
	zoom int,
	minLat, minLon, maxLat, maxLon float64,
	dateFrom, dateTo int64,
	speedRanges []SpeedRange,
	dbType string,
) ([]Marker, error) {

	var (
		sb   strings.Builder
		args []interface{}
	)

	// ---- обязательные условия -----------------------------------
	sb.WriteString("zoom = " + placeholder(dbType, len(args)+1))
	args = append(args, zoom)

	// Use spatial helper for optimal PostGIS index usage
	spatialWhere, _ := buildSpatialWhereClause(dbType, len(args)+1)
	sb.WriteString(" AND " + spatialWhere)
	if strings.ToLower(dbType) == "pgx" {
		// PostGIS: minLon, minLat, maxLon, maxLat
		args = append(args, minLon, minLat, maxLon, maxLat)
	} else {
		// Standard: minLat, maxLat, minLon, maxLon
		args = append(args, minLat, maxLat, minLon, maxLon)
	}

	// ---- фильтр по времени (опционально) ------------------------
	if dateFrom > 0 {
		sb.WriteString(" AND date >= " + placeholder(dbType, len(args)+1))
		args = append(args, dateFrom)
	}
	if dateTo > 0 {
		sb.WriteString(" AND date <= " + placeholder(dbType, len(args)+1))
		args = append(args, dateTo)
	}

	// ---- скорость: склейка смежных диапазонов в один BETWEEN ----
	if len(speedRanges) > 0 {
		if ok, lo, hi := mergeContinuousRanges(speedRanges); ok {
			sb.WriteString(" AND speed BETWEEN " + placeholder(dbType, len(args)+1) + " AND " + placeholder(dbType, len(args)+2))
			args = append(args, lo, hi)
		} else {
			// Непрерывной склейки нет → оставляем OR-цепочку (старое поведение).
			sb.WriteString(" AND (")
			for i, r := range speedRanges {
				if i > 0 {
					sb.WriteString(" OR ")
				}
				sb.WriteString("speed BETWEEN " + placeholder(dbType, len(args)+1) + " AND " + placeholder(dbType, len(args)+2))
				args = append(args, r.Min, r.Max)
			}
			sb.WriteString(")")
		}
	}

	return db.queryMarkers(ctx, sb.String(), args, dbType, WorkloadWebRead)
}

// ------------------------------------------------------------------
// GetMarkersByTrackIDZoomBoundsSpeed
// ------------------------------------------------------------------
// Selects markers that belong to a single track, lie inside the given
// viewport, match the requested zoom level and fall into at least one
// of the supplied speed ranges.
//
//   - trackID         – UUID or any unique identifier of the track.
//   - zoom            – current Leaflet/XYZ-tile zoom level.
//   - minLat/minLon   – south-west corner of the requested bounding box.
//   - maxLat/maxLon   – north-east corner of the requested bounding box.
//   - speedRanges     – zero, one or many closed intervals [Min, Max] m/s.
//     Empty → no speed filter at all.
//   - dbType          – "pgx" → PostgreSQL dollar-placeholders ($1,$2,…),
//     anything else → use "?" (SQLite, Chai, MySQL…).
//
// The function never locks—concurrency is achieved by running each call
// in its own goroutine and passing the result through a channel if the
// caller needs to merge several queries.
//
// It relies solely on the standard         database/sql     package.
// Та же оптимизация: склейка непрерывных speedRanges в один BETWEEN.

func (db *Database) GetMarkersByTrackIDZoomBoundsSpeed(
	ctx context.Context,
	trackID string,
	zoom int,
	minLat, minLon, maxLat, maxLon float64,
	dateFrom, dateTo int64,
	speedRanges []SpeedRange,
	dbType string,
) ([]Marker, error) {

	var (
		sb   strings.Builder
		args []interface{}
	)

	sb.WriteString("trackID = " + placeholder(dbType, len(args)+1))
	args = append(args, trackID)

	sb.WriteString(" AND zoom = " + placeholder(dbType, len(args)+1))
	args = append(args, zoom)

	// Use spatial helper for optimal PostGIS index usage
	spatialWhere, _ := buildSpatialWhereClause(dbType, len(args)+1)
	sb.WriteString(" AND " + spatialWhere)
	if strings.ToLower(dbType) == "pgx" {
		// PostGIS: minLon, minLat, maxLon, maxLat
		args = append(args, minLon, minLat, maxLon, maxLat)
	} else {
		// Standard: minLat, maxLat, minLon, maxLon
		args = append(args, minLat, maxLat, minLon, maxLon)
	}

	if dateFrom > 0 {
		sb.WriteString(" AND date >= " + placeholder(dbType, len(args)+1))
		args = append(args, dateFrom)
	}
	if dateTo > 0 {
		sb.WriteString(" AND date <= " + placeholder(dbType, len(args)+1))
		args = append(args, dateTo)
	}

	if len(speedRanges) > 0 {
		if ok, lo, hi := mergeContinuousRanges(speedRanges); ok {
			sb.WriteString(" AND speed BETWEEN " + placeholder(dbType, len(args)+1) + " AND " + placeholder(dbType, len(args)+2))
			args = append(args, lo, hi)
		} else {
			sb.WriteString(" AND (")
			for i, r := range speedRanges {
				if i > 0 {
					sb.WriteString(" OR ")
				}
				sb.WriteString("speed BETWEEN " + placeholder(dbType, len(args)+1) + " AND " + placeholder(dbType, len(args)+2))
				args = append(args, r.Min, r.Max)
			}
			sb.WriteString(")")
		}
	}

	return db.queryMarkers(ctx, sb.String(), args, dbType, WorkloadWebRead)
}

// queryMarkers runs a SELECT against the markers table using the serialized pipeline so
// that live writes and heavy imports cannot starve web readers. A shared scanner keeps
// the call sites compact while still returning fully populated Marker structs.
func (db *Database) queryMarkers(ctx context.Context, where string, args []interface{}, dbType string, lane WorkloadKind) ([]Marker, error) {
	var hasSpectrumExpr string
	var selectColumns string

	if strings.ToLower(dbType) == "pgx" {
		// PostgreSQL: use lowercase column names (PostgreSQL folds unquoted identifiers to lowercase)
		hasSpectrumExpr = "COALESCE(has_spectrum, FALSE) AS has_spectrum"
		selectColumns = `id,doserate,date,lon,lat,countrate,zoom,COALESCE(speed, 0) AS speed,trackid,
                         COALESCE(altitude, 0) AS altitude,
                         COALESCE(detector, '') AS detector,
                         COALESCE(radiation, '') AS radiation,
                         COALESCE(temperature, 0) AS temperature,
                         COALESCE(humidity, 0) AS humidity,
                         airborne, COALESCE(xray, FALSE) AS xray`
	} else if strings.ToLower(dbType) == "duckdb" {
		hasSpectrumExpr = "COALESCE(has_spectrum, FALSE) AS has_spectrum"
		selectColumns = `id,doseRate,date,lon,lat,countRate,zoom,COALESCE(speed, 0) AS speed,trackID,
                         COALESCE(altitude, 0) AS altitude,
                         COALESCE(detector, '') AS detector,
                         COALESCE(radiation, '') AS radiation,
                         COALESCE(temperature, 0) AS temperature,
                         COALESCE(humidity, 0) AS humidity,
                         airborne, COALESCE(xray, FALSE) AS xray`
	} else {
		hasSpectrumExpr = "COALESCE(has_spectrum, 0) AS has_spectrum"
		selectColumns = `id,doseRate,date,lon,lat,countRate,zoom,COALESCE(speed, 0) AS speed,trackID,
                         COALESCE(altitude, 0) AS altitude,
                         COALESCE(detector, '') AS detector,
                         COALESCE(radiation, '') AS radiation,
                         COALESCE(temperature, 0) AS temperature,
                         COALESCE(humidity, 0) AS humidity,
                         airborne, COALESCE(xray, FALSE) AS xray`
	}

	query := fmt.Sprintf(`SELECT %s,
                                     %s
                              FROM markers WHERE %s;`, selectColumns, hasSpectrumExpr, where)

	var out []Marker

	if ctx == nil {
		ctx = context.Background()
	}
	// Bound the time each read spends holding the single DuckDB connection so map refreshes
	// cannot pause long-running imports indefinitely. We still reuse the request context so
	// disconnects release the lane immediately.
	ctx, cancel := context.WithTimeout(ctx, serializedWaitFloor)
	defer cancel()

	err := db.withSerializedConnectionFor(ctx, lane, func(jobCtx context.Context, conn *sql.DB) error {
		rows, err := conn.QueryContext(jobCtx, query, args...)
		if err != nil {
			return fmt.Errorf("query markers: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var m Marker
			var hasSpectrum interface{}
			if err := rows.Scan(&m.ID, &m.DoseRate, &m.Date, &m.Lon, &m.Lat,
				&m.CountRate, &m.Zoom, &m.Speed, &m.TrackID,
				&m.Altitude, &m.Detector, &m.Radiation, &m.Temperature, &m.Humidity, &m.Airborne, &m.BaggageScan, &hasSpectrum); err != nil {
				return fmt.Errorf("scan markers: %w", err)
			}
			// Convert has_spectrum to boolean
			if strings.ToLower(dbType) == "pgx" || strings.ToLower(dbType) == "duckdb" {
				if b, ok := hasSpectrum.(bool); ok {
					m.HasSpectrum = b
				} else if b, ok := hasSpectrum.([]uint8); ok && len(b) > 0 {
					m.HasSpectrum = string(b) == "t" || string(b) == "1"
				}
			} else {
				if i, ok := hasSpectrum.(int64); ok {
					m.HasSpectrum = i != 0
				} else if i, ok := hasSpectrum.(int); ok {
					m.HasSpectrum = i != 0
				}
			}
			out = append(out, m)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate markers: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// placeholder keeps SQL assembly consistent across callers so PostgreSQL dollar
// placeholders stay in sync with SQLite-style question marks. Keeping it near the
// query helper reduces repeated switch statements.
func placeholder(dbType string, n int) string {
	if strings.ToLower(dbType) == "pgx" {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

// buildSpatialWhereClause builds a WHERE clause for spatial bounds filtering.
// For PostgreSQL (pgx), it uses PostGIS ST_Intersects with && bounding box operator
// for optimal GIST index usage. For other databases, it uses lat/lon BETWEEN clauses.
// Returns the WHERE clause fragment and the number of placeholders used.
func buildSpatialWhereClause(dbType string, startPlaceholder int) (string, int) {
	if strings.ToLower(dbType) == "pgx" {
		// Use PostGIS spatial index: && for bounding box check, ST_Intersects for exact check
		// Parameters: minLon, minLat, maxLon, maxLat (ST_MakeEnvelope order)
		return fmt.Sprintf("geom && ST_MakeEnvelope(%s, %s, %s, %s, 4326) AND ST_Intersects(geom, ST_MakeEnvelope(%s, %s, %s, %s, 4326))",
				placeholder(dbType, startPlaceholder),    // minLon
				placeholder(dbType, startPlaceholder+1),  // minLat
				placeholder(dbType, startPlaceholder+2),  // maxLon
				placeholder(dbType, startPlaceholder+3),  // maxLat
				placeholder(dbType, startPlaceholder),    // minLon (for ST_Intersects)
				placeholder(dbType, startPlaceholder+1),  // minLat (for ST_Intersects)
				placeholder(dbType, startPlaceholder+2),  // maxLon (for ST_Intersects)
				placeholder(dbType, startPlaceholder+3)), // maxLat (for ST_Intersects)
			4 // 4 parameters: minLon, minLat, maxLon, maxLat
	}
	// For non-PostgreSQL databases, use standard lat/lon BETWEEN
	return fmt.Sprintf("lat BETWEEN %s AND %s AND lon BETWEEN %s AND %s",
			placeholder(dbType, startPlaceholder),    // minLat
			placeholder(dbType, startPlaceholder+1),  // maxLat
			placeholder(dbType, startPlaceholder+2),  // minLon
			placeholder(dbType, startPlaceholder+3)), // maxLon
		4 // 4 parameters: minLat, maxLat, minLon, maxLon
}

// DetectExistingTrackID scans the first incoming markers and tries to
// recognise an already-stored track.
// If ≥ threshold identical markers (lat,lon,date,doseRate) point to the
// same TrackID, that TrackID is returned; otherwise an empty string is returned.
//
// – Works with any SQL driver: only simple equality, no vendor features.
// – No mutexes: each call owns its slice and DB handle is concurrency-safe.
// – Follows the “return early” advice: exits as soon as threshold is reached.
func (db *Database) DetectExistingTrackID(
	markers []Marker, // freshly-parsed markers (any zoom)
	threshold int, // how many identical points constitute identity
	dbType string, // "pgx" | "sqlite" | "chai" | …
) (string, error) {

	if len(markers) == 0 {
		return "", nil // nothing to compare
	}
	if threshold <= 0 {
		threshold = 10 // sane default
	}

	// We deduplicate probe points so the SQL planner works on the minimal set
	// of equality comparisons. This keeps the generated OR chain compact and
	// reduces needless aggregation work on engines that are already busy
	// serving inserts.
	type identityPoint struct {
		lat, lon float64
		date     int64
		dose     float64
	}
	seen := make(map[identityPoint]struct{})
	unique := make([]identityPoint, 0, len(markers))
	for _, m := range markers {
		p := identityPoint{lat: m.Lat, lon: m.Lon, date: m.Date, dose: m.DoseRate}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		unique = append(unique, p)
	}
	if len(unique) == 0 {
		return "", nil
	}

	// Collect chunked work over a channel so we stay faithful to the project
	// rule “share memory by communicating”. Each chunk translates into a
	// single SQL statement, dramatically lowering round-trips for the pure-Go
	// Chai driver while remaining portable for other engines.
	const maxChunk = 32
	chunkSize := maxChunk
	if len(unique) < chunkSize {
		chunkSize = len(unique)
	}
	chunks := make(chan []identityPoint)
	done := make(chan struct{})
	go func(points []identityPoint, size int, stop <-chan struct{}) {
		defer close(chunks)
		for start := 0; start < len(points); start += size {
			end := start + size
			if end > len(points) {
				end = len(points)
			}
			select {
			case <-stop:
				return
			case chunks <- points[start:end]:
			}
		}
	}(unique, chunkSize, done)
	defer close(done)

	totals := make(map[string]int) // TrackID → aggregated identical hits
	engine := strings.ToLower(dbType)

	for block := range chunks {
		if len(block) == 0 {
			continue
		}

		var sb strings.Builder
		// We write the SELECT+GROUP BY statement by hand so we can reuse it
		// for every engine without relying on vendor-specific helpers.
		//
		// Each probe point gets its own SUM(CASE WHEN ...) column so we can
		// tell how many *distinct* probe points a candidate trackID actually
		// contains, rather than a raw COUNT(*) of matching rows. A track that
		// happens to store many duplicate/near-duplicate rows for the same
		// single point must not be able to satisfy the threshold on its own —
		// that previously caused unrelated drives to be merged into one
		// trackID (see #azumat-track-merge-bug).
		sb.WriteString("SELECT trackID")

		args := make([]interface{}, 0, len(block)*8)
		argPos := 0
		ph := func() string {
			argPos++
			if engine == "pgx" {
				return fmt.Sprintf("$%d", argPos)
			}
			return "?"
		}

		// Each condition needs its own fresh placeholders (and matching args)
		// in both the WHERE clause and its CASE column: "?" placeholders bind
		// positionally, so reusing the same text in two places would require
		// the same value to satisfy two independent slots.
		var where strings.Builder
		for i, point := range block {
			if i > 0 {
				where.WriteString(" OR ")
			}
			whereCond := fmt.Sprintf("(lat = %s AND lon = %s AND date = %s AND doseRate = %s)",
				ph(), ph(), ph(), ph())
			args = append(args, point.lat, point.lon, point.date, point.dose)
			where.WriteString(whereCond)

			caseCond := fmt.Sprintf("(lat = %s AND lon = %s AND date = %s AND doseRate = %s)",
				ph(), ph(), ph(), ph())
			args = append(args, point.lat, point.lon, point.date, point.dose)
			sb.WriteString(fmt.Sprintf(", SUM(CASE WHEN %s THEN 1 ELSE 0 END)", caseCond))
		}

		sb.WriteString(" FROM markers WHERE ")
		sb.WriteString(where.String())
		sb.WriteString(" GROUP BY trackID")

		rows, err := db.DB.Query(sb.String(), args...)
		if err != nil {
			return "", fmt.Errorf("DetectExistingTrackID bulk: %w", err)
		}

		for rows.Next() {
			counts := make([]sql.NullInt64, len(block))
			dest := make([]interface{}, len(block)+1)
			var tid string
			dest[0] = &tid
			for i := range counts {
				dest[i+1] = &counts[i]
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return "", fmt.Errorf("DetectExistingTrackID scan: %w", err)
			}
			distinctMatched := 0
			for _, c := range counts {
				if c.Valid && c.Int64 > 0 {
					distinctMatched++
				}
			}
			totals[tid] += distinctMatched
			if totals[tid] >= threshold {
				rows.Close()
				return tid, nil // FOUND!
			}
		}

		if err := rows.Err(); err != nil {
			rows.Close()
			return "", fmt.Errorf("DetectExistingTrackID rows: %w", err)
		}
		rows.Close()
	}

	return "", nil // unique track — safe to create a new one
}

// mergeContinuousRanges tries to collapse several [Min,Max] speed ranges
// into a single continuous interval [lo,hi]. If there is any gap between
// input ranges, returns ok=false and the caller must fall back to "(... OR ...)".
//
// Why:
//   - A single "speed BETWEEN lo AND hi" helps the planner use a composite
//     (zoom,lat,lon,speed) index;
//   - The default UI state (car+ped) forms a continuous [0..70] interval,
//     so most queries become index-friendly immediately.
func mergeContinuousRanges(rr []SpeedRange) (ok bool, lo, hi float64) {
	if len(rr) == 0 {
		return false, 0, 0
	}
	// Work on a copy; keep caller's slice intact.
	r := append([]SpeedRange(nil), rr...)
	sort.Slice(r, func(i, j int) bool { return r[i].Min < r[j].Min })

	lo, hi = r[0].Min, r[0].Max
	for i := 1; i < len(r); i++ {
		// "Adjacent or overlapping" counts as continuous.
		// We allow tiny numeric jitter (eps) for floats.
		const eps = 1e-9
		if r[i].Min <= hi+eps {
			if r[i].Max > hi {
				hi = r[i].Max
			}
			continue
		}
		// Found a gap → cannot merge into a single interval.
		return false, 0, 0
	}
	return true, lo, hi
}
