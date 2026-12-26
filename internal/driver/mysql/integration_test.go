package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/iamnikolie/svidoq/internal/datasource"
	"github.com/iamnikolie/svidoq/internal/tunnel"
	"github.com/iamnikolie/svidoq/internal/tunnel/sshtest"
)

// These tests need a real server. They are skipped unless SVIDOQ_TEST_DSN is
// set, so `go test ./...` stays hermetic in CI and on a laptop:
//
//	docker run -d --name svidoq-test -e MYSQL_ROOT_PASSWORD=testpw \
//	  -e MYSQL_DATABASE=billing -p 13399:3306 mysql:8.4
//	SVIDOQ_TEST_DSN='root:testpw@tcp(127.0.0.1:13399)/billing?parseTime=true' go test ./...
//
// With SVIDOQ_TEST_VIA_SSH=1 every connection — the queries, the PROCESSLIST
// probes and KILL QUERY — goes through an in-process SSH server that permits
// only the DSN's address, the way a forward-only account would.
func testDB(t *testing.T) *DB { return testDBNamed(t, "billing") }

// testDBNamed is testDB on another database of the same server.
func testDBNamed(t *testing.T, database string) *DB {
	t.Helper()

	dsn := os.Getenv("SVIDOQ_TEST_DSN")
	if dsn == "" {
		t.Skip("set SVIDOQ_TEST_DSN to run integration tests")
	}

	dsn = strings.Replace(dsn, "/billing", "/"+database, 1)

	var via Transport

	if os.Getenv("SVIDOQ_TEST_VIA_SSH") != "" {
		cfg, err := mysqldriver.ParseDSN(dsn)
		if err != nil {
			t.Fatalf("parse dsn: %v", err)
		}

		f := sshtest.New(t, cfg.Addr)
		via = tunnel.New(f.Config, 5*time.Second)

		// Cleanups run last-in first-out: this one runs after db.Close.
		t.Cleanup(func() {
			if n := len(f.Server.Stats().Channels); n == 0 {
				t.Error("SVIDOQ_TEST_VIA_SSH is set but no connection went through the tunnel")
			}
		})
	}

	db, err := Open("billing", dsn, 5*time.Second, via)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	return db
}

func TestIntegrationReadWorks(t *testing.T) {
	db := testDB(t)

	res, err := db.Query(context.Background(), "SELECT 1 AS n",
		datasource.QueryOpts{Limit: 10, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("query: %v", err)
	}

	if res.RowCount != 1 {
		t.Fatalf("RowCount = %d, want 1", res.RowCount)
	}
}

// The whole point of the second layer: a write that skips the validator still
// cannot reach the data. Layer 1 is switched off for this DB precisely
// because it would have refused these statements first.
func TestIntegrationEngineBlocksWritesThatSkipTheValidator(t *testing.T) {
	db := testDB(t)
	db.noValidate = true

	for _, q := range []string{
		"INSERT INTO invoices (client, total) VALUES ('smuggled', 1)",
		"UPDATE invoices SET total = 0",
		"DELETE FROM invoices",
	} {
		_, err := db.runReadOnly(context.Background(), q,
			datasource.QueryOpts{Limit: 10, Timeout: 5 * time.Second})
		if !errors.Is(err, ErrWriteBlocked) {
			t.Errorf("runReadOnly(%q) = %v, want ErrWriteBlocked", q, err)
		}
	}
}

// stillRunning reports whether a statement carrying marker is still executing
// on the server, polling for up to two seconds for it to go away.
func stillRunning(t *testing.T, db *DB, marker string) bool {
	t.Helper()

	q := "SELECT COUNT(*) AS n FROM information_schema.PROCESSLIST" +
		" WHERE ID <> CONNECTION_ID() AND INFO LIKE ?"

	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		res, err := db.runReadOnly(context.Background(), q,
			datasource.QueryOpts{Limit: 1, Timeout: 5 * time.Second}, "%"+marker+"%")
		if err != nil {
			t.Fatalf("processlist: %v", err)
		}

		if fmt.Sprint(res.Rows[0]["n"]) == "0" {
			return false
		}
	}

	return true
}

// SLEEP is only part of the statement: MySQL returns no error when a
// statement that is nothing but SLEEP() gets interrupted.
func TestIntegrationTimeoutStopsARunawayQuery(t *testing.T) {
	db := testDB(t)

	start := time.Now()

	_, err := db.Query(context.Background(), "SELECT SLEEP(5) AS svidoq_server_cap FROM invoices",
		datasource.QueryOpts{Limit: 1, Timeout: time.Second})
	if !errors.Is(err, ErrQueryTimeout) {
		t.Fatalf("a 5s sleep under a 1s timeout = %v, want ErrQueryTimeout", err)
	}

	if !strings.Contains(err.Error(), "stopped by the server") {
		t.Errorf("the server cap should win the race with the client deadline: %v", err)
	}

	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("timeout did not fire promptly: %s", elapsed)
	}

	if stillRunning(t, db, "svidoq_server_cap") {
		t.Fatal("the statement is still running on the server after the timeout")
	}
}

// Without a server-side cap (an old server, or MySQL on a non-SELECT) the
// client deadline only closes the socket; KILL QUERY must stop the statement.
func TestIntegrationClientDeadlineKillsTheQuery(t *testing.T) {
	db := testDB(t)
	db.noServerCap = true

	_, err := db.Query(context.Background(), "SELECT SLEEP(5) AS svidoq_kill_probe",
		datasource.QueryOpts{Limit: 1, Timeout: time.Second})
	if !errors.Is(err, ErrQueryTimeout) {
		t.Fatalf("got %v, want ErrQueryTimeout", err)
	}

	if !strings.Contains(err.Error(), "KILL QUERY sent") {
		t.Errorf("error should say the query was killed: %v", err)
	}

	if stillRunning(t, db, "svidoq_kill_probe") {
		t.Fatal("the statement outlived the client deadline: KILL QUERY did not stop it")
	}
}

func TestIntegrationSessionCarriesTheStatementCap(t *testing.T) {
	db := testDB(t)

	res, err := db.Query(context.Background(), "SELECT VERSION() AS v",
		datasource.QueryOpts{Limit: 1, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("version: %v", err)
	}

	q := "SELECT @@max_execution_time AS cap"
	if isMariaDB(fmt.Sprint(res.Rows[0]["v"])) {
		q = "SELECT @@max_statement_time AS cap"
	}

	res, err = db.Query(context.Background(), q, datasource.QueryOpts{Limit: 1, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}

	if got := fmt.Sprint(res.Rows[0]["cap"]); got == "0" || got == "0.000000" {
		t.Fatalf("%s = %s inside a session with --timeout, want non-zero", q, got)
	}
}

func TestIntegrationTruncationIsReported(t *testing.T) {
	db := testDB(t)

	res, err := db.Query(context.Background(), "SELECT id FROM invoices",
		datasource.QueryOpts{Limit: 1, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("query: %v", err)
	}

	if !res.Truncated || res.RowCount != 1 {
		t.Fatalf("Truncated=%v RowCount=%d, want true/1", res.Truncated, res.RowCount)
	}
}

// EXPLAIN ANALYZE executes the statement it explains. Over a write, layer 1
// must refuse it before the server sees it — not leave it to layer 2.
func TestIntegrationExplainAnalyzeOverAWriteIsRefusedByTheValidator(t *testing.T) {
	db := testDB(t)
	opts := datasource.QueryOpts{Limit: 10, Timeout: 5 * time.Second}

	for _, q := range []string{
		"EXPLAIN ANALYZE DELETE FROM invoices",
		"EXPLAIN ANALYZE UPDATE invoices SET total = 0",
	} {
		if _, err := db.Query(context.Background(), q, opts); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("Query(%q) = %v, want ErrNotReadOnly", q, err)
		}
	}

	if _, err := db.Explain(context.Background(), "ANALYZE DELETE FROM invoices", opts); !errors.Is(err, ErrNotReadOnly) {
		t.Errorf("Explain(ANALYZE DELETE) = %v, want ErrNotReadOnly", err)
	}

	// A plan over a read still reaches the server.
	if _, err := db.Explain(context.Background(), "SELECT id FROM invoices", opts); err != nil {
		t.Errorf("Explain(SELECT) = %v, want a plan", err)
	}
}

// withGlobalSQLMode sets the server's global sql_mode for the length of a
// test, so the connections a DB opens afterwards start in it. svidoq refuses
// SET, so the test reaches the server on a plain connection of its own.
func withGlobalSQLMode(t *testing.T, mode string) {
	t.Helper()

	raw, err := sql.Open("mysql", os.Getenv("SVIDOQ_TEST_DSN"))
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}

	t.Cleanup(func() { _ = raw.Close() })

	var prev string
	if err := raw.QueryRow("SELECT @@GLOBAL.sql_mode").Scan(&prev); err != nil {
		t.Fatalf("read sql_mode: %v", err)
	}

	if _, err := raw.Exec("SET GLOBAL sql_mode = ?", mode); err != nil {
		t.Fatalf("set sql_mode: %v", err)
	}

	t.Cleanup(func() {
		if _, err := raw.Exec("SET GLOBAL sql_mode = ?", prev); err != nil {
			t.Errorf("restore sql_mode: %v", err)
		}
	})
}

// Under NO_BACKSLASH_ESCAPES a backslash does not escape a quote. A table
// name spliced into the SQL with backslash escaping would end its literal
// early and turn the rest into SQL; passed as a parameter it stays a name.
func TestIntegrationCatalogLookupsSurviveNoBackslashEscapes(t *testing.T) {
	if os.Getenv("SVIDOQ_TEST_DSN") == "" {
		t.Skip("set SVIDOQ_TEST_DSN to run integration tests")
	}

	withGlobalSQLMode(t, "NO_BACKSLASH_ESCAPES")

	db := testDB(t)
	opts := datasource.QueryOpts{Limit: 10, Timeout: 5 * time.Second}
	hostile := `x\' OR 1=1 -- `

	res, err := db.Tables(context.Background(), hostile, opts)
	if err != nil {
		t.Fatalf("tables: %v", err)
	}

	if res.RowCount != 0 {
		t.Errorf("tables %q matched %d tables, want none: the pattern escaped its literal", hostile, res.RowCount)
	}

	res, err = db.Describe(context.Background(), hostile, opts)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}

	if res.RowCount != 0 {
		t.Errorf("describe %q returned %d columns, want none", hostile, res.RowCount)
	}

	// The same text, read in the session's mode, hides a locking read that
	// the default mode would see as a string. The validator must read it the
	// way the server will.
	q := `SELECT 'a\' FROM invoices FOR UPDATE #'`
	if _, err := db.Query(context.Background(), q, opts); !errors.Is(err, ErrNotReadOnly) {
		t.Errorf("Query(%q) under NO_BACKSLASH_ESCAPES = %v, want ErrNotReadOnly", q, err)
	}
}

// Open refuses a gbk DSN, but a server can still put a session in such a
// character set (one that skips the client's handshake choice). runReadOnly
// must notice from the session itself. The pool is swapped for one opened in
// gbk to stand in for such a server.
func TestIntegrationSessionInAMultibyteCharsetIsRefused(t *testing.T) {
	db := testDB(t)

	gbk, err := mysqldriver.ParseDSN(os.Getenv("SVIDOQ_TEST_DSN"))
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}

	gbk.Collation = "gbk_chinese_ci"

	if db.via != nil {
		gbk.DialFunc = db.via.DialContext
	}

	connector, err := mysqldriver.NewConnector(gbk)
	if err != nil {
		t.Fatalf("connector: %v", err)
	}

	prev := db.db
	db.db = sql.OpenDB(connector)

	t.Cleanup(func() { _ = db.db.Close(); db.db = prev })

	// The server reads 0xBF 0x5C as one gbk character and ends the string at
	// the next quote: the UNION ... INTO OUTFILE is code to it.
	q := "SELECT '\xbf\\' UNION SELECT 0x41 INTO OUTFILE '/tmp/svidoq-gbk' #'"

	if err := Validate(q); err != nil {
		t.Fatalf("fixture: Validate(%q) = %v; in UTF-8 the tail is one string", q, err)
	}

	_, err = db.Query(context.Background(), q, datasource.QueryOpts{Limit: 10, Timeout: 5 * time.Second})
	if !errors.Is(err, ErrNotReadOnly) || !strings.Contains(err.Error(), "gbk") {
		t.Fatalf("Query in a gbk session = %v, want a refusal naming gbk", err)
	}
}
