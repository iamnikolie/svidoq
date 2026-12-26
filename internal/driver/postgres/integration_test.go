package postgres

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iamnikolie/svidoq/internal/datasource"
	"github.com/iamnikolie/svidoq/internal/tunnel"
	"github.com/iamnikolie/svidoq/internal/tunnel/sshtest"
)

// These tests need a real server. They are skipped unless SVIDOQ_TEST_PG_DSN
// is set; `make integration-postgres` starts a throwaway PostgreSQL 18:
//
//	SVIDOQ_TEST_PG_DSN='postgres://postgres:testpw@127.0.0.1:15433/postgres' go test ./...
//
// With SVIDOQ_TEST_VIA_SSH=1 every connection — queries and cancel requests —
// goes through an in-process SSH server that permits only the DSN's address.
func testDB(t *testing.T) *DB { return testDBNamed(t, "postgres") }

// testDBNamed is testDB on another database of the same server.
func testDBNamed(t *testing.T, database string) *DB {
	t.Helper()

	dsn := os.Getenv("SVIDOQ_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set SVIDOQ_TEST_PG_DSN to run postgres integration tests")
	}

	dsn = strings.TrimSuffix(dsn, "/postgres") + "/" + database

	var via Transport

	if os.Getenv("SVIDOQ_TEST_VIA_SSH") != "" {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse dsn: %v", err)
		}

		f := sshtest.New(t, u.Host)
		via = tunnel.New(f.Config, 5*time.Second)

		t.Cleanup(func() {
			if n := len(f.Server.Stats().Channels); n == 0 {
				t.Error("SVIDOQ_TEST_VIA_SSH is set but no connection went through the tunnel")
			}
		})
	}

	db, err := Open("it", dsn, "public", 5*time.Second, via)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	return db
}

var opts = datasource.QueryOpts{Limit: 100, Timeout: 10 * time.Second}

func TestIntegrationReadWorks(t *testing.T) {
	db := testDB(t)

	res, err := db.Query(context.Background(), "SELECT 1 AS n, 'x'::text AS s", opts)
	if err != nil {
		t.Fatalf("query: %v", err)
	}

	if res.RowCount != 1 || res.Rows[0]["s"] != "x" {
		t.Fatalf("got %+v", res.Rows)
	}
}

// The second layer on its own: statements the validator would refuse are
// sent straight to run with validation off, and the read-only transaction
// refuses each with SQLSTATE 25006 — the "report it as a bug" error.
func TestIntegrationEngineBlocksWritesThatSkipTheValidator(t *testing.T) {
	db := testDB(t)
	db.noValidate = true

	for _, sql := range []string{
		"CREATE TABLE svidoq_must_not_exist (a int)",
		"CREATE TEMP TABLE svidoq_tmp (a int)",
		"WITH d AS (DELETE FROM pg_catalog.pg_description WHERE false RETURNING 1) SELECT * FROM d",
		"SELECT nextval('svidoq_it_seq')",
		"SELECT setval('svidoq_it_seq', 5)",
	} {
		_, err := db.run(context.Background(), opts, stmt{sql: sql})
		if !errors.Is(err, ErrWriteBlocked) {
			t.Errorf("%s: want ErrWriteBlocked, got %v", sql, err)
		}
	}

	// Leaving read-only mode inside the transaction is refused too, with the
	// server's own error rather than 25006.
	_, err := db.run(context.Background(), opts, stmt{sql: "SELECT set_config('transaction_read_only', 'off', true)"})
	if err == nil || !strings.Contains(err.Error(), "read-write") {
		t.Errorf("set_config transaction_read_only off: got %v", err)
	}
}

func TestIntegrationServerTimeout(t *testing.T) {
	db := testDB(t)

	start := time.Now()

	_, err := db.Query(context.Background(), "WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r) SELECT count(*) FROM r",
		datasource.QueryOpts{Limit: 10, Timeout: time.Second})
	if !errors.Is(err, ErrQueryTimeout) || !strings.Contains(err.Error(), "stopped by the server") {
		t.Fatalf("want a server timeout, got %v", err)
	}

	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %s", d)
	}
}

// Without the server cap, the client deadline sends a cancel request, and
// nothing is left running on the server.
func TestIntegrationClientDeadlineCancels(t *testing.T) {
	db := testDB(t)
	db.noServerCap = true

	marker := "svidoq_cancel_" + strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")

	_, err := db.Query(context.Background(), "WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r) SELECT count(*) AS "+marker+" FROM r",
		datasource.QueryOpts{Limit: 10, Timeout: time.Second})
	if !errors.Is(err, ErrQueryTimeout) || !strings.Contains(err.Error(), "cancel request sent") {
		t.Fatalf("want a client-deadline timeout, got %v", err)
	}

	probe := testDB(t)

	for range 20 {
		res, err := probe.Query(context.Background(),
			"SELECT count(*) AS n FROM pg_stat_activity WHERE query LIKE '%"+marker+"%' AND pid <> pg_backend_pid()", opts)
		if err != nil {
			t.Fatalf("probe: %v", err)
		}

		if res.Rows[0]["n"].(interface{ String() string }).String() == "0" {
			return
		}

		time.Sleep(100 * time.Millisecond)
	}

	t.Fatal("the statement is still running after the cancel request")
}

func TestIntegrationTruncationStopsReading(t *testing.T) {
	db := testDB(t)

	start := time.Now()

	res, err := db.Query(context.Background(), "SELECT g FROM generate_series(1, 100000000) g",
		datasource.QueryOpts{Limit: 5, Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("query: %v", err)
	}

	if !res.Truncated || res.RowCount != 5 {
		t.Fatalf("truncated=%v rows=%d", res.Truncated, res.RowCount)
	}

	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("a 5-row read of a huge result took %s: the rest was read", d)
	}
}

func TestIntegrationSessionSettings(t *testing.T) {
	db := testDB(t)

	res, err := db.Query(context.Background(), "SELECT current_setting('transaction_read_only') AS ro,"+
		" current_setting('application_name') AS app, current_setting('TimeZone') AS tz,"+
		" current_setting('statement_timeout') AS st, current_setting('standard_conforming_strings') AS scs", opts)
	if err != nil {
		t.Fatalf("query: %v", err)
	}

	row := res.Rows[0]
	if row["ro"] != "on" || row["app"] != "svidoq" || row["tz"] != "UTC" || row["st"] == "0" || row["scs"] != "on" {
		t.Fatalf("session settings: %+v", row)
	}
}

func TestRefusedParams(t *testing.T) {
	for _, p := range []string{"options=-c%20default_transaction_read_only%3Doff", "default_transaction_read_only=off",
		"standard_conforming_strings=off"} {
		if _, err := Open("x", "postgres://u@127.0.0.1:1/db?"+p, "public", time.Second, nil); err == nil {
			t.Errorf("accepted params %s", p)
		}
	}
}

func TestIntegrationOverSSHReachesTheServer(t *testing.T) {
	if os.Getenv("SVIDOQ_TEST_VIA_SSH") == "" {
		t.Skip("SVIDOQ_TEST_VIA_SSH not set")
	}

	db := testDB(t)
	if _, err := db.Query(context.Background(), "SELECT 1", opts); err != nil {
		t.Fatalf("query over ssh: %v", err)
	}
}
