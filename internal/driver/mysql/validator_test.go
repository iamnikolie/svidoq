package mysql

import (
	"errors"
	"testing"

	pmysql "github.com/pingcap/tidb/pkg/parser/mysql"
)

func TestValidateAcceptsReads(t *testing.T) {
	for _, q := range []string{
		"SELECT 1",
		"select id, name from clients where id = 42",
		"SELECT a FROM t UNION SELECT b FROM u",
		"WITH x AS (SELECT 1 AS n) SELECT n FROM x",
		"SHOW TABLES",
		"SHOW CREATE TABLE invoices",
		"DESCRIBE invoices",
		"EXPLAIN SELECT * FROM invoices",
		"SELECT * FROM t /* a comment */",
		"SELECT 1;", // a single trailing semicolon is one statement, not two
	} {
		if err := Validate(q); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", q, err)
		}
	}
}

func TestValidateRejectsWrites(t *testing.T) {
	for _, q := range []string{
		"INSERT INTO t VALUES (1)",
		"REPLACE INTO t VALUES (1)",
		"UPDATE t SET a = 1",
		"DELETE FROM t",
		"TRUNCATE TABLE t",
		"DROP TABLE t",
		"DROP DATABASE d",
		"CREATE TABLE t (id INT)",
		"ALTER TABLE t ADD COLUMN b INT",
		"RENAME TABLE a TO b",
		"GRANT ALL ON *.* TO 'x'@'%'",
		"CREATE USER 'x'@'%'",
		"SET GLOBAL read_only = 0",
		"USE other_db",
		"LOAD DATA INFILE '/etc/passwd' INTO TABLE t",
		"CALL some_procedure()",
		"FLUSH PRIVILEGES",
		"KILL 1",
		"LOCK TABLES t WRITE",
		"BEGIN",
		"COMMIT",
	} {
		if err := Validate(q); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("Validate(%q) = %v, want ErrNotReadOnly", q, err)
		}
	}
}

// The two cases a prefix or regexp check on "SELECT" would wave through, and
// the reason this validator parses instead.
func TestValidateRejectsSelectsThatAreNotReads(t *testing.T) {
	for _, q := range []string{
		"SELECT * FROM t INTO OUTFILE '/tmp/dump.csv'",
		"SELECT * FROM t INTO DUMPFILE '/tmp/dump.bin'",
		"SELECT 1; DROP TABLE t",
		"SELECT 1; INSERT INTO t VALUES (1)",
	} {
		if err := Validate(q); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("Validate(%q) = %v, want ErrNotReadOnly", q, err)
		}
	}
}

func TestValidateRejectsUnparseable(t *testing.T) {
	for _, q := range []string{"", "   ", "not sql at all", "SELECT FROM"} {
		if err := Validate(q); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("Validate(%q) = %v, want ErrNotReadOnly", q, err)
		}
	}
}

func TestErrorNamesTheStatement(t *testing.T) {
	err := Validate("DELETE FROM t")
	if err == nil || !contains(err.Error(), "DELETE") {
		t.Fatalf("error should name the statement kind, got %v", err)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (haystack == needle ||
		len(haystack) > 0 && (indexOf(haystack, needle) >= 0))
}

func indexOf(h, n string) int {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return i
		}
	}

	return -1
}

// A locking read is a SelectStmt, so it sails past any check that only asks
// "is this a SELECT". It changes nothing and still stalls every writer on the
// table, which is the outcome this tool exists to make impossible.
func TestValidateRejectsLockingReads(t *testing.T) {
	for _, q := range []string{
		"SELECT * FROM t FOR UPDATE",
		"SELECT * FROM t FOR SHARE",
		"SELECT * FROM t LOCK IN SHARE MODE",
	} {
		if err := Validate(q); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("Validate(%q) = %v, want ErrNotReadOnly", q, err)
		}
	}
}

// Layer 2 covers table writes only. A file written by INTO and a lock taken by
// a locking read are stopped by layer 1 or not at all, so the validator must
// find them wherever they sit in the statement, not only at the top.
func TestValidateRejectsFileWritesAndLocksAtAnyDepth(t *testing.T) {
	for _, q := range []string{
		"SELECT 1 UNION SELECT 2 INTO OUTFILE '/tmp/x'",
		"(SELECT 1) UNION (SELECT 2 INTO OUTFILE '/tmp/x')",
		"SELECT a FROM t INTERSECT SELECT b FROM u INTO OUTFILE '/tmp/x'",
		"TABLE t INTO OUTFILE '/tmp/x'",
		"SELECT a FROM t UNION SELECT b FROM u FOR UPDATE",
		"SELECT 1 UNION ALL (SELECT 2 FOR UPDATE)",
		"SELECT * FROM (SELECT * FROM t FOR UPDATE) x",
		"SELECT * FROM t WHERE id IN (SELECT id FROM u FOR SHARE)",
		"SELECT (SELECT id FROM u LIMIT 1 FOR UPDATE)",
		"WITH c AS (SELECT * FROM t FOR UPDATE) SELECT * FROM c",
		"EXPLAIN ANALYZE SELECT * FROM t FOR UPDATE",
	} {
		if err := Validate(q); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("Validate(%q) = %v, want ErrNotReadOnly", q, err)
		}
	}
}

// MySQL runs the content of /*! */ and MariaDB that of /*M! */; the parser
// reads the second as a plain comment. Both are refused outright.
func TestValidateRejectsExecutableComments(t *testing.T) {
	for _, q := range []string{
		"SELECT 1 /*M! INTO OUTFILE '/tmp/x' */",
		"SELECT 1 /*m!100000 FOR UPDATE */",
		"SELECT 1 /*! , 2 */",
		"SELECT 1 /*!50000 , 2 */",
		"/*!40101 SELECT 1 */",
	} {
		err := Validate(q)
		if !errors.Is(err, ErrNotReadOnly) || !contains(err.Error(), "executable comment") {
			t.Errorf("Validate(%q) = %v, want an executable-comment refusal", q, err)
		}
	}

	// Ordinary comments and optimizer hints are not executable comments.
	for _, q := range []string{
		"SELECT 1 /* M! is not one */",
		"SELECT /*+ MAX_EXECUTION_TIME(1000) */ 1",
		"SELECT 1 -- trailing\n",
		"SELECT 1 # trailing\n",
	} {
		if err := Validate(q); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", q, err)
		}
	}
}

// EXPLAIN ANALYZE executes what it explains, so it is accepted only over a
// read. A plain EXPLAIN of a write is refused too: a read-only tool has no use
// for it.
func TestValidateRejectsExplainOverWrites(t *testing.T) {
	for _, q := range []string{
		"EXPLAIN ANALYZE DELETE FROM t WHERE 1",
		"EXPLAIN ANALYZE UPDATE t SET a = 1",
		"EXPLAIN ANALYZE INSERT INTO t VALUES (1)",
		"EXPLAIN DELETE FROM t",
		"EXPLAIN UPDATE t, u SET t.a = u.a",
	} {
		if err := Validate(q); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("Validate(%q) = %v, want ErrNotReadOnly", q, err)
		}
	}

	for _, q := range []string{
		"EXPLAIN ANALYZE SELECT * FROM t",
		"EXPLAIN SELECT a FROM t UNION SELECT b FROM u",
		"DESCRIBE t",
	} {
		if err := Validate(q); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", q, err)
		}
	}
}

// These built-ins pass as an ordinary SELECT, and the read-only transaction
// does not stop what they do.
func TestValidateRejectsFunctionsWithSideEffects(t *testing.T) {
	for _, q := range []string{
		"SELECT LOAD_FILE('/etc/hosts')",
		"SELECT get_lock('x', 10)",
		"SELECT RELEASE_LOCK('x')",
		"SELECT RELEASE_ALL_LOCKS()",
		"SELECT NEXTVAL(s)",
		"SELECT NEXT VALUE FOR s",
		"SELECT SETVAL(s, 100)",
		"SELECT BENCHMARK(1000000, MD5('x'))",
		"SELECT * FROM t WHERE a = (SELECT LOAD_FILE('/etc/hosts'))",
	} {
		if err := Validate(q); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("Validate(%q) = %v, want ErrNotReadOnly", q, err)
		}
	}
}

func TestValidateRejectsNUL(t *testing.T) {
	if err := Validate("SELECT 1\x00, 2"); !errors.Is(err, ErrNotReadOnly) {
		t.Fatalf("Validate with a NUL byte = %v, want ErrNotReadOnly", err)
	}
}

// With NO_BACKSLASH_ESCAPES a backslash does not escape a quote, so the server
// ends a string literal earlier than the default parser does. Parsed in the
// session's mode, the text after that point is seen as the code it is.
func TestValidateFollowsTheSessionSQLMode(t *testing.T) {
	q := `SELECT 'a\' FROM t FOR UPDATE #'`

	if err := Validate(q); err != nil {
		t.Fatalf("default mode: Validate(%q) = %v; the whole tail is one string there", q, err)
	}

	mode, err := sqlModeForParsing("STRICT_TRANS_TABLES,NO_BACKSLASH_ESCAPES")
	if err != nil {
		t.Fatalf("sqlModeForParsing: %v", err)
	}

	if err := validate(q, mode); !errors.Is(err, ErrNotReadOnly) {
		t.Fatalf("NO_BACKSLASH_ESCAPES: validate(%q) = %v, want ErrNotReadOnly", q, err)
	}

	// ANSI_QUOTES turns a double-quoted "string" into an identifier, which
	// does not take backslash escapes either.
	q = `SELECT "a\" FROM t FOR UPDATE #"`

	if err := Validate(q); err != nil {
		t.Fatalf("default mode: Validate(%q) = %v", q, err)
	}

	mode, err = sqlModeForParsing("ANSI_QUOTES")
	if err != nil {
		t.Fatalf("sqlModeForParsing: %v", err)
	}

	if err := validate(q, mode); !errors.Is(err, ErrNotReadOnly) {
		t.Fatalf("ANSI_QUOTES: validate(%q) = %v, want ErrNotReadOnly", q, err)
	}
}

func TestSQLModeForParsing(t *testing.T) {
	for mode, want := range map[string]pmysql.SQLMode{
		"":                                       0,
		"STRICT_TRANS_TABLES,ONLY_FULL_GROUP_BY": 0,
		"no_backslash_escapes":                   pmysql.ModeNoBackslashEscapes,
		"REAL_AS_FLOAT,PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,ANSI": pmysql.ModeANSIQuotes,
		"ANSI_QUOTES,NO_BACKSLASH_ESCAPES":                            pmysql.ModeANSIQuotes | pmysql.ModeNoBackslashEscapes,
	} {
		got, err := sqlModeForParsing(mode)
		if err != nil || got != want {
			t.Errorf("sqlModeForParsing(%q) = %v, %v; want %v", mode, got, err, want)
		}
	}

	for _, mode := range []string{"ORACLE", "PIPES_AS_CONCAT,MSSQL"} {
		if _, err := sqlModeForParsing(mode); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("sqlModeForParsing(%q) = %v, want a refusal", mode, err)
		}
	}
}
