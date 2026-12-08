// Package mysql implements the read-only MySQL/MariaDB driver.
//
// Read-only is guaranteed twice over, by two mechanisms that share no code:
//
//  1. Validate parses the statement with the TiDB MySQL parser and accepts only
//     read node types. A parser is used rather than a prefix or regexp check
//     because "SELECT" is not the same thing as "read": SELECT ... INTO OUTFILE
//     writes to the filesystem, and a semicolon turns one statement into two.
//  2. Every statement runs inside START TRANSACTION READ ONLY, so the server
//     rejects a write (error 1792) even if layer 1 were ever bypassed.
//
// Layer 2 covers writes to tables only. A file written by INTO OUTFILE, a lock
// taken by a locking read and the side effects of a few built-in functions are
// not table writes: for those, layer 1 is the only wall, and it has to see the
// whole statement — every branch of a UNION, every subquery — exactly as the
// server will read it.
//
// Neither layer is a substitute for a SELECT-only database grant where you can
// get one. They exist for the common case where you cannot: a shared
// application credential you do not own.
package mysql

import (
	"errors"
	"fmt"
	"strings"

	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	pmysql "github.com/pingcap/tidb/pkg/parser/mysql"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver" // registers the value-expr driver for standalone parsing
)

// ErrNotReadOnly marks a statement rejected by the read-only validator.
var ErrNotReadOnly = errors.New("statement is not read-only")

// Validate returns nil only when sql is a single read-only statement, read the
// way a server in the default sql_mode reads it.
func Validate(sql string) error {
	return validate(sql, 0)
}

// validate checks sql as a server in the given sql_mode lexes it. The mode
// matters: with NO_BACKSLASH_ESCAPES or ANSI_QUOTES the server ends a quoted
// string somewhere else than the default parser does, and whatever falls in
// between would be code to one and a string to the other.
func validate(sql string, mode pmysql.SQLMode) error {
	if strings.IndexByte(sql, 0) >= 0 {
		return fmt.Errorf("%w: the statement contains a NUL byte", ErrNotReadOnly)
	}

	if c := executableComment(sql); c != "" {
		return fmt.Errorf("%w: executable comments (%s ... */) are refused: the server runs their content, "+
			"which the parser may not see", ErrNotReadOnly, c)
	}

	// Under ANSI_QUOTES the server reads "..." as an identifier, where a
	// backslash is an ordinary character; the parser lexes it as a string
	// first, where a backslash escapes the quote. Where they could disagree,
	// refuse rather than guess.
	if mode.HasANSIQuotesMode() && strings.ContainsRune(sql, '"') && strings.ContainsRune(sql, '\\') {
		return fmt.Errorf("%w: the session's sql_mode has ANSI_QUOTES, and a backslash next to double quotes "+
			"is read differently by the server and the validator; use backticks for identifiers", ErrNotReadOnly)
	}

	p := parser.New()
	p.SetSQLMode(mode)

	stmts, _, err := p.Parse(sql, "", "")
	if err != nil {
		return fmt.Errorf("%w: cannot parse SQL: %v", ErrNotReadOnly, err)
	}

	switch len(stmts) {
	case 0:
		return fmt.Errorf("%w: no statement found", ErrNotReadOnly)
	case 1:
	default:
		return fmt.Errorf("%w: multiple statements are not allowed (found %d)", ErrNotReadOnly, len(stmts))
	}

	stmt := stmts[0]

	if err := checkTopLevel(stmt); err != nil {
		return err
	}

	// The top-level type says what kind of statement it is; the walk says
	// whether anything inside it writes or locks. A UNION branch, a derived
	// table, a CTE and the statement under EXPLAIN ANALYZE are all reached.
	w := &readOnlyWalker{}
	stmt.Accept(w)

	return w.err
}

// checkTopLevel accepts only read statement types. EXPLAIN is accepted only
// over a read: EXPLAIN ANALYZE executes the statement it explains, and a plain
// EXPLAIN of a write serves nothing a read-only tool is for.
func checkTopLevel(stmt ast.StmtNode) error {
	switch s := stmt.(type) {
	case *ast.SelectStmt, *ast.SetOprStmt, *ast.ShowStmt:
		return nil
	case *ast.ExplainStmt: // covers EXPLAIN, EXPLAIN ANALYZE and DESCRIBE
		switch s.Stmt.(type) {
		case *ast.SelectStmt, *ast.SetOprStmt, *ast.ShowStmt:
			return nil
		default:
			what := "EXPLAIN"
			if s.Analyze {
				what = "EXPLAIN ANALYZE (which executes it)"
			}

			return fmt.Errorf("%w: %s over %s", ErrNotReadOnly, what, stmtKind(s.Stmt))
		}
	default:
		return fmt.Errorf("%w: %s is a write or a session change", ErrNotReadOnly, stmtKind(stmt))
	}
}

// readOnlyWalker visits every node of an accepted statement and stops at the
// first one that is not a read.
type readOnlyWalker struct {
	err error
}

func (w *readOnlyWalker) Enter(n ast.Node) (ast.Node, bool) {
	if w.err != nil {
		return n, true
	}

	switch x := n.(type) {
	case *ast.SelectIntoOption:
		// SELECT ... INTO OUTFILE / DUMPFILE writes to the server's filesystem,
		// which the read-only transaction does not cover.
		w.err = fmt.Errorf("%w: SELECT ... INTO writes to the filesystem", ErrNotReadOnly)
	case *ast.SelectStmt:
		if x.SelectIntoOpt != nil {
			w.err = fmt.Errorf("%w: SELECT ... INTO writes to the filesystem", ErrNotReadOnly)

			break
		}

		// A locking read changes no rows but takes locks, which on a busy
		// server stalls the writers. "Reads nothing but blocks production" is
		// not the promise this tool makes — in a subquery no more than on top.
		if x.LockInfo != nil && x.LockInfo.LockType != ast.SelectLockNone {
			w.err = fmt.Errorf("%w: a locking read (FOR UPDATE / FOR SHARE / LOCK IN SHARE MODE) blocks writers",
				ErrNotReadOnly)
		}
	case *ast.FuncCallExpr:
		if why, ok := refusedFunctions[x.FnName.L]; ok {
			w.err = fmt.Errorf("%w: %s() %s", ErrNotReadOnly, strings.ToUpper(x.FnName.L), why)
		}
	}

	return n, w.err != nil
}

func (w *readOnlyWalker) Leave(n ast.Node) (ast.Node, bool) {
	return n, w.err == nil
}

// refusedFunctions have effects that are not table writes, so the read-only
// transaction lets them through. Stored functions are not listed: whatever
// they write to a table, layer 2 refuses.
var refusedFunctions = map[string]string{
	ast.LoadFile:        "reads a file from the server's filesystem",
	ast.GetLock:         "takes a named lock that outlives the statement",
	ast.ReleaseLock:     "releases a named lock",
	ast.ReleaseAllLocks: "releases named locks",
	ast.NextVal:         "advances a sequence",
	ast.SetVal:          "moves a sequence",
	ast.Benchmark:       "burns server CPU by design",
}

// executableComment returns the opening of the first executable comment in
// sql, or "". MySQL runs the content of /*! ... */ and MariaDB also runs
// /*M! ... */; the TiDB parser treats the second as a plain comment and does
// not agree with either server on every version number. A read-only tool loses
// nothing by refusing both. The check is on the raw text, so the same
// characters inside a string literal are refused too — a false positive that
// costs a rewrite of the query, never a write.
func executableComment(sql string) string {
	for i := 0; i+2 < len(sql); i++ {
		if sql[i] != '/' || sql[i+1] != '*' {
			continue
		}

		switch {
		case sql[i+2] == '!':
			return "/*!"
		case (sql[i+2] == 'M' || sql[i+2] == 'm') && i+3 < len(sql) && sql[i+3] == '!':
			return sql[i : i+4]
		}
	}

	return ""
}

// sqlModeForParsing turns a session's @@sql_mode into the parser flags that
// change how a statement is lexed. Only two do: NO_BACKSLASH_ESCAPES (a
// backslash no longer escapes a quote) and ANSI_QUOTES (double quotes delimit
// identifiers). MariaDB's ORACLE and MSSQL modes change the grammar itself in
// ways this parser cannot follow, so a session in them is refused.
func sqlModeForParsing(sessionMode string) (pmysql.SQLMode, error) {
	var mode pmysql.SQLMode

	for _, part := range strings.Split(sessionMode, ",") {
		switch strings.ToUpper(strings.TrimSpace(part)) {
		case "NO_BACKSLASH_ESCAPES":
			mode |= pmysql.ModeNoBackslashEscapes
		case "ANSI_QUOTES", "ANSI", "DB2", "POSTGRESQL", "MAXDB":
			mode |= pmysql.ModeANSIQuotes
		case "ORACLE", "MSSQL":
			return 0, fmt.Errorf("%w: the session's sql_mode includes %s, whose grammar the validator cannot follow",
				ErrNotReadOnly, strings.ToUpper(strings.TrimSpace(part)))
		}
	}

	return mode, nil
}

// backslashTrailCharsets are the character sets in which 0x5C, a backslash
// on its own, can be the second byte of a multibyte character. A server whose
// client character set is one of them reads 0xBF 0x5C as one character and
// ends a string at the quote after it, where the parser — which reads bytes as
// UTF-8 — sees an escaped quote and keeps the string open. What sits between
// is code to the server and text to the validator, so such a session is
// refused outright.
var backslashTrailCharsets = map[string]bool{
	"big5":    true,
	"cp932":   true,
	"gb18030": true,
	"gbk":     true,
	"sjis":    true,
}

// checkCharset refuses a character set, or a collation of one, that the
// validator cannot lex the way the server does. A collation is named after
// its character set: gbk_chinese_ci.
func checkCharset(name string) error {
	cs := strings.ToLower(strings.TrimSpace(name))
	if i := strings.IndexByte(cs, '_'); i > 0 {
		cs = cs[:i]
	}

	if backslashTrailCharsets[cs] {
		return fmt.Errorf("%w: character set %s lets a backslash end a multibyte character, so the server "+
			"and the validator would read string literals differently; use utf8mb4", ErrNotReadOnly, cs)
	}

	return nil
}

// stmtKind names the rejected statement in the error, because "not read-only"
// alone leaves the caller guessing which part of a long query was the problem.
func stmtKind(n ast.StmtNode) string {
	switch n.(type) {
	case *ast.InsertStmt:
		return "INSERT/REPLACE"
	case *ast.UpdateStmt:
		return "UPDATE"
	case *ast.DeleteStmt:
		return "DELETE"
	case *ast.CreateTableStmt, *ast.CreateDatabaseStmt, *ast.CreateIndexStmt, *ast.CreateViewStmt:
		return "CREATE"
	case *ast.DropTableStmt, *ast.DropDatabaseStmt, *ast.DropIndexStmt:
		return "DROP"
	case *ast.AlterTableStmt, *ast.AlterDatabaseStmt:
		return "ALTER"
	case *ast.TruncateTableStmt:
		return "TRUNCATE"
	case *ast.RenameTableStmt:
		return "RENAME"
	case *ast.GrantStmt, *ast.RevokeStmt, *ast.CreateUserStmt, *ast.DropUserStmt, *ast.SetPwdStmt:
		return "a privilege statement"
	case *ast.SetStmt, *ast.SetSessionStatesStmt:
		return "SET"
	case *ast.UseStmt:
		return "USE"
	case *ast.LoadDataStmt:
		return "LOAD DATA"
	case *ast.CallStmt:
		return "CALL"
	case *ast.BeginStmt, *ast.CommitStmt, *ast.RollbackStmt:
		return "a transaction statement"
	case *ast.LockTablesStmt, *ast.UnlockTablesStmt:
		return "LOCK/UNLOCK TABLES"
	case *ast.FlushStmt:
		return "FLUSH"
	case *ast.KillStmt:
		return "KILL"
	default:
		return fmt.Sprintf("%T", n)
	}
}
