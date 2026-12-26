package cmd

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/iamnikolie/svidoq/internal/config"
	"github.com/iamnikolie/svidoq/internal/datasource"
	"github.com/spf13/cobra"
)

var diffCounts bool

var diffCmd = &cobra.Command{
	Use:   "diff <[env/]schema> <[env/]schema>",
	Short: "Compare the structure, and optionally the row counts, of two databases",
	Long: `Compare two databases of one profile: which tables and columns only one of them
has, and which columns differ in type or nullability. Each side is a schema, or
env/schema to take it from another environment.

Between MySQL and PostgreSQL, types are compared by what they hold — varchar and
text, datetime and timestamptz, tinyint and boolean count as the same — since
their spelling always differs. On one engine the spelling has to match.

--counts also runs count(*) on every table both sides have. That is a full scan
of each, so it is off by default; a count that times out is reported as unknown.

Differences are the answer, not an error: the exit code is 0 either way.`,
	Args: cobra.ExactArgs(2),
	Example: `  svidoq --config acme diff staging/billing prod/billing
  svidoq --config acme diff old-mysql/billing billing --counts`,
	RunE: func(cmd *cobra.Command, args []string) error {
		sides := []*diffSide{parseSide(args[0]), parseSide(args[1])}

		start := time.Now()

		parallel(2, func(i int) { sides[i].load(cmd.Context()) })

		for i, s := range sides {
			if s.err != nil {
				return fmt.Errorf("%s: %w", args[i], s.err)
			}

			announce(s.target)
		}

		left, right := sides[0], sides[1]
		rows := diffCatalogs(left.cat, right.cat, left.engine != right.engine)
		unknown := 0

		if diffCounts {
			common := commonTables(left.cat, right.cat)

			parallel(2, func(i int) { sides[i].count(cmd.Context(), common) })

			var counted []map[string]any

			counted, unknown = diffRowCounts(common, left.counts, right.counts)
			rows = append(rows, counted...)
		}

		if err := emit(capRows(&datasource.Result{
			Columns: []string{"table", "column", "difference", "left", "right"},
			Rows:    rows, ElapsedMS: time.Since(start).Milliseconds(),
		})); err != nil {
			return err
		}

		if !quiet {
			if len(rows) == 0 {
				fmt.Fprintf(stderr, "no differences in %d table(s)\n", len(left.cat.Tables))
			}

			if !diffCounts {
				fmt.Fprintln(stderr, "row counts not compared; add --counts")
			}
		}

		if unknown > 0 {
			return fmt.Errorf("%d table(s) could not be counted", unknown)
		}

		return nil
	},
}

// diffSide is one of the two databases compared.
type diffSide struct {
	env, schema string

	engine string
	target *config.Target
	cat    *datasource.Catalog
	counts map[string]string
	err    error
}

func parseSide(arg string) *diffSide {
	if env, schema, ok := strings.Cut(arg, "/"); ok {
		return &diffSide{env: env, schema: schema}
	}

	return &diffSide{env: envFlag, schema: arg}
}

func (s *diffSide) load(ctx context.Context) {
	s.cat, s.target, s.err = readCatalog(ctx, s.env, s.schema)
	if s.err != nil {
		return
	}

	s.engine = "mysql"
	if s.target.Driver == config.DriverPostgres {
		s.engine = config.DriverPostgres
	}
}

// countFailed stands for a count that could not be taken.
const countFailed = "unknown"

// count runs count(*) on the named tables, one after another: two servers are
// read at once, but neither gets more than one scan at a time.
func (s *diffSide) count(ctx context.Context, tables []string) {
	s.counts = map[string]string{}

	ds, target, err := openSchema(cfg, s.env, s.schema)
	if err == nil {
		defer ds.Close()
	}

	for _, t := range s.cat.Tables {
		if !slices.Contains(tables, t.Name) {
			continue
		}

		s.counts[t.Name] = countFailed

		if err != nil {
			continue
		}

		res, qerr := ds.Query(ctx, "SELECT count(*) AS n FROM "+t.SQLName,
			datasource.QueryOpts{Limit: 1, Timeout: queryTimeout(target)})
		if qerr != nil {
			s.counts[t.Name] = countFailed + ": " + firstLine(qerr.Error())

			continue
		}

		if len(res.Rows) == 1 {
			s.counts[t.Name] = fmt.Sprint(res.Rows[0]["n"])
		}
	}
}

// commonTables names the tables both sides have and store rows in.
func commonTables(left, right *datasource.Catalog) []string {
	var out []string

	r := tablesByName(right)

	for _, t := range left.Tables {
		if o := r[t.Name]; o != nil && t.HoldsRows() && o.HoldsRows() {
			out = append(out, t.Name)
		}
	}

	return out
}

func diffRowCounts(tables []string, left, right map[string]string) (rows []map[string]any, unknown int) {
	for _, t := range tables {
		l, r := left[t], right[t]

		if strings.HasPrefix(l, countFailed) || strings.HasPrefix(r, countFailed) {
			unknown++

			rows = append(rows, diffRow(t, "", "rows unknown", l, r))

			continue
		}

		if l != r {
			rows = append(rows, diffRow(t, "", "rows", l, r))
		}
	}

	return rows, unknown
}

func tablesByName(c *datasource.Catalog) map[string]*datasource.CatalogTable {
	out := make(map[string]*datasource.CatalogTable, len(c.Tables))
	for _, t := range c.Tables {
		out[t.Name] = t
	}

	return out
}

func diffRow(table, column, what, left, right string) map[string]any {
	return map[string]any{"table": table, "column": column, "difference": what, "left": left, "right": right}
}

// diffCatalogs lists the structural differences, in the left side's order and
// then what only the right side has.
func diffCatalogs(left, right *datasource.Catalog, crossEngine bool) []map[string]any {
	rows := []map[string]any{}
	l, r := tablesByName(left), tablesByName(right)

	for _, t := range left.Tables {
		if o := r[t.Name]; o != nil {
			rows = append(rows, diffTable(t, o, crossEngine)...)
		} else {
			rows = append(rows, diffRow(t.Name, "", "only left", t.Kind, ""))
		}
	}

	for _, t := range right.Tables {
		if l[t.Name] == nil {
			rows = append(rows, diffRow(t.Name, "", "only right", "", t.Kind))
		}
	}

	return rows
}

func diffTable(a, b *datasource.CatalogTable, crossEngine bool) []map[string]any {
	var rows []map[string]any

	if a.Kind != b.Kind {
		rows = append(rows, diffRow(a.Name, "", "kind", a.Kind, b.Kind))
	}

	find := func(t *datasource.CatalogTable, name string) *datasource.CatalogColumn {
		i := slices.IndexFunc(t.Columns, func(c datasource.CatalogColumn) bool { return c.Name == name })
		if i < 0 {
			return nil
		}

		return &t.Columns[i]
	}

	for _, c := range a.Columns {
		o := find(b, c.Name)

		switch {
		case o == nil:
			rows = append(rows, diffRow(a.Name, c.Name, "only left", c.Type, ""))
		case !sameType(c.Type, o.Type, crossEngine):
			rows = append(rows, diffRow(a.Name, c.Name, "type", c.Type, o.Type))
		}

		if o != nil && c.Nullable != o.Nullable {
			rows = append(rows, diffRow(a.Name, c.Name, "nullable", nullability(c.Nullable), nullability(o.Nullable)))
		}
	}

	for _, c := range b.Columns {
		if find(a, c.Name) == nil {
			rows = append(rows, diffRow(a.Name, c.Name, "only right", "", c.Type))
		}
	}

	return rows
}

func nullability(nullable bool) string {
	if nullable {
		return "null"
	}

	return "not null"
}

// typeFamilies groups the two engines' types by what they hold. A type in
// two families (a uuid is kept as text or as 16 bytes) matches either.
var typeFamilies = map[string][]string{
	"smallint": {"int"}, "mediumint": {"int"}, "int": {"int"}, "integer": {"int"},
	"bigint": {"int"}, "year": {"int"},
	"boolean": {"bool"},
	"decimal": {"decimal"}, "numeric": {"decimal"},
	"float": {"float"}, "double": {"float"}, "real": {"float"}, "float8": {"float"},
	"char": {"text"}, "character": {"text"}, "varchar": {"text"}, "tinytext": {"text"}, "text": {"text"},
	"mediumtext": {"text"}, "longtext": {"text"}, "enum": {"text"}, "set": {"text"}, "citext": {"text"},
	"uuid": {"text", "bytes"},
	"json": {"json"}, "jsonb": {"json"},
	"binary": {"bytes"}, "varbinary": {"bytes"}, "tinyblob": {"bytes"}, "blob": {"bytes"},
	"mediumblob": {"bytes"}, "longblob": {"bytes"}, "bytea": {"bytes"},
	"datetime": {"timestamp"}, "timestamp": {"timestamp"}, "timestamptz": {"timestamp"},
	"date": {"date"}, "time": {"time"}, "timetz": {"time"},
}

var baseType = regexp.MustCompile(`^[a-z0-9_]+`)

func sameType(a, b string, crossEngine bool) bool {
	if a == b {
		return true
	}

	if !crossEngine {
		return false
	}

	fa, fb := families(a), families(b)

	return slices.ContainsFunc(fa, func(f string) bool { return slices.Contains(fb, f) })
}

func families(t string) []string {
	t = strings.ToLower(t)

	// MySQL has no boolean; tinyint, with or without (1), is how it keeps one.
	if strings.HasPrefix(t, "tinyint") {
		return []string{"bool", "int"}
	}

	// An array is not its element type.
	if strings.HasSuffix(t, "[]") {
		return []string{t}
	}

	base := baseType.FindString(t)
	if f, ok := typeFamilies[base]; ok {
		return f
	}

	return []string{base}
}

func init() {
	diffCmd.Flags().BoolVar(&diffCounts, "counts", false, "also compare count(*) of every table both sides have (full scans)")
	rootCmd.AddCommand(diffCmd)
}
