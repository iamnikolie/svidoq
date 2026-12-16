// Package postgres implements the read-only PostgreSQL driver.
//
// Read-only is guaranteed twice over, by two mechanisms that share no code:
//
//  1. Validate parses the statement with libpg_query — the PostgreSQL server's
//     own grammar, compiled to WebAssembly so the binary stays pure Go — and
//     accepts only read node types. Every node of the tree is visited: a
//     data-modifying CTE, a set-operation branch, a subquery and a function
//     argument are all reached.
//  2. Every statement runs inside BEGIN TRANSACTION READ ONLY and is rolled
//     back, so the server refuses a table write (SQLSTATE 25006) even if layer
//     1 were ever bypassed.
//
// Layer 2 covers writes only. A server file read, an advisory lock, a sleep, a
// sequence bump and SQL hidden inside a string argument are not refused by a
// read-only transaction: for those, the function deny-list of layer 1 is the
// only wall.
package postgres

import (
	"errors"
	"fmt"
	"strings"

	pgquery "github.com/pganalyze/pg_query_go/v6"
	pgparse "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// ErrNotReadOnly marks a statement rejected by the read-only validator.
var ErrNotReadOnly = errors.New("statement is not read-only")

// Validate returns nil only when sql is a single read-only statement, read the
// way a server with standard_conforming_strings = on reads it. The driver
// refuses to run anything on a session where that setting is off.
func Validate(sql string) error {
	if strings.IndexByte(sql, 0) >= 0 {
		return fmt.Errorf("%w: the statement contains a NUL byte", ErrNotReadOnly)
	}

	tree, err := pgparse.Parse(sql)
	if err != nil {
		return fmt.Errorf("%w: cannot parse SQL: %v", ErrNotReadOnly, err)
	}

	switch len(tree.GetStmts()) {
	case 0:
		return fmt.Errorf("%w: no statement found", ErrNotReadOnly)
	case 1:
	default:
		return fmt.Errorf("%w: multiple statements are not allowed (found %d)", ErrNotReadOnly, len(tree.GetStmts()))
	}

	stmt := tree.GetStmts()[0].GetStmt()

	if err := checkTopLevel(stmt); err != nil {
		return err
	}

	return walk(stmt.ProtoReflect())
}

// checkTopLevel accepts only read statement types. EXPLAIN is accepted only
// over a read and without ANALYZE, which executes the statement it explains.
func checkTopLevel(stmt *pgquery.Node) error {
	switch {
	case stmt.GetSelectStmt() != nil, stmt.GetVariableShowStmt() != nil:
		return nil
	case stmt.GetExplainStmt() != nil:
		ex := stmt.GetExplainStmt()

		for _, opt := range ex.GetOptions() {
			if strings.EqualFold(opt.GetDefElem().GetDefname(), "analyze") {
				return fmt.Errorf("%w: EXPLAIN ANALYZE executes the statement it explains", ErrNotReadOnly)
			}
		}

		if ex.GetQuery().GetSelectStmt() == nil {
			return fmt.Errorf("%w: EXPLAIN over %s; only a read may be explained", ErrNotReadOnly, stmtKind(ex.GetQuery()))
		}

		return nil
	default:
		return fmt.Errorf("%w: %s", ErrNotReadOnly, refusal(stmt))
	}
}

// walk visits every message under m. It does not know the shape of each node
// type: protobuf reflection reaches every field, so a node kind added to a
// later grammar is still visited, and the checks below fire wherever their
// node appears.
func walk(m protoreflect.Message) error {
	if err := checkNode(m.Interface()); err != nil {
		return err
	}

	var err error

	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Message() != nil:
			l := v.List()
			for i := 0; i < l.Len() && err == nil; i++ {
				err = walk(l.Get(i).Message())
			}
		case fd.Message() != nil && !fd.IsMap():
			err = walk(v.Message())
		}

		return err == nil
	})

	return err
}

// checkNode refuses one node by its own content. Statement nodes other than a
// SELECT are refused wherever they sit: at the top they were already judged
// by checkTopLevel, and below it only a data-modifying CTE or the statement
// under EXPLAIN can put them.
func checkNode(msg protoreflect.ProtoMessage) error {
	switch n := msg.(type) {
	case *pgquery.SelectStmt:
		if n.GetIntoClause() != nil {
			return fmt.Errorf("%w: SELECT ... INTO creates a table", ErrNotReadOnly)
		}

		if len(n.GetLockingClause()) > 0 {
			return fmt.Errorf("%w: %s is a locking read; it changes nothing but stalls every writer",
				ErrNotReadOnly, lockName(n.GetLockingClause()[0].GetLockingClause()))
		}
	case *pgquery.FuncCall:
		name := funcName(n)
		if why := deniedFunction(name); why != "" {
			return fmt.Errorf("%w: %s() %s", ErrNotReadOnly, name, why)
		}
	case *pgquery.InsertStmt, *pgquery.UpdateStmt, *pgquery.DeleteStmt, *pgquery.MergeStmt:
		return fmt.Errorf("%w: %s inside the statement is a write (a data-modifying CTE)",
			ErrNotReadOnly, stmtKindOf(msg))
	default:
		if name := string(msg.ProtoReflect().Descriptor().Name()); strings.HasSuffix(name, "Stmt") &&
			name != "SelectStmt" && name != "ExplainStmt" && name != "VariableShowStmt" {
			return fmt.Errorf("%w: %s inside the statement", ErrNotReadOnly, stmtKindOf(msg))
		}
	}

	return nil
}

func lockName(lc *pgquery.LockingClause) string {
	switch lc.GetStrength() {
	case pgquery.LockClauseStrength_LCS_FORKEYSHARE:
		return "FOR KEY SHARE"
	case pgquery.LockClauseStrength_LCS_FORSHARE:
		return "FOR SHARE"
	case pgquery.LockClauseStrength_LCS_FORNOKEYUPDATE:
		return "FOR NO KEY UPDATE"
	default:
		return "FOR UPDATE"
	}
}

// funcName returns a call's unqualified name, lower-cased. The schema is
// dropped so pg_catalog.pg_read_file is caught like pg_read_file; the case is
// folded so a quoted "PG_READ_FILE" — a different, user-made function — is
// refused too rather than guessed about.
func funcName(f *pgquery.FuncCall) string {
	parts := f.GetFuncname()
	if len(parts) == 0 {
		return ""
	}

	return strings.ToLower(parts[len(parts)-1].GetString_().GetSval())
}

// stmtKind names the statement inside a Node.
func stmtKind(n *pgquery.Node) string {
	if n == nil || n.GetNode() == nil {
		return "an empty statement"
	}

	return stmtKindOf(nodeMessage(n))
}

func nodeMessage(n *pgquery.Node) protoreflect.ProtoMessage {
	m := n.ProtoReflect()
	od := m.Descriptor().Oneofs().ByName("node")

	fd := m.WhichOneof(od)
	if fd == nil {
		return n
	}

	return m.Get(fd).Message().Interface()
}

// stmtKindOf names a statement node the way SQL spells it, for an error.
func stmtKindOf(msg protoreflect.ProtoMessage) string {
	switch s := msg.(type) {
	case *pgquery.InsertStmt:
		return "INSERT"
	case *pgquery.UpdateStmt:
		return "UPDATE"
	case *pgquery.DeleteStmt:
		return "DELETE"
	case *pgquery.MergeStmt:
		return "MERGE"
	case *pgquery.SelectStmt:
		return "SELECT"
	case *pgquery.CopyStmt:
		return "COPY"
	case *pgquery.VacuumStmt:
		if !s.GetIsVacuumcmd() {
			return "ANALYZE"
		}

		return "VACUUM"
	case *pgquery.TransactionStmt:
		return "transaction control (" + strings.TrimPrefix(s.GetKind().String(), "TRANS_STMT_") + ")"
	case *pgquery.VariableSetStmt:
		if s.GetKind() == pgquery.VariableSetKind_VAR_RESET || s.GetKind() == pgquery.VariableSetKind_VAR_RESET_ALL {
			return "RESET"
		}

		return "SET"
	}

	name := strings.TrimSuffix(string(msg.ProtoReflect().Descriptor().Name()), "Stmt")

	return upperWords(name)
}

// upperWords turns a node name like "CreateTableAs" into "CREATE TABLE AS".
func upperWords(name string) string {
	var b strings.Builder

	for i, r := range name {
		if i > 0 && r >= 'A' && r <= 'Z' {
			b.WriteByte(' ')
		}

		b.WriteRune(r)
	}

	return strings.ToUpper(b.String())
}

// refusal explains a refused top-level statement, by the same groups the
// reference lists.
func refusal(stmt *pgquery.Node) string {
	msg := nodeMessage(stmt)
	kind := stmtKindOf(msg)

	switch msg.(type) {
	case *pgquery.InsertStmt, *pgquery.UpdateStmt, *pgquery.DeleteStmt, *pgquery.MergeStmt:
		return kind + " is a write"
	case *pgquery.CreateTableAsStmt:
		return "CREATE TABLE AS creates a table"
	case *pgquery.CopyStmt:
		return "COPY reaches the server's file system or runs a program there"
	case *pgquery.DoStmt, *pgquery.CallStmt:
		return kind + " runs arbitrary code"
	case *pgquery.PrepareStmt, *pgquery.ExecuteStmt, *pgquery.DeallocateStmt,
		*pgquery.DeclareCursorStmt, *pgquery.FetchStmt:
		return kind + " hides the statement that runs"
	case *pgquery.TransactionStmt:
		return kind + " would leave the read-only transaction"
	case *pgquery.VariableSetStmt, *pgquery.DiscardStmt, *pgquery.LockStmt, *pgquery.ListenStmt,
		*pgquery.NotifyStmt, *pgquery.UnlistenStmt, *pgquery.LoadStmt, *pgquery.CheckPointStmt:
		return kind + " changes session or server state"
	case *pgquery.VacuumStmt, *pgquery.ReindexStmt, *pgquery.ClusterStmt, *pgquery.RefreshMatViewStmt:
		return kind + " is heavy maintenance"
	default:
		return kind + " is a write or a session change"
	}
}
