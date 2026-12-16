package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/iamnikolie/svidoq/internal/datasource"
)

// The catalog queries below take the caller's text only as a parameter, never
// spliced into SQL, and pass through the validator and the read-only
// transaction like any statement.

// tablesSQL lists tables, partitioned tables, views, materialized views and
// foreign tables of the search_path schemas. A name outside public is printed
// qualified. reltuples is the planner's estimate (-1: never analysed).
const tablesSQL = `SELECT CASE WHEN n.nspname = 'public' THEN c.relname::text
            ELSE n.nspname || '.' || c.relname END AS table_name,
       CASE c.relkind WHEN 'r' THEN 'table' WHEN 'p' THEN 'partitioned table' WHEN 'v' THEN 'view'
            WHEN 'm' THEN 'materialized view' WHEN 'f' THEN 'foreign table' END AS table_type,
       CASE WHEN c.relkind IN ('r', 'p', 'm') AND c.reltuples >= 0 THEN c.reltuples::bigint END AS estimated_rows
  FROM pg_catalog.pg_class c
  JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
 WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f')
   AND n.nspname = ANY (pg_catalog.current_schemas(false))
   AND NOT c.relispartition
   AND ($1 = '' OR c.relname LIKE $1)
 ORDER BY n.nspname <> 'public', 1`

// Tables lists the relations of the search_path schemas, optionally
// LIKE-filtered on the bare name.
func (d *DB) Tables(ctx context.Context, like string, opts datasource.QueryOpts) (*datasource.Result, error) {
	res, err := d.run(ctx, opts, stmt{sql: tablesSQL, args: []string{like}})
	if err != nil {
		return nil, err
	}

	return res[0], nil
}

// The table is named the way SQL names it — documents, audit.events,
// "MixedCase" — and resolved by to_regclass through search_path.
const (
	resolveSQL = `SELECT pg_catalog.to_regclass($1)::oid AS oid`

	columnsSQL = `SELECT a.attname AS column_name,
       pg_catalog.format_type(a.atttypid, a.atttypmod) AS type,
       CASE WHEN a.attnotnull THEN 'NO' ELSE 'YES' END AS nullable,
       CASE WHEN a.attgenerated = '' THEN pg_catalog.pg_get_expr(d.adbin, d.adrelid) END AS "default",
       CASE WHEN a.attidentity = 'a' THEN 'identity always'
            WHEN a.attidentity = 'd' THEN 'identity by default'
            WHEN a.attgenerated = 's' THEN 'generated stored: ' || pg_catalog.pg_get_expr(d.adbin, d.adrelid)
            WHEN a.attgenerated = 'v' THEN 'generated virtual: ' || pg_catalog.pg_get_expr(d.adbin, d.adrelid)
            ELSE '' END AS extra
  FROM pg_catalog.pg_attribute a
  LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
 WHERE a.attrelid = $1::oid AND a.attnum > 0 AND NOT a.attisdropped
 ORDER BY a.attnum`

	constraintsSQL = `SELECT c.conname AS name,
       CASE c.contype WHEN 'p' THEN 'primary key' WHEN 'u' THEN 'unique' WHEN 'f' THEN 'foreign key'
            WHEN 'c' THEN 'check' WHEN 'x' THEN 'exclusion' ELSE c.contype::text END AS kind,
       pg_catalog.pg_get_constraintdef(c.oid, true) AS definition
  FROM pg_catalog.pg_constraint c
 WHERE c.conrelid = $1::oid AND c.contype <> 'n'
 ORDER BY pg_catalog.strpos('pufcx', c.contype::text), c.conname`

	indexesSQL = `SELECT i.relname AS name, pg_catalog.pg_get_indexdef(x.indexrelid) AS definition
  FROM pg_catalog.pg_index x
  JOIN pg_catalog.pg_class i ON i.oid = x.indexrelid
 WHERE x.indrelid = $1::oid
 ORDER BY x.indisprimary DESC, i.relname`
)

// Describe returns a table's columns, then its constraints (primary key,
// unique, foreign keys, checks) and its indexes with their definitions: a GIN
// or expression index is not visible any other way.
func (d *DB) Describe(ctx context.Context, table string, opts datasource.QueryOpts) (*datasource.Result, error) {
	res, err := d.run(ctx, opts, stmt{sql: resolveSQL, args: []string{table}})
	if err != nil {
		return nil, err
	}

	oid := ""
	if len(res[0].Rows) == 1 && res[0].Rows[0]["oid"] != nil {
		oid = fmt.Sprint(res[0].Rows[0]["oid"])
	}

	if oid == "" {
		return nil, fmt.Errorf("relation %q does not exist in search_path %s — quote a mixed-case name (\"Name\") "+
			"or qualify it with its schema (audit.events)", table, d.searchPath)
	}

	args := []string{oid}

	all, err := d.run(ctx, opts,
		stmt{sql: columnsSQL, args: args},
		stmt{sql: constraintsSQL, args: args},
		stmt{sql: indexesSQL, args: args})
	if err != nil {
		return nil, err
	}

	out := all[0]

	for _, row := range out.Rows {
		if t, ok := row["type"].(string); ok {
			row["type"] = shortTypeName(t)
		}
	}

	for i, title := range []string{"constraints", "indexes"} {
		if i+1 < len(all) {
			out.Sections = append(out.Sections, datasource.Section{
				Title: title, Columns: all[i+1].Columns, Rows: all[i+1].Rows,
			})
		}
	}

	return out, nil
}

// Databases lists the databases a login may connect to, without templates
// and without the maintenance database postgres (a profile lists it as a
// schema when it wants it).
func (d *DB) Databases(ctx context.Context, opts datasource.QueryOpts) ([]string, error) {
	res, err := d.run(ctx, opts, stmt{sql: `SELECT datname FROM pg_catalog.pg_database
 WHERE datallowconn AND NOT datistemplate AND datname <> 'postgres' ORDER BY datname`})
	if err != nil {
		return nil, err
	}

	if res[0].Truncated {
		return nil, fmt.Errorf("the server lists more than %d databases", opts.Limit)
	}

	out := make([]string, 0, len(res[0].Rows))
	for _, row := range res[0].Rows {
		out = append(out, fmt.Sprint(row["datname"]))
	}

	return out, nil
}

// Identity reports the login, the database and the server version, and
// whether the login is read-only (layer 0).
func (d *DB) Identity(ctx context.Context, opts datasource.QueryOpts) (string, error) {
	var s session

	_, err := d.withSession(ctx, opts, func(got session) { s = got })
	if err != nil {
		return "", err
	}

	login := "read-only login"
	if len(s.risky) > 0 {
		login = "NOT a read-only login: " + strings.Join(s.risky, ", ")
	}

	version, _, _ := strings.Cut(s.version, " ") // "18.1 (Debian 18.1-1.pgdg13+2)"

	return fmt.Sprintf("%s @ %s (PostgreSQL %s), %s", s.user, s.database, version, login), nil
}

// withSession opens a read-only transaction only to read the session probe.
func (d *DB) withSession(ctx context.Context, opts datasource.QueryOpts, fn func(session)) (bool, error) {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	conn, err := d.connect(ctx)
	if err != nil {
		return false, err
	}

	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), cancelGrace)
		defer cancel()

		_ = conn.Close(cctx)
	}()

	s, err := d.begin(ctx, conn, opts)
	if err != nil {
		return false, d.queryError(ctx, err, opts.Timeout)
	}

	fn(s)

	return true, nil
}

// shortTypeNames are the SQL-standard spellings format_type prints, and the
// names the same types go by in PostgreSQL's own use and in a CREATE TABLE.
var shortTypeNames = []struct{ long, short string }{
	{"timestamp with time zone", "timestamptz"},
	{"timestamp without time zone", "timestamp"},
	{"time with time zone", "timetz"},
	{"time without time zone", "time"},
	{"character varying", "varchar"},
	{"double precision", "float8"},
	{"bit varying", "varbit"},
}

// shortTypeName turns "timestamp(3) with time zone[]" into "timestamptz(3)[]"
// and "character varying(64)" into "varchar(64)".
func shortTypeName(t string) string {
	for _, n := range shortTypeNames {
		head, rest, ok := strings.Cut(n.long, " ")
		if !ok || !strings.HasPrefix(t, head) {
			continue
		}

		// An optional precision sits after the first word: timestamp(3) with time zone.
		after := t[len(head):]
		prec := ""

		if strings.HasPrefix(after, "(") {
			end := strings.IndexByte(after, ')')
			if end < 0 {
				continue
			}

			prec, after = after[:end+1], after[end+1:]
		}

		if strings.HasPrefix(after, " "+rest) {
			return n.short + prec + after[len(rest)+1:]
		}
	}

	return t
}
