package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/iamnikolie/svidoq/internal/datasource"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
)

var (
	// ErrWriteBlocked wraps SQLSTATE 25006, a write refused by the read-only
	// transaction. Seeing it means layer 1 let something through and layer 2
	// caught it — worth reporting as a bug.
	ErrWriteBlocked = errors.New("write blocked by the read-only transaction")
	// ErrConnectionFailed wraps a failure to connect.
	ErrConnectionFailed = errors.New("connection failed")
	// ErrQueryTimeout means a statement ran past --timeout and was stopped.
	ErrQueryTimeout = errors.New("query timed out")
)

// SQLSTATE codes the driver tells apart.
const (
	stateReadOnlyTx        = "25006" // read_only_sql_transaction
	stateQueryCanceled     = "57014" // statement_timeout, or a cancel request
	stateLockNotAvailable  = "55P03" // lock_timeout
	stateIdleInTxTimeout   = "25P03" // idle_in_transaction_session_timeout
	stateInsufficientPriv  = "42501"
	stateUndefinedTable    = "42P01"
	stateUndefinedFunction = "42883"
	stateTooManyConns      = "53300"
	stateInvalidCatalog    = "3D000" // the server has no such database
)

// warnf writes a warning to stderr. The driver has no other channel to the
// user.
var warnf = func(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "svidoq: warning: "+format+"\n", args...)
}

// Transport carries connections to the server another way than a direct
// dial — an SSH tunnel. It only moves bytes: every statement still passes the
// validator and the read-only transaction, whichever way it travels.
type Transport interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	Close() error
}

// DB is a read-only PostgreSQL datasource. It holds no connection between
// calls: each call connects, runs inside one read-only transaction and
// disconnects, so nothing depends on session state, and a PgBouncer in
// transaction mode in front of the server works.
type DB struct {
	name       string
	conf       *pgconn.Config
	searchPath string
	via        Transport

	// noReadOnlyParam is set once a pooler refused the
	// default_transaction_read_only startup parameter.
	noReadOnlyParam bool

	loginOnce sync.Once
	types     map[uint32]pgType

	// noValidate skips layer 1, so an integration test can prove the
	// read-only transaction refuses a write on its own. Nothing outside a
	// test sets it.
	noValidate bool
	// noServerCap skips statement_timeout, so an integration test can prove
	// the cancel request sent at the client deadline on its own.
	noServerCap bool
}

// startupParams are set on every connection, whatever the profile says. The
// statement is lexed under standard_conforming_strings, which the validator
// assumes on; the rest make the output the same on every server. A pooler in
// transaction mode accepts all but default_transaction_read_only, which is
// dropped (with the read-only transaction still in place) when it refuses it.
var startupParams = map[string]string{
	"application_name":              "svidoq",
	"client_encoding":               "UTF8",
	"TimeZone":                      "UTC",
	"DateStyle":                     "ISO, YMD",
	"standard_conforming_strings":   "on",
	"default_transaction_read_only": "on",
}

// Open parses a postgres URL and prepares to dial it, directly or through
// via. It does not contact the server; the first call does. The DB owns via
// from here on.
func Open(name, dsn, searchPath string, connectTimeout time.Duration, via Transport) (db *DB, err error) {
	if via != nil {
		defer func() {
			if err != nil {
				_ = via.Close()
			}
		}()
	}

	conf, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse postgres url: %v", redactErr(err))
	}

	// A parameter pgconn does not know becomes a session setting sent at
	// startup. None of those is svidoq's business to pass on: options= or
	// default_transaction_read_only=off would reach the server as written.
	for k := range conf.RuntimeParams {
		if k != "application_name" && k != "client_encoding" {
			return nil, fmt.Errorf("params: %q is not accepted for postgres (only connection settings such as sslmode, "+
				"sslrootcert, connect_timeout)", k)
		}
	}

	conf.RuntimeParams = map[string]string{}
	for k, v := range startupParams {
		conf.RuntimeParams[k] = v
	}

	if conf.Database == "" {
		conf.Database = "postgres"
	}

	if connectTimeout > 0 {
		conf.ConnectTimeout = connectTimeout
	}

	if via != nil {
		conf.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := via.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}

			return addrConn{Conn: c, remote: dialedAddr{network, addr}}, nil
		}
		// The host name is resolved at the far end of the tunnel, not here.
		conf.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	} else {
		warnPlainText(conf)
	}

	// On a deadline, ask the server to cancel the statement over the
	// protocol's own cancel request (dialled the same way as the connection),
	// then give up on the socket if it still does not answer.
	conf.BuildContextWatcherHandler = func(pc *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{Conn: pc, DeadlineDelay: cancelGrace}
	}

	path, err := quoteSearchPath(searchPath)
	if err != nil {
		return nil, err
	}

	return &DB{name: name, conf: conf, searchPath: path, via: via, types: map[uint32]pgType{}}, nil
}

// addrConn reports the address it was dialled at as its remote address. A
// forwarded SSH channel reports 0.0.0.0:0, and pgconn dials the cancel request
// to the connection's remote address: without this the cancel request would
// be sent nowhere.
type addrConn struct {
	net.Conn
	remote net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.remote }

type dialedAddr struct{ network, addr string }

func (a dialedAddr) Network() string { return a.network }
func (a dialedAddr) String() string  { return a.addr }

// cancelGrace is how long the server has to answer a cancel request before
// the socket is abandoned.
const cancelGrace = 3 * time.Second

// warnPlainText warns when a remote server is reached without TLS. sslmode
// prefer (pgconn's default) tries TLS first, the way MySQL's default does.
func warnPlainText(conf *pgconn.Config) {
	if conf.TLSConfig != nil || strings.HasPrefix(conf.Host, "/") || isLoopback(conf.Host) {
		return
	}

	warnf("%s: sslmode=disable, queries and results cross the network in plain text", conf.Host)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// quoteSearchPath turns "public, audit" into a quoted identifier list for SET
// LOCAL search_path. Each name is quoted, so a name cannot carry SQL.
func quoteSearchPath(path string) (string, error) {
	var parts []string

	for _, p := range strings.Split(path, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}

		if strings.ContainsAny(p, "\"\x00") {
			return "", fmt.Errorf("search_path: %q is not a plain schema name", p)
		}

		parts = append(parts, `"`+p+`"`)
	}

	if len(parts) == 0 {
		parts = []string{`"public"`}
	}

	return strings.Join(parts, ", "), nil
}

// redactErr drops a URL from a parse error: it may carry the password.
func redactErr(err error) string {
	s := err.Error()
	if i := strings.Index(s, "postgres://"); i >= 0 {
		return s[:i] + "<url>"
	}

	if i := strings.Index(s, "postgresql://"); i >= 0 {
		return s[:i] + "<url>"
	}

	return s
}

// Name returns the configured schema name.
func (d *DB) Name() string { return d.name }

// Driver returns the driver identifier.
func (d *DB) Driver() string { return "postgres" }

// Close releases the transport.
func (d *DB) Close() error {
	if d.via != nil {
		return d.via.Close()
	}

	return nil
}

// Query validates that sql is read-only, then runs it.
func (d *DB) Query(ctx context.Context, query string, opts datasource.QueryOpts) (*datasource.Result, error) {
	if err := Validate(query); err != nil {
		return nil, err
	}

	res, err := d.run(ctx, opts, stmt{sql: query})
	if err != nil {
		return nil, err
	}

	return res[0], nil
}

// Explain runs plain EXPLAIN over a statement that must itself be a read;
// with opts.PlanJSON, EXPLAIN (FORMAT JSON).
func (d *DB) Explain(ctx context.Context, query string, opts datasource.QueryOpts) (*datasource.Result, error) {
	if err := Validate(query); err != nil {
		return nil, err
	}

	prefix := "EXPLAIN "
	if opts.PlanJSON {
		prefix = "EXPLAIN (FORMAT JSON) "
	}

	// A newline, so a trailing -- comment in query cannot swallow anything.
	res, err := d.run(ctx, opts, stmt{sql: prefix + query + "\n"})
	if err != nil {
		return nil, err
	}

	return res[0], nil
}

// stmt is one statement of a call, with its text parameters.
type stmt struct {
	sql  string
	args []string
}

// session is what svidoq learns about a connection before running anything.
type session struct {
	version  string
	scs      string
	user     string
	database string
	risky    []string
}

// run is the only path to the server. It connects, opens a read-only
// transaction, checks the session, sets the timeouts, runs each statement —
// validated again here, so no caller can forget it — and rolls back.
func (d *DB) run(ctx context.Context, opts datasource.QueryOpts, stmts ...stmt) ([]*datasource.Result, error) {
	if !d.noValidate {
		for _, s := range stmts {
			if err := Validate(s.sql); err != nil {
				return nil, err
			}
		}
	}

	if opts.Timeout > 0 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	start := time.Now()

	conn, err := d.connect(ctx)
	if err != nil {
		return nil, err
	}

	closeConn := func() {
		cctx, cancel := context.WithTimeout(context.Background(), cancelGrace)
		defer cancel()

		_ = conn.Close(cctx)
	}
	defer closeConn()

	if _, err := d.begin(ctx, conn, opts); err != nil {
		return nil, d.queryError(ctx, err, opts.Timeout)
	}

	out := make([]*datasource.Result, 0, len(stmts))

	for _, s := range stmts {
		res, truncated, err := d.exec(ctx, conn, s, opts)
		if err != nil {
			return nil, d.queryError(ctx, err, opts.Timeout)
		}

		res.ElapsedMS = time.Since(start).Milliseconds()
		out = append(out, res)

		if truncated {
			// The rest of the result is still on the wire. Hanging up ends
			// the statement and the transaction without reading it.
			return out, nil
		}
	}

	if err := conn.Exec(ctx, "ROLLBACK").Close(); err != nil {
		return nil, d.queryError(ctx, err, opts.Timeout)
	}

	return out, nil
}

// connect dials one connection. A pooler that refuses
// default_transaction_read_only at startup gets a second attempt without it:
// the read-only transaction every statement runs in still stands.
func (d *DB) connect(ctx context.Context) (*pgconn.PgConn, error) {
	conf := d.conf
	if d.noReadOnlyParam {
		conf = withoutReadOnlyParam(conf)
	}

	var conn *pgconn.PgConn

	err := datasource.RetryBusy(ctx, atConnectionLimit, func() (err error) {
		conn, err = pgconn.ConnectConfig(ctx, conf)

		return err
	})
	if err != nil && !d.noReadOnlyParam && strings.Contains(err.Error(), "unsupported startup parameter") {
		d.noReadOnlyParam = true

		conn, err = pgconn.ConnectConfig(ctx, withoutReadOnlyParam(d.conf))
	}

	if err != nil {
		return nil, connectError(err)
	}

	return conn, nil
}

// atConnectionLimit reports a refusal that passes by itself: the role's, the
// database's or the server's connection limit is taken up at this moment.
func atConnectionLimit(err error) bool {
	var pe *pgconn.PgError

	return errors.As(err, &pe) && pe.Code == stateTooManyConns
}

// connectError tells a server that has no such database from one that could
// not be reached or refused the login.
func connectError(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == stateInvalidCatalog {
		return fmt.Errorf("%w: %s", datasource.ErrNoDatabase, pe.Message)
	}

	return fmt.Errorf("%w: %v", ErrConnectionFailed, redactErr(err))
}

func withoutReadOnlyParam(conf *pgconn.Config) *pgconn.Config {
	c := conf.Copy()
	delete(c.RuntimeParams, "default_transaction_read_only")

	return c
}

// begin opens the read-only transaction, checks the session and sets the
// per-transaction settings. Every setting is SET LOCAL: it ends with the
// transaction, so a pooler hands the server connection back untouched.
func (d *DB) begin(ctx context.Context, conn *pgconn.PgConn, opts datasource.QueryOpts) (session, error) {
	if err := conn.Exec(ctx, "BEGIN TRANSACTION READ ONLY").Close(); err != nil {
		return session{}, fmt.Errorf("begin read-only transaction: %w", err)
	}

	s, err := probeSession(ctx, conn)
	if err != nil {
		return session{}, err
	}

	// The validator reads '...\' the way a server with
	// standard_conforming_strings = on does. A session where it is off would
	// end a string literal somewhere else.
	if s.scs != "on" {
		return session{}, fmt.Errorf("%w: the session has standard_conforming_strings = %s; svidoq parses statements "+
			"as the server does only when it is on", ErrNotReadOnly, s.scs)
	}

	if len(s.risky) > 0 {
		d.loginOnce.Do(func() {
			warnf("%s is not a read-only login (%s)", s.user, strings.Join(s.risky, ", "))
		})
	}

	set := []string{
		"SET LOCAL search_path = " + d.searchPath,
		"SET LOCAL TimeZone = 'UTC'",
		"SET LOCAL DateStyle = 'ISO, YMD'",
		"SET LOCAL IntervalStyle = 'postgres'",
		"SET LOCAL extra_float_digits = 1",
	}

	if opts.Timeout > 0 && !d.noServerCap {
		left := opts.Timeout
		if deadline, ok := ctx.Deadline(); ok {
			left = time.Until(deadline)
		}

		ms := strconv.FormatInt(max(serverCap(left).Milliseconds(), 1), 10)
		idle := strconv.FormatInt(max(opts.Timeout.Milliseconds(), 1000), 10)

		set = append(set,
			"SET LOCAL statement_timeout = "+ms,
			"SET LOCAL lock_timeout = "+ms,
			"SET LOCAL idle_in_transaction_session_timeout = "+idle)
	}

	if err := conn.Exec(ctx, strings.Join(set, "; ")).Close(); err != nil {
		return session{}, fmt.Errorf("set session limits: %w", err)
	}

	return s, nil
}

// probeSession asks who and where the connection is, and which of the
// login's attributes make it more than a reader (layer 0, a check only).
func probeSession(ctx context.Context, conn *pgconn.PgConn) (session, error) {
	rr := conn.ExecParams(ctx, "SELECT current_setting('server_version'), current_setting('standard_conforming_strings'),"+
		" current_user, current_database(),"+
		" coalesce(r.rolsuper, false), coalesce(r.rolcreatedb, false), coalesce(r.rolcreaterole, false),"+
		" coalesce(r.rolreplication, false), coalesce(r.rolbypassrls, false)"+
		" FROM (SELECT 1) one LEFT JOIN pg_catalog.pg_roles r ON r.rolname = current_user",
		nil, nil, nil, nil)

	var s session

	for rr.NextRow() {
		v := rr.Values()
		s.version, s.scs, s.user, s.database = string(v[0]), string(v[1]), string(v[2]), string(v[3])

		for i, attr := range []string{"superuser", "createdb", "createrole", "replication", "bypassrls"} {
			if string(v[4+i]) == "t" {
				s.risky = append(s.risky, attr)
			}
		}
	}

	if _, err := rr.Close(); err != nil {
		return session{}, fmt.Errorf("probe session: %w", err)
	}

	return s, nil
}

// serverCap is the statement cap to set on the server for a client deadline,
// a little shorter than the deadline so the server stops the statement and
// says why, instead of the client hanging up on it.
func serverCap(timeout time.Duration) time.Duration {
	margin := min(max(timeout/10, 50*time.Millisecond), 2*time.Second)
	if timeout <= 2*margin {
		return timeout
	}

	return timeout - margin
}

// exec runs one statement: describe it, learn its column types, then read at
// most opts.Limit rows. bytea columns come in binary, so their length is the
// value's length and no hex text twice its size is built.
func (d *DB) exec(ctx context.Context, conn *pgconn.PgConn, s stmt, opts datasource.QueryOpts) (*datasource.Result, bool, error) {
	desc, err := conn.Prepare(ctx, "", s.sql, nil)
	if err != nil {
		return nil, false, err
	}

	types, err := d.lookupTypes(ctx, conn, desc.Fields)
	if err != nil {
		return nil, false, err
	}

	formats := make([]int16, len(desc.Fields))
	cols := make([]string, len(desc.Fields))

	for i, f := range desc.Fields {
		cols[i] = f.Name
		if types[i].name == "bytea" {
			formats[i] = 1 // binary
		}
	}

	params := make([][]byte, len(s.args))
	for i, a := range s.args {
		params[i] = []byte(a)
	}

	// The type lookup above reused the unnamed statement, so the statement
	// is sent again here, with a format per column.
	rr := conn.ExecParams(ctx, s.sql, params, nil, nil, formats)

	rows := []map[string]any{}
	truncated := false

	for rr.NextRow() {
		if len(rows) == opts.Limit {
			truncated = true

			break
		}

		row := make(map[string]any, len(cols))
		for i, raw := range rr.Values() {
			row[cols[i]] = convert(copyBytes(raw, types[i]), types[i], opts.ByteaHex)
		}

		rows = append(rows, row)
	}

	res := &datasource.Result{Schema: d.name, Columns: cols, Rows: rows, RowCount: len(rows), Truncated: truncated}

	if truncated {
		return res, true, nil
	}

	if _, err := rr.Close(); err != nil {
		return nil, false, err
	}

	return res, false, nil
}

// copyBytes keeps a value past the next row read. A bytea value is not
// copied: only its length and first bytes are kept, by convert, straight away.
func copyBytes(raw []byte, t pgType) []byte {
	if raw == nil || t.name == "bytea" {
		return raw
	}

	return append([]byte{}, raw...)
}

// lookupTypes names each result column's type from pg_type, once per OID per
// process. An extension type such as vector has no fixed OID, so a name is
// the only reliable key.
func (d *DB) lookupTypes(ctx context.Context, conn *pgconn.PgConn, fields []pgconn.FieldDescription) ([]pgType, error) {
	var missing []string

	for _, f := range fields {
		if _, ok := d.types[f.DataTypeOID]; !ok {
			missing = append(missing, strconv.FormatUint(uint64(f.DataTypeOID), 10))
		}
	}

	if len(missing) > 0 {
		rr := conn.ExecParams(ctx, "SELECT t.oid, t.typname, t.typcategory, coalesce(e.typname, ''), coalesce(e.typcategory, '')"+
			" FROM pg_catalog.pg_type t LEFT JOIN pg_catalog.pg_type e ON e.oid = t.typelem AND t.typcategory = 'A'"+
			" WHERE t.oid = ANY($1::oid[])",
			[][]byte{[]byte("{" + strings.Join(missing, ",") + "}")}, nil, nil, nil)

		for rr.NextRow() {
			v := rr.Values()

			oid, _ := strconv.ParseUint(string(v[0]), 10, 32)
			d.types[uint32(oid)] = pgType{name: string(v[1]), category: firstByte(v[2]), elemName: string(v[3]), elemCat: firstByte(v[4])}
		}

		if _, err := rr.Close(); err != nil {
			return nil, fmt.Errorf("look up column types: %w", err)
		}
	}

	out := make([]pgType, len(fields))
	for i, f := range fields {
		out[i] = d.types[f.DataTypeOID]
	}

	return out, nil
}

func firstByte(b []byte) byte {
	if len(b) == 0 {
		return 0
	}

	return b[0]
}

// queryError maps a failed call to what the agent should do about it.
func (d *DB) queryError(ctx context.Context, err error, timeout time.Duration) error {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		if ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w after %s: client deadline, cancel request sent; the connection was closed",
				ErrQueryTimeout, timeout)
		}

		return err
	}

	switch pe.Code {
	case stateReadOnlyTx:
		return fmt.Errorf("%w: %s", ErrWriteBlocked, pe.Message)
	case stateQueryCanceled:
		if ctx.Err() != nil {
			return fmt.Errorf("%w after %s: client deadline, cancel request sent", ErrQueryTimeout, timeout)
		}

		return fmt.Errorf("%w after %s: stopped by the server (%s)", ErrQueryTimeout, timeout, pe.Message)
	case stateLockNotAvailable:
		return fmt.Errorf("%w after %s: stopped by the server while waiting for a lock (%s)", ErrQueryTimeout, timeout, pe.Message)
	case stateIdleInTxTimeout:
		return fmt.Errorf("%w after %s: the server ended the idle transaction", ErrQueryTimeout, timeout)
	case stateInsufficientPriv:
		return fmt.Errorf("%s — the login lacks a grant: ask for it, do not look for another login", pe.Message)
	case stateUndefinedTable:
		return fmt.Errorf("%s — check the name, its schema and search_path (%s)", pe.Message, d.searchPath)
	case stateUndefinedFunction:
		return fmt.Errorf("%s%s", pe.Message, hintOf(pe))
	}

	return fmt.Errorf("%s (SQLSTATE %s)%s", pe.Message, pe.Code, hintOf(pe))
}

func hintOf(pe *pgconn.PgError) string {
	if pe.Hint == "" {
		return ""
	}

	return "; hint: " + pe.Hint
}
