package postgres

import (
	"errors"
	"strings"
	"testing"
)

func mustAccept(t *testing.T, sql string) {
	t.Helper()

	if err := Validate(sql); err != nil {
		t.Errorf("refused a read:\n  %s\n  %v", sql, err)
	}
}

func mustRefuse(t *testing.T, sql, reason string) {
	t.Helper()

	err := Validate(sql)
	if err == nil {
		t.Errorf("accepted:\n  %s", sql)

		return
	}

	if !errors.Is(err, ErrNotReadOnly) {
		t.Errorf("refused without ErrNotReadOnly: %s: %v", sql, err)
	}

	if reason != "" && !strings.Contains(err.Error(), reason) {
		t.Errorf("refused for the wrong reason:\n  %s\n  want %q in %v", sql, reason, err)
	}
}

func TestAcceptsReads(t *testing.T) {
	for _, sql := range []string{
		"SELECT 1",
		"select id, title from documents where id = 7",
		"VALUES (1, 'a'), (2, 'b')",
		"TABLE documents",
		"SELECT 1 UNION SELECT 2 INTERSECT SELECT 2 EXCEPT SELECT 3",
		"WITH t AS (SELECT 1 AS x) SELECT x FROM t",
		"WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n < 5) SELECT * FROM r",
		"SHOW search_path",
		"SHOW ALL",
		"EXPLAIN SELECT * FROM documents",
		"EXPLAIN (FORMAT JSON) SELECT * FROM documents",
		"EXPLAIN (COSTS false, VERBOSE) SELECT 1",
		"SELECT count(*) FILTER (WHERE x > 1) OVER (PARTITION BY y) FROM t",
		"SELECT lo_get(42)",
		"SELECT currval('s'), now(), pg_size_pretty(pg_database_size(current_database()))",
		"SELECT * FROM generate_series(1, 3) AS g(n)",
		"SELECT * FROM t LIMIT 10 OFFSET 20",
		"SELECT * FROM t WHERE name ILIKE '%x%'",
		"SELECT pg_catalog.format_type(23, -1)",
	} {
		mustAccept(t, sql)
	}
}

// TestPostgresLexing covers what the MySQL parser never met. Each read must be
// one statement; each trick must not hide a second one.
func TestPostgresLexing(t *testing.T) {
	for _, sql := range []string{
		"SELECT $$a;b$$",
		"SELECT $tag$ ; DROP TABLE t; $tag$",
		"SELECT $a$ $$ ; $$ $a$",
		`SELECT E'it\'s; DROP TABLE t'`,
		`SELECT E'back\\slash', 'it''s'`,
		`SELECT "Mixed;Case" FROM "My Table"`,
		"SELECT '1'::int, now()::date, ARRAY[1,2]::text[]",
		"SELECT 1 -- ; DROP TABLE t",
		"SELECT /* outer /* inner ; DROP TABLE t */ still a comment */ 1",
		`SELECT doc->'a', doc->>'b', doc @> '{"c":1}', doc ? 'k', doc ?| array['a','b'], doc #>> '{a,b}' FROM docs`,
		"SELECT doc ?& array['a'] FROM docs",
		"SELECT * FROM docs WHERE tsv @@ to_tsquery('cat & dog')",
		"SELECT id FROM items ORDER BY embedding <-> '[1,2,3]' LIMIT 5",
		"SELECT U&'d\\0061t\\+000061'",
		"SELECT B'1010', X'1F'",
	} {
		mustAccept(t, sql)
	}

	for sql, reason := range map[string]string{
		"SELECT $$a$$; DROP TABLE t":                 "multiple statements",
		"SELECT 1; SELECT 2":                         "multiple statements",
		"SELECT $tag$ x $tag$; DELETE FROM t":        "multiple statements",
		`SELECT E'x\''; DELETE FROM t`:               "multiple statements",
		"SELECT 1 /* a /* b */ ; DELETE FROM t */ ;": "",
		"SELECT 1\x00":                               "NUL byte",
		"":                                           "no statement",
		"-- only a comment":                          "no statement",
		"SELECT 'unterminated":                       "cannot parse",
	} {
		if sql == "SELECT 1 /* a /* b */ ; DELETE FROM t */ ;" {
			// Nested comments close twice; the DELETE is inside the comment.
			mustAccept(t, sql)

			continue
		}

		mustRefuse(t, sql, reason)
	}
}

// nestings places a statement fragment at every depth the walk must reach.
// %s is a full read that contains the thing under test.
var nestings = []struct{ name, tmpl string }{
	{"top", "%s"},
	{"cte", "WITH x AS (%s) SELECT * FROM x"},
	{"subquery", "SELECT * FROM (%s) AS s"},
	{"scalar subquery", "SELECT (SELECT 1 FROM (%s) s LIMIT 1)"},
	{"set-operation branch", "SELECT 1 UNION ALL (%s)"},
	{"exists", "SELECT 1 WHERE EXISTS (%s)"},
	{"explain", "EXPLAIN %s"},
}

// TestRefusedStatements covers every statement row of the refusal table. A
// statement type that the grammar only accepts at the top is still tried
// nested: the parse fails there, and a parse failure is a refusal.
func TestRefusedStatements(t *testing.T) {
	cases := map[string]string{
		"INSERT INTO t VALUES (1)": "INSERT",
		"UPDATE t SET a = 1":       "UPDATE",
		"DELETE FROM t":            "DELETE",
		"MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE": "MERGE",
		"CREATE TABLE x (a int)":         "CREATE",
		"ALTER TABLE t ADD COLUMN b int": "ALTER",
		"DROP TABLE t":                   "DROP",
		"CREATE INDEX ON t (a)":          "INDEX",
		"CREATE VIEW v AS SELECT 1":      "VIEW",
		"CREATE FUNCTION f() RETURNS int AS 'SELECT 1' LANGUAGE sql": "FUNCTION",
		"GRANT SELECT ON t TO PUBLIC":                                "GRANT",
		"REVOKE SELECT ON t FROM PUBLIC":                             "GRANT",
		"TRUNCATE t":                                                 "TRUNCATE",
		"COMMENT ON TABLE t IS 'x'":                                  "COMMENT",
		"REINDEX TABLE t":                                            "heavy maintenance",
		"VACUUM t":                                                   "heavy maintenance",
		"ANALYZE t":                                                  "ANALYZE",
		"CLUSTER t USING i":                                          "heavy maintenance",
		"REFRESH MATERIALIZED VIEW m":                                "heavy maintenance",
		"SELECT * INTO newt FROM t":                                  "creates a table",
		"CREATE TABLE x AS SELECT 1":                                 "creates a table",
		"COPY t TO '/tmp/x'":                                         "COPY",
		"COPY t TO PROGRAM 'id'":                                     "COPY",
		"COPY t FROM '/etc/passwd'":                                  "COPY",
		"COPY (SELECT 1) TO STDOUT":                                  "COPY",
		"DO $$ BEGIN PERFORM 1; END $$":                              "arbitrary code",
		"CALL p()":                                                   "arbitrary code",
		"PREPARE p AS SELECT 1":                                      "hides the statement",
		"EXECUTE p":                                                  "hides the statement",
		"DEALLOCATE p":                                               "hides the statement",
		"DECLARE c CURSOR FOR SELECT 1":                              "hides the statement",
		"FETCH c":                                                    "hides the statement",
		"MOVE c":                                                     "hides the statement",
		"SET search_path = x":                                        "SET",
		"SET LOCAL statement_timeout = 0":                            "SET",
		"RESET ALL":                                                  "RESET",
		"SET ROLE postgres":                                          "SET",
		"SET SESSION AUTHORIZATION postgres":                         "SET",
		"SET TRANSACTION READ WRITE":                                 "SET",
		"DISCARD ALL":                                                "session or server state",
		"LOCK TABLE t":                                               "session or server state",
		"LISTEN c":                                                   "session or server state",
		"NOTIFY c":                                                   "session or server state",
		"UNLISTEN *":                                                 "session or server state",
		"LOAD 'auto_explain'":                                        "session or server state",
		"CHECKPOINT":                                                 "session or server state",
		"BEGIN":                                                      "read-only transaction",
		"COMMIT":                                                     "read-only transaction",
		"ROLLBACK":                                                   "read-only transaction",
		"SAVEPOINT s":                                                "read-only transaction",
		"RELEASE SAVEPOINT s":                                        "read-only transaction",
		"START TRANSACTION READ WRITE":                               "read-only transaction",
		"END":                                                        "read-only transaction",
		"ABORT":                                                      "read-only transaction",
	}

	for stmt, reason := range cases {
		mustRefuse(t, stmt, reason)

		for _, n := range nestings[1:] {
			mustRefuse(t, strings.Replace(n.tmpl, "%s", stmt, 1), "")
		}
	}
}

// TestDataModifyingCTE: the grammar lets INSERT/UPDATE/DELETE/MERGE sit in a
// WITH, where a check of the top node alone would see a SELECT.
func TestDataModifyingCTE(t *testing.T) {
	for _, sql := range []string{
		"WITH d AS (DELETE FROM t RETURNING *) SELECT * FROM d",
		"WITH i AS (INSERT INTO t VALUES (1) RETURNING id) SELECT id FROM i",
		"WITH u AS (UPDATE t SET a = 1 RETURNING *) SELECT 1",
		"WITH a AS (SELECT 1), u AS (UPDATE t SET a = 1 RETURNING *) SELECT 1",
		"WITH m AS (MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE RETURNING t.*) SELECT 1",
		"SELECT * FROM (WITH d AS (DELETE FROM t RETURNING *) SELECT * FROM d) s",
		"SELECT 1 UNION ALL (WITH d AS (DELETE FROM t RETURNING *) SELECT 1 FROM d)",
		"EXPLAIN WITH d AS (DELETE FROM t RETURNING *) SELECT * FROM d",
	} {
		mustRefuse(t, sql, "data-modifying CTE")
	}
}

func TestLockingReads(t *testing.T) {
	for clause, name := range map[string]string{
		"FOR UPDATE":                 "FOR UPDATE",
		"FOR NO KEY UPDATE":          "FOR NO KEY UPDATE",
		"FOR SHARE":                  "FOR SHARE",
		"FOR KEY SHARE":              "FOR KEY SHARE",
		"FOR UPDATE NOWAIT":          "FOR UPDATE",
		"FOR SHARE OF t SKIP LOCKED": "FOR SHARE",
	} {
		read := "SELECT * FROM t " + clause
		for _, n := range nestings {
			mustRefuse(t, strings.Replace(n.tmpl, "%s", read, 1), name)
		}
	}
}

func TestSelectIntoNested(t *testing.T) {
	// SELECT INTO is only grammatical at the top; nested, the parse refuses it.
	mustRefuse(t, "SELECT 1 AS a INTO TEMP x", "creates a table")
	mustRefuse(t, "SELECT * INTO UNLOGGED x FROM t UNION SELECT * FROM t", "")
	mustRefuse(t, "WITH c AS (SELECT 1 INTO y) SELECT 1", "")
}

func TestExplain(t *testing.T) {
	for _, sql := range []string{
		"EXPLAIN ANALYZE SELECT 1",
		"EXPLAIN ANALYSE SELECT 1",
		"EXPLAIN (ANALYZE) SELECT 1",
		"EXPLAIN (ANALYZE true, BUFFERS) SELECT 1",
		"EXPLAIN (FORMAT JSON, ANALYZE) SELECT 1",
		"EXPLAIN (ANALYZE false) SELECT 1",
		"EXPLAIN ANALYZE VERBOSE SELECT 1",
	} {
		mustRefuse(t, sql, "EXPLAIN ANALYZE")
	}

	for _, sql := range []string{
		"EXPLAIN DELETE FROM t",
		"EXPLAIN INSERT INTO t VALUES (1)",
		"EXPLAIN UPDATE t SET a = 1",
		"EXPLAIN CREATE TABLE x AS SELECT 1",
		"EXPLAIN EXECUTE p",
		"EXPLAIN DECLARE c CURSOR FOR SELECT 1",
		"EXPLAIN MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE",
	} {
		mustRefuse(t, sql, "EXPLAIN over")
	}
}

// TestDeniedFunctions: one example per deny-list entry, at the top, in a CTE,
// in a subquery, in a set-operation branch and as another function's argument,
// both bare and schema-qualified.
func TestDeniedFunctions(t *testing.T) {
	examples := map[string]string{
		"pg_read_file":                   "pg_read_file('/etc/passwd')",
		"pg_read_binary_file":            "pg_read_binary_file('/etc/passwd')",
		"pg_ls_dir":                      "pg_ls_dir('.')",
		"pg_ls_*dir":                     "pg_ls_waldir()",
		"pg_stat_file":                   "pg_stat_file('postgresql.conf')",
		"pg_file_*":                      "pg_file_write('x', 'y', false)",
		"lo_import":                      "lo_import('/etc/passwd')",
		"lo_export":                      "lo_export(1, '/tmp/x')",
		"lo_*":                           "lo_unlink(1)",
		"lowrite":                        "lowrite(0, 'x')",
		"loread":                         "loread(0, 10)",
		"dblink*":                        "dblink_exec('host=x', 'DELETE FROM t')",
		"pg_sleep*":                      "pg_sleep_for('1 hour')",
		"pg_advisory_lock*":              "pg_advisory_lock_shared(1)",
		"pg_advisory_xact_lock*":         "pg_advisory_xact_lock(1)",
		"pg_try_advisory*":               "pg_try_advisory_lock(1)",
		"pg_terminate_backend":           "pg_terminate_backend(1)",
		"pg_cancel_backend":              "pg_cancel_backend(1)",
		"pg_reload_conf":                 "pg_reload_conf()",
		"pg_rotate_logfile":              "pg_rotate_logfile()",
		"pg_switch_wal":                  "pg_switch_wal()",
		"pg_promote":                     "pg_promote()",
		"pg_backup_*":                    "pg_backup_start('x')",
		"pg_wal_replay_*":                "pg_wal_replay_pause()",
		"pg_stat_reset*":                 "pg_stat_reset_shared('wal')",
		"pg_log_backend_memory_contexts": "pg_log_backend_memory_contexts(1)",
		"pg_replication_*":               "pg_replication_origin_create('x')",
		"pg_create_*":                    "pg_create_restore_point('x')",
		"pg_drop_*":                      "pg_drop_replication_slot('x')",
		"pg_copy_*":                      "pg_copy_logical_replication_slot('a', 'b')",
		"pg_logical_emit_message":        "pg_logical_emit_message(true, 'x', 'y')",
		"pg_logical_slot_*":              "pg_logical_slot_get_changes('s', NULL, NULL)",
		"pg_import_system_collations":    "pg_import_system_collations('pg_catalog')",
		"set_config":                     "set_config('transaction_read_only', 'off', true)",
		"pg_notify":                      "pg_notify('c', 'x')",
		"nextval":                        "nextval('s')",
		"setval":                         "setval('s', 1)",
		"query_to_xml*":                  "query_to_xml('DELETE FROM t RETURNING 1', true, false, '')",
		"table_to_xml*":                  "table_to_xmlschema('t', true, false, '')",
		"cursor_to_xml*":                 "cursor_to_xml('c', 1, true, false, '')",
		"schema_to_xml*":                 "schema_to_xml('public', true, false, '')",
		"database_to_xml*":               "database_to_xml(true, false, '')",
		"ts_stat":                        "ts_stat('SELECT tsv FROM docs')",
		"ts_rewrite":                     "ts_rewrite('a'::tsquery, 'SELECT q, r FROM aliases')",
		"crosstab*":                      "crosstab('SELECT 1')",
		"connectby":                      "connectby('t', 'id', 'parent', '1', 0)",
	}

	for _, d := range deniedFunctions {
		call, ok := examples[d.name]
		if !ok {
			t.Errorf("deny-list entry %q has no test example", d.name)

			continue
		}

		name := call[:strings.IndexByte(call, '(')]

		for _, expr := range []string{call, "pg_catalog." + call, `"pg_catalog".` + call} {
			for _, tmpl := range []string{
				"SELECT %s",
				"SELECT * FROM %s",
				"WITH x AS (SELECT %s) SELECT * FROM x",
				"SELECT * FROM (SELECT %s) s",
				"SELECT 1 UNION SELECT (SELECT 1 WHERE %s IS NULL)",
				"SELECT coalesce(%s, NULL)",
				"SELECT length(%s::text) > 0",
				"SELECT 1 WHERE EXISTS (SELECT 1 FROM t WHERE t.a = ANY(ARRAY[%s]))",
				"EXPLAIN SELECT %s",
			} {
				mustRefuse(t, strings.Replace(tmpl, "%s", expr, 1), name+"()")
			}
		}
	}

	for name := range examples {
		found := false

		for _, d := range deniedFunctions {
			found = found || d.name == name
		}

		if !found {
			t.Errorf("example %q has no deny-list entry", name)
		}
	}
}

func TestFunctionCaseFolding(t *testing.T) {
	mustRefuse(t, `SELECT "PG_READ_FILE"('/etc/passwd')`, "pg_read_file()")
	mustRefuse(t, `SELECT PG_SLEEP(1)`, "pg_sleep()")
}

func TestMatchName(t *testing.T) {
	for _, c := range []struct {
		pattern, name string
		want          bool
	}{
		{"pg_ls_*dir", "pg_ls_logdir", true},
		{"pg_ls_*dir", "pg_ls_dir", true},
		{"pg_ls_*dir", "pg_ls_dirx", false},
		{"lo_*", "lo_get", true},
		{"nextval", "nextvalx", false},
		{"pg_sleep*", "pg_sleep", true},
	} {
		if got := matchName(c.pattern, c.name); got != c.want {
			t.Errorf("matchName(%q, %q) = %v", c.pattern, c.name, got)
		}
	}

	if deniedFunction("lo_get") != "" {
		t.Error("lo_get is a plain read")
	}
}
