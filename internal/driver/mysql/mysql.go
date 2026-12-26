package mysql

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/iamnikolie/svidoq/internal/datasource"
)

var (
	// ErrWriteBlocked wraps MySQL error 1792, a write refused by the read-only
	// transaction. Seeing it means layer 1 let something through and layer 2
	// caught it — worth reporting as a bug.
	ErrWriteBlocked = errors.New("write blocked by the read-only transaction")
	// ErrConnectionFailed wraps a failure to acquire a connection.
	ErrConnectionFailed = errors.New("connection failed")
)

// DB is a read-only MySQL/MariaDB datasource.
type DB struct {
	name      string
	db        *sql.DB
	multiStmt bool

	// capWarned makes the "no server-side cap" warning appear once per
	// process, not once per query.
	capWarned sync.Once
	// noServerCap skips the server-side cap, so an integration test can prove
	// the KILL QUERY path on its own.
	noServerCap bool
	// noValidate skips layer 1 inside runReadOnly, so an integration test can
	// prove the read-only transaction refuses a write on its own. Nothing
	// outside a test sets it.
	noValidate bool

	// via carries every connection when set, and is closed with the pool.
	via Transport

	// conf is the driver configuration the pool was opened with, after
	// svidoq's overrides, so tests can assert what a DSN could not re-enable.
	conf *mysqldriver.Config
}

// Transport carries connections to the server another way than a direct
// dial — an SSH tunnel. It only moves bytes: every statement still passes the
// validator and the read-only transaction, whichever way it travels.
type Transport interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	Close() error
}

// Open dials a DSN, directly or through via when it is not nil. It does not
// contact the server; the first query does. The DB owns via from here on: it
// is closed with the DB, or before Open returns an error.
func Open(name, dsn string, connectTimeout time.Duration, via Transport) (db *DB, err error) {
	if via != nil {
		defer func() {
			if err != nil {
				_ = via.Close()
			}
		}()
	}

	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}

	if connectTimeout > 0 {
		cfg.Timeout = connectTimeout
	}

	if err := checkDSNCharsets(cfg); err != nil {
		return nil, err
	}

	if via != nil {
		if err := checkTransportable(cfg); err != nil {
			return nil, err
		}

		cfg.DialFunc = via.DialContext
	}

	// Refuse multi-statement mode whatever the DSN asked for. The validator
	// already rejects two statements in one call, but a driver that cannot
	// send them is a second wall that no future code path can walk around —
	// and a read-only tool has no use for the feature.
	cfg.MultiStatements = false

	// Interpolation would build the final SQL client-side, out of reach of the
	// server's own parsing. Keep statements going over the wire as written.
	cfg.InterpolateParams = false

	// LOAD DATA LOCAL lets the server ask for any file on this machine, in
	// answer to any statement. svidoq never sends LOAD DATA, so nothing it
	// does needs the server to read a local file.
	cfg.AllowAllFiles = false

	if via == nil {
		if err := secureDirect(cfg); err != nil {
			return nil, err
		}
	}

	connector, err := mysqldriver.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("build connector: %w", err)
	}

	// A read-only CLI never needs concurrency; a small pool keeps the
	// connection count on a shared production server unremarkable.
	pool := sql.OpenDB(connector)
	pool.SetMaxOpenConns(2)
	pool.SetMaxIdleConns(1)

	return &DB{name: name, db: pool, multiStmt: cfg.MultiStatements, via: via, conf: cfg}, nil
}

// secureDirect sets transport security for a connection that does not go
// through an SSH tunnel. A server on loopback is left alone. Otherwise a DSN
// that says nothing about TLS gets it opportunistically — encrypted whenever
// the server offers TLS, without certificate verification, since a managed
// database's CA is rarely in the system store and a verified default would
// break those profiles. An explicit tls= is honoured, with a warning when it
// leaves the link in plain text. A cleartext password is refused unless the
// link is verified TLS.
func secureDirect(cfg *mysqldriver.Config) error {
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		host = cfg.Addr
	}

	if cfg.Net == "unix" || isLoopback(host) {
		return nil
	}

	if cfg.TLS == nil && cfg.TLSConfig == "" {
		cfg.TLS = &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12} //nolint:gosec // opportunistic by design
		cfg.AllowFallbackToPlaintext = true
		cfg.TLSConfig = "preferred"
	}

	verified := cfg.TLS != nil && !cfg.TLS.InsecureSkipVerify && !cfg.AllowFallbackToPlaintext

	if cfg.AllowCleartextPasswords && !verified {
		return errors.New("allowCleartextPasswords sends the password as written: refused without verified TLS " +
			"(tls=true) or an ssh tunnel")
	}

	if cfg.TLS == nil {
		warnf("%s: tls=false, queries and results cross the network in plain text", host)
	}

	return nil
}

// checkDSNCharsets refuses a charset or collation parameter the validator
// cannot lex in, before anything is dialled. runReadOnly checks the session
// again, since the server has the last word on its character set.
func checkDSNCharsets(cfg *mysqldriver.Config) error {
	names := []string{cfg.Collation}

	// The driver keeps the charset list unexported; its own DSN carries it.
	if _, query, ok := strings.Cut(cfg.FormatDSN(), "?"); ok {
		if params, err := url.ParseQuery(query); err == nil {
			for _, v := range params["charset"] {
				names = append(names, strings.Split(v, ",")...)
			}
		}
	}

	for _, name := range names {
		if err := checkCharset(name); err != nil {
			return fmt.Errorf("dsn: %w", err)
		}
	}

	return nil
}

// isLoopback reports whether host names this machine.
func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// checkTransportable refuses what a forwarded connection cannot honour. An SSH
// channel has no read or write deadlines, so a readTimeout or writeTimeout in
// the DSN would fail every query; --timeout does not depend on them.
func checkTransportable(cfg *mysqldriver.Config) error {
	switch cfg.Net {
	case "tcp", "tcp4", "tcp6":
	default:
		return fmt.Errorf("an ssh tunnel forwards tcp only; the DSN asks for %s(%s)", cfg.Net, cfg.Addr)
	}

	if cfg.ReadTimeout > 0 || cfg.WriteTimeout > 0 {
		return errors.New("readTimeout and writeTimeout are not supported over an ssh tunnel " +
			"(an ssh channel has no deadlines); drop them — --timeout still applies")
	}

	return nil
}

// multiStatements reports the setting the pool was actually opened with, so a
// test can assert the DSN could not re-enable it.
func (d *DB) multiStatements() bool { return d.multiStmt }

// Name returns the configured schema name.
func (d *DB) Name() string { return d.name }

// Driver returns the driver identifier.
func (d *DB) Driver() string { return "mysql" }

// Close releases the pool, then the transport under it.
func (d *DB) Close() error {
	err := d.db.Close()

	if d.via != nil {
		err = errors.Join(err, d.via.Close())
	}

	return err
}

// Query validates that sql is read-only, then runs it.
func (d *DB) Query(ctx context.Context, query string, opts datasource.QueryOpts) (*datasource.Result, error) {
	if err := Validate(query); err != nil {
		return nil, err
	}

	return d.runReadOnly(ctx, query, opts)
}

// Explain runs EXPLAIN over a statement that must itself be read-only, so a
// query plan cannot become a way to smuggle a write past the validator.
func (d *DB) Explain(ctx context.Context, query string, opts datasource.QueryOpts) (*datasource.Result, error) {
	if err := Validate(query); err != nil {
		return nil, err
	}

	return d.runReadOnly(ctx, "EXPLAIN "+query, opts)
}

// Tables lists the tables of the connected database, optionally LIKE-filtered.
func (d *DB) Tables(ctx context.Context, like string, opts datasource.QueryOpts) (*datasource.Result, error) {
	q, args := tablesQuery(like)

	return d.runReadOnly(ctx, q, opts, args...)
}

// Describe returns column metadata for one table.
func (d *DB) Describe(ctx context.Context, table string, opts datasource.QueryOpts) (*datasource.Result, error) {
	q, args := describeQuery(table)

	return d.runReadOnly(ctx, q, opts, args...)
}

// tablesQuery and describeQuery keep the caller's text out of the SQL: it
// travels as a parameter of a server-side prepared statement, so no quoting
// rule — and no sql_mode or character set that changes one — is involved.
func tablesQuery(like string) (string, []any) {
	q := "SELECT table_name, table_type, table_rows, engine" +
		" FROM information_schema.tables WHERE table_schema = DATABASE()"

	if like == "" {
		return q + " ORDER BY table_name", nil
	}

	return q + " AND table_name LIKE ? ORDER BY table_name", []any{like}
}

func describeQuery(table string) (string, []any) {
	return "SELECT column_name, column_type, is_nullable, column_key, column_default, extra" +
		" FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ?" +
		" ORDER BY ordinal_position", []any{table}
}

// runReadOnly is the only path to the server. Every caller goes through it, so
// the validator, the read-only transaction and the timeouts cannot be
// forgotten at a call site. The statement is validated here again in the
// session's own sql_mode, which decides how the server will lex it.
func (d *DB) runReadOnly(ctx context.Context, query string, opts datasource.QueryOpts, args ...any) (*datasource.Result, error) {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	start := time.Now()

	var conn *sql.Conn

	err := datasource.RetryBusy(ctx, atConnectionLimit, func() (err error) {
		conn, err = d.db.Conn(ctx)

		return err
	})
	if err != nil {
		return nil, connectError(err)
	}
	defer conn.Close()

	probeStart := time.Now()

	sess, err := probeSession(ctx, conn)
	if err != nil {
		return nil, err
	}

	// The server lexes the statement in the client character set, whatever
	// the DSN asked for — a server may also ignore the handshake's choice.
	for _, cs := range []string{sess.charsetClient, sess.charsetConnection} {
		if err := checkCharset(cs); err != nil {
			return nil, err
		}
	}

	mode, err := sqlModeForParsing(sess.sqlMode)
	if err != nil {
		return nil, err
	}

	if !d.noValidate {
		if err := validate(query, mode); err != nil {
			return nil, err
		}
	}

	var connID uint64

	if opts.Timeout > 0 {
		if err := d.capStatementTime(ctx, conn, sess, probeStart); err != nil {
			return nil, err
		}

		connID = sess.id
	}

	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin read-only transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, d.queryError(ctx, err, connID, opts.Timeout)
	}
	defer rows.Close()

	cols, data, truncated, err := scanRows(rows, opts.Limit)
	if err != nil {
		return nil, d.queryError(ctx, err, connID, opts.Timeout)
	}

	return &datasource.Result{
		Schema:    d.name,
		Columns:   cols,
		Rows:      data,
		RowCount:  len(data),
		Truncated: truncated,
		ElapsedMS: time.Since(start).Milliseconds(),
	}, nil
}

// session is what svidoq learns about a connection before running anything
// on it: the id KILL QUERY needs, the version that picks the timeout
// variable, and the sql_mode and character set the statement will be lexed in.
type session struct {
	id                uint64
	version           string
	sqlMode           string
	charsetClient     string
	charsetConnection string
}

func probeSession(ctx context.Context, conn *sql.Conn) (session, error) {
	var s session

	err := conn.QueryRowContext(ctx, "SELECT CONNECTION_ID(), VERSION(), @@SESSION.sql_mode,"+
		" @@SESSION.character_set_client, @@SESSION.character_set_connection").
		Scan(&s.id, &s.version, &s.sqlMode, &s.charsetClient, &s.charsetConnection)
	if err != nil {
		return session{}, connectError(err)
	}

	return s, nil
}

// capStatementTime sets the server-side statement cap for this connection. It
// runs before BeginTx: SET is issued by svidoq itself, never by the user, so
// the validator's SET ban does not apply.
func (d *DB) capStatementTime(ctx context.Context, conn *sql.Conn, sess session, probeStart time.Time) error {
	// The server starts counting when the statement starts, the client when
	// the connection was requested. Over a slow link the connect and the two
	// round trips still to come (SET, BEGIN) eat a real share of the budget.
	left := time.Duration(0)
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline) - 2*time.Since(probeStart)
	}

	if d.noServerCap || left <= 0 {
		return nil
	}

	stmt := timeoutStatement(sess.version, serverCap(left))

	if _, err := conn.ExecContext(ctx, stmt); err != nil {
		if !isUnknownVariable(err) {
			return fmt.Errorf("set statement timeout: %w", err)
		}

		// An old server without either variable. The query still runs, and
		// KILL QUERY after the client deadline stops it — but say so.
		d.capWarned.Do(func() {
			warnf("server %s has no statement timeout (%v); --timeout is enforced by KILL QUERY only", sess.version, err)
		})
	}

	return nil
}

// queryError maps a failed query. When the client deadline (or a cancel) got
// there first, the server may still be executing: stop it with KILL QUERY.
func (d *DB) queryError(ctx context.Context, err error, connID uint64, timeout time.Duration) error {
	if isServerTimeout(err) {
		return timeoutError(timeout, "stopped by the server")
	}

	if ctx.Err() == nil || connID == 0 {
		return mapExecError(err)
	}

	cause := "KILL QUERY sent"
	if kerr := d.killQuery(connID); kerr != nil {
		cause = fmt.Sprintf("KILL QUERY %d failed (%v); check PROCESSLIST", connID, kerr)
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return timeoutError(timeout, "client deadline, "+cause)
	}

	return fmt.Errorf("%w (%s)", ctx.Err(), cause)
}

// atConnectionLimit reports a refusal that passes by itself: the login's own
// limit (1203, 1226) or the server's (1040) is taken up at this moment.
func atConnectionLimit(err error) bool {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) {
		return false
	}

	// 1226 also covers hourly quotas, which no short wait outlasts.
	return me.Number == 1040 || me.Number == 1203 ||
		me.Number == 1226 && strings.Contains(me.Message, "max_user_connections")
}

// connectError tells a server that has no such database (1049) from one that
// could not be reached or refused the login.
func connectError(err error) error {
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) && me.Number == 1049 {
		return fmt.Errorf("%w: %v", datasource.ErrNoDatabase, err)
	}

	return fmt.Errorf("%w: %v", ErrConnectionFailed, err)
}

// mapExecError translates MySQL 1792 into ErrWriteBlocked so the CLI can say
// which layer refused the statement.
func mapExecError(err error) error {
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) && me.Number == 1792 {
		return fmt.Errorf("%w: %v", ErrWriteBlocked, err)
	}

	return err
}
