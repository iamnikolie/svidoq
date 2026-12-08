package mysql

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// A table name or LIKE pattern is the caller's text. It must reach the server
// as a parameter, never spliced into the SQL, so no quoting rule — and no
// sql_mode such as NO_BACKSLASH_ESCAPES that changes one — decides where the
// literal ends.
func TestCatalogQueriesCarryTheCallersTextAsParameters(t *testing.T) {
	hostile := `x\' UNION SELECT 1,2,3,4 INTO OUTFILE '/tmp/p' -- `

	for name, build := range map[string]func(string) (string, []any){
		"tables":   tablesQuery,
		"describe": describeQuery,
	} {
		q, args := build(hostile)

		if strings.Contains(q, hostile) || strings.Contains(q, "OUTFILE") {
			t.Errorf("%s: the caller's text is in the SQL: %s", name, q)
		}

		if len(args) != 1 || args[0] != hostile {
			t.Errorf("%s: args = %#v, want the caller's text as the one parameter", name, args)
		}

		// runReadOnly validates every statement, these included: they must pass.
		if err := validate(q, 0); err != nil {
			t.Errorf("%s: the validator refuses svidoq's own catalog query: %v", name, err)
		}
	}

	if q, args := tablesQuery(""); len(args) != 0 || strings.Contains(q, "?") {
		t.Errorf("tables without a pattern: %s %#v, want no parameter", q, args)
	}
}

// captureWarnings swaps the driver's stderr channel for the duration of a test.
func captureWarnings(t *testing.T) *[]string {
	t.Helper()

	var got []string

	prev := warnf
	warnf = func(format string, args ...any) { got = append(got, fmt.Sprintf(format, args...)) }

	t.Cleanup(func() { warnf = prev })

	return &got
}

func openForTest(t *testing.T, dsn string, via Transport) *DB {
	t.Helper()

	db, err := Open("x", dsn, 0, via)
	if err != nil {
		t.Fatalf("Open(%q): %v", dsn, err)
	}

	t.Cleanup(func() { _ = db.Close() })

	return db
}

// A direct connection to another machine is encrypted unless the profile
// says otherwise. Loopback, a unix socket and an ssh tunnel already keep the
// bytes off the network, and are left as they were.
func TestOpenEncryptsDirectConnectionsByDefault(t *testing.T) {
	warnings := captureWarnings(t)

	db := openForTest(t, "u:p@tcp(db.internal:3306)/billing", nil)
	if db.conf.TLS == nil || !db.conf.AllowFallbackToPlaintext {
		t.Fatalf("db.internal without tls=: TLS=%v fallback=%v, want opportunistic TLS",
			db.conf.TLS, db.conf.AllowFallbackToPlaintext)
	}

	for _, dsn := range []string{
		"u:p@tcp(127.0.0.1:3306)/billing",
		"u:p@tcp(localhost:3306)/billing",
		"u:p@tcp([::1]:3306)/billing",
		"u:p@unix(/var/run/mysqld/mysqld.sock)/billing",
	} {
		if db := openForTest(t, dsn, nil); db.conf.TLS != nil {
			t.Errorf("%s: TLS set on a connection that never leaves the machine", dsn)
		}
	}

	if db := openForTest(t, "u:p@tcp(db.internal:3306)/billing", &fakeTransport{}); db.conf.TLS != nil {
		t.Error("TLS forced on a connection that already travels inside an ssh tunnel")
	}

	if len(*warnings) != 0 {
		t.Errorf("unexpected warnings: %q", *warnings)
	}
}

func TestOpenHonoursAnExplicitTLSChoice(t *testing.T) {
	warnings := captureWarnings(t)

	db := openForTest(t, "u:p@tcp(db.internal:3306)/billing?tls=true", nil)
	if db.conf.TLS == nil || db.conf.TLS.InsecureSkipVerify || db.conf.AllowFallbackToPlaintext {
		t.Error("tls=true was weakened")
	}

	if len(*warnings) != 0 {
		t.Errorf("tls=true warned: %q", *warnings)
	}

	db = openForTest(t, "u:p@tcp(db.internal:3306)/billing?tls=false", nil)
	if db.conf.TLS != nil {
		t.Error("tls=false was overridden")
	}

	if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "plain text") {
		t.Errorf("tls=false to another machine: warnings %q, want one about plain text", *warnings)
	}
}

// allowCleartextPasswords puts the password on the wire as written. Without
// a verified TLS link anyone on the path reads it.
func TestOpenRefusesCleartextPasswordsWithoutVerifiedTLS(t *testing.T) {
	captureWarnings(t)

	for _, dsn := range []string{
		"u:p@tcp(db.internal:3306)/billing?allowCleartextPasswords=true",
		"u:p@tcp(db.internal:3306)/billing?allowCleartextPasswords=true&tls=false",
		"u:p@tcp(db.internal:3306)/billing?allowCleartextPasswords=true&tls=skip-verify",
		"u:p@tcp(db.internal:3306)/billing?allowCleartextPasswords=true&tls=preferred",
	} {
		if _, err := Open("x", dsn, 0, nil); err == nil || !strings.Contains(err.Error(), "allowCleartextPasswords") {
			t.Errorf("Open(%q) = %v, want a refusal naming allowCleartextPasswords", dsn, err)
		}
	}

	openForTest(t, "u:p@tcp(db.internal:3306)/billing?allowCleartextPasswords=true&tls=true", nil)
}

// LOAD DATA LOCAL lets the server read any file on this machine. A DSN copied
// from an application config must not switch it back on.
func TestOpenRefusesAllowAllFiles(t *testing.T) {
	db := openForTest(t, "u:p@tcp(127.0.0.1:3306)/billing?allowAllFiles=true", nil)
	if db.conf.AllowAllFiles {
		t.Error("Open kept allowAllFiles=true from the DSN")
	}
}

// In big5, cp932, gb18030, gbk and sjis a backslash can be the second byte of
// a character, so the server and the validator disagree on where a string
// ends. A DSN asking for one of them is refused before anything is dialled.
func TestOpenRefusesCharsetsWhereABackslashCanEndACharacter(t *testing.T) {
	for _, dsn := range []string{
		"u:p@tcp(127.0.0.1:3306)/billing?charset=gbk",
		"u:p@tcp(127.0.0.1:3306)/billing?charset=utf8mb4,sjis",
		"u:p@tcp(127.0.0.1:3306)/billing?charset=BIG5",
		"u:p@tcp(127.0.0.1:3306)/billing?collation=gb18030_chinese_ci",
		"u:p@tcp(127.0.0.1:3306)/billing?collation=cp932_japanese_ci",
	} {
		if _, err := Open("x", dsn, 0, nil); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("Open(%q) = %v, want a refusal", dsn, err)
		}
	}

	for _, dsn := range []string{
		"u:p@tcp(127.0.0.1:3306)/billing?charset=utf8mb4",
		"u:p@tcp(127.0.0.1:3306)/billing?charset=latin1",
		"u:p@tcp(127.0.0.1:3306)/billing?collation=utf8mb4_unicode_ci",
		"u:p@tcp(127.0.0.1:3306)/billing?collation=ujis_japanese_ci",
	} {
		openForTest(t, dsn, nil)
	}
}

func TestCheckCharset(t *testing.T) {
	for _, cs := range []string{"gbk", "GBK", "big5", "cp932", "gb18030", "sjis", "sjis_bin", " gbk "} {
		if err := checkCharset(cs); !errors.Is(err, ErrNotReadOnly) {
			t.Errorf("checkCharset(%q) = %v, want ErrNotReadOnly", cs, err)
		}
	}

	for _, cs := range []string{"utf8mb4", "utf8mb3", "utf8", "latin1", "ascii", "binary", "ujis", "euckr", "gb2312", ""} {
		if err := checkCharset(cs); err != nil {
			t.Errorf("checkCharset(%q) = %v, want nil", cs, err)
		}
	}
}
