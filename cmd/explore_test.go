package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iamnikolie/svidoq/internal/config"
	"github.com/iamnikolie/svidoq/internal/datasource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDB stands in for a server: a catalog, and an answer per statement.
type fakeDB struct {
	datasource.Datasource
	cat     *datasource.Catalog
	answers map[string]*datasource.Result
	err     error
}

func (f *fakeDB) Close() error { return nil }

func (f *fakeDB) Identity(context.Context, datasource.QueryOpts) (string, error) {
	return "reader @ db", f.err
}

func (f *fakeDB) Catalog(context.Context, datasource.QueryOpts) (*datasource.Catalog, error) {
	return f.cat, f.err
}

func (f *fakeDB) Query(_ context.Context, sql string, opts datasource.QueryOpts) (*datasource.Result, error) {
	if f.err != nil {
		return nil, f.err
	}

	res, ok := f.answers[sql]
	if !ok {
		return nil, fmt.Errorf("unexpected statement: %s", sql)
	}

	if len(res.Rows) > opts.Limit {
		return &datasource.Result{Columns: res.Columns, Rows: res.Rows[:opts.Limit], Truncated: true}, nil
	}

	return res, nil
}

const testConfig = `default_env: new
environments:
  new: {driver: postgres, host: db.internal, user: r, password: x, limit: 7}
  old: {host: old.internal, user: r, password: x}
schemas:
  billing: {}
  crm: {}
`

// run executes the CLI against fake servers keyed "env/schema".
func run(t *testing.T, dbs map[string]*fakeDB, checks string, args ...string) (out, errOut string, err error) {
	t.Helper()

	home := t.TempDir()
	dir := filepath.Join(home, "acme")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(testConfig), 0o600))

	if checks != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "checks.yaml"), []byte(checks), 0o600))
	}

	t.Setenv("SVIDOQ_HOME", home)

	var o, e bytes.Buffer

	oldOut, oldErr, oldOpen := stdout, stderr, openSchema

	stdout, stderr = &o, &e
	openSchema = func(c *config.Config, env, schema string) (datasource.Datasource, *config.Target, error) {
		target, err := c.Resolve(env, schema)
		if err != nil {
			return nil, nil, err
		}

		db, ok := dbs[target.Env+"/"+schema]
		if !ok {
			return nil, nil, errors.New("no fake for " + target.Env + "/" + schema)
		}

		return db, target, nil
	}

	rootCmd.SetOut(&e)
	rootCmd.SetErr(&e)

	defer func() {
		stdout, stderr, openSchema = oldOut, oldErr, oldOpen
		profileFlag, envFlag, jsonOutput, formatFlag, limitFlag, quiet = "", "", false, "table", 0, false
		schemaFilter, checksList, diffCounts = "", false, false
	}()

	rootCmd.SetArgs(append([]string{"--config", "acme"}, args...))
	err = rootCmd.ExecuteContext(context.Background())

	return o.String(), e.String(), err
}

func col(name, typ string, nullable ...bool) datasource.CatalogColumn {
	return datasource.CatalogColumn{Name: name, Type: typ, Nullable: len(nullable) > 0}
}

func newBilling() *datasource.Catalog {
	return &datasource.Catalog{Tables: []*datasource.CatalogTable{
		{Name: "clients", Kind: "table", SQLName: `"clients"`, PrimaryKey: []string{"id"},
			Columns: []datasource.CatalogColumn{col("id", "bigint"), col("Email", "text", true)}},
		{Name: "invoices", Kind: "table", SQLName: `"invoices"`, PrimaryKey: []string{"id"},
			Columns: []datasource.CatalogColumn{col("id", "bigint"), col("client_id", "bigint"), col("paid", "boolean"), col("line", "integer")},
			ForeignKeys: []datasource.ForeignKey{
				{Columns: []string{"client_id"}, RefTable: "clients", RefColumns: []string{"id"}},
				{Columns: []string{"id", "line"}, RefTable: "lines", RefColumns: []string{"invoice", "no"}},
			}},
		{Name: "totals", Kind: "view", SQLName: `"totals"`, Columns: []datasource.CatalogColumn{col("n", "bigint", true)}},
	}}
}

func oldBilling() *datasource.Catalog {
	return &datasource.Catalog{Tables: []*datasource.CatalogTable{
		{Name: "clients", Kind: "table", SQLName: "`clients`",
			Columns: []datasource.CatalogColumn{col("id", "bigint unsigned"), col("Email", "varchar(64)"), col("fax", "varchar(20)", true)}},
		{Name: "invoices", Kind: "table", SQLName: "`invoices`",
			Columns: []datasource.CatalogColumn{col("id", "bigint"), col("client_id", "varchar(9)"), col("paid", "tinyint(1)"), col("line", "int")}},
		{Name: "legacy", Kind: "table", SQLName: "`legacy`", Columns: []datasource.CatalogColumn{col("id", "int")}},
	}}
}

func TestSchemaPrintsOneLinePerTable(t *testing.T) {
	dbs := map[string]*fakeDB{"new/billing": {cat: newBilling()}}

	out, errOut, err := run(t, dbs, "", "schema", "billing")
	require.NoError(t, err)
	assert.Equal(t, `clients: id* bigint, Email text?
invoices: id* bigint, client_id bigint -> clients.id, paid boolean, line integer, (id, line) -> lines(invoice, no)
totals (view): n bigint?
`, out)
	assert.Contains(t, errOut, "→ acme/new/billing")

	out, _, err = run(t, dbs, "", "schema", "billing", "--filter", "INVO")
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(out, "\n"))

	out, _, err = run(t, dbs, "", "schema", "billing", "--json")
	require.NoError(t, err)
	assert.Contains(t, out, `"ref_table": "clients"`)

	out, _, err = run(t, dbs, "", "schema", "billing", "--format", "csv")
	require.NoError(t, err)
	assert.Contains(t, out, "invoices,table,client_id,bigint,false,false,clients.id\n")
}

func TestNameMatcher(t *testing.T) {
	for _, c := range []struct {
		pattern, name string
		want          bool
	}{
		{"telegram", "user_Telegram_id", true},
		{"user_id", "userXid", false}, // an underscore is itself
		{"%_id", "client_id", true},
		{"%_id", "client_ids", false},
		{"inv%", "old_invoice", false},
		{"a.b%", "aXb", false},
	} {
		assert.Equal(t, c.want, nameMatcher(c.pattern)(c.name), "%s ~ %s", c.pattern, c.name)
	}
}

func TestFindSearchesEverySchema(t *testing.T) {
	crm := &datasource.Catalog{Tables: []*datasource.CatalogTable{
		{Name: "emails", Kind: "table", Columns: []datasource.CatalogColumn{col("id", "bigint")}},
	}}

	out, _, err := run(t, map[string]*fakeDB{"new/billing": {cat: newBilling()}, "new/crm": {cat: crm}}, "",
		"find", "email", "--format", "csv")
	require.NoError(t, err)
	assert.Equal(t, "schema,table,column,type\nbilling,clients,Email,text\ncrm,emails,,(table)\n", out)
}

// No match in a schema that was not searched must not read as "not there".
func TestFindFailsWhenASchemaWasNotSearched(t *testing.T) {
	dbs := map[string]*fakeDB{"new/billing": {cat: newBilling()}, "new/crm": {err: errors.New("connection refused")}}

	out, errOut, err := run(t, dbs, "", "find", "email")
	require.ErrorContains(t, err, "incomplete")
	assert.Contains(t, out, "Email", "what was found is still shown")
	assert.Contains(t, errOut, "not searched: crm — connection refused")

	// A database that does not exist holds nothing to miss.
	dbs["new/crm"].err = fmt.Errorf("%w: crm", datasource.ErrNoDatabase)
	_, errOut, err = run(t, dbs, "", "find", "email")
	require.NoError(t, err)
	assert.Contains(t, errOut, "not searched: crm")

	_, _, err = run(t, dbs, "", "find", "%")
	require.Error(t, err)
}

func TestCheckTellsMissingFromUnreachable(t *testing.T) {
	dbs := map[string]*fakeDB{
		"new/billing": {err: fmt.Errorf("%w: billing", datasource.ErrNoDatabase)},
		"new/crm":     {err: errors.New("connection refused")},
	}

	out, _, err := run(t, dbs, "", "check", "--format", "csv")
	require.ErrorContains(t, err, "1 unreachable, 1 missing")
	assert.Contains(t, out, "billing,missing,")
	assert.Contains(t, out, "crm,unreachable,connection refused")

	_, _, err = run(t, map[string]*fakeDB{"new/billing": {}, "new/crm": {}}, "", "check")
	require.NoError(t, err)
}

func TestDiffAcrossEngines(t *testing.T) {
	dbs := map[string]*fakeDB{"new/billing": {cat: newBilling()}, "old/billing": {cat: oldBilling()}}

	out, errOut, err := run(t, dbs, "", "diff", "old/billing", "billing", "--format", "csv")
	require.NoError(t, err)
	assert.Equal(t, `table,column,difference,left,right
clients,Email,nullable,not null,null
clients,fax,only left,varchar(20),
invoices,client_id,type,varchar(9),bigint
legacy,,only left,table,
totals,,only right,,view
`, out)
	assert.Contains(t, errOut, "add --counts")
}

func TestDiffCounts(t *testing.T) {
	n := func(v any) *datasource.Result {
		return &datasource.Result{Columns: []string{"n"}, Rows: []map[string]any{{"n": v}}}
	}

	dbs := map[string]*fakeDB{
		"new/billing": {cat: newBilling(), answers: map[string]*datasource.Result{
			`SELECT count(*) AS n FROM "clients"`: n(int64(3)), `SELECT count(*) AS n FROM "invoices"`: n(int64(5))}},
		"old/billing": {cat: oldBilling(), answers: map[string]*datasource.Result{
			"SELECT count(*) AS n FROM `clients`": n("3"), "SELECT count(*) AS n FROM `invoices`": n("4")}},
	}

	out, _, err := run(t, dbs, "", "diff", "old/billing", "billing", "--counts", "--format", "csv")
	require.NoError(t, err)
	assert.Contains(t, out, "invoices,,rows,4,5\n")
	assert.NotContains(t, out, "clients,,rows")

	// A count that failed is not a match.
	delete(dbs["new/billing"].answers, `SELECT count(*) AS n FROM "clients"`)

	out, _, err = run(t, dbs, "", "diff", "old/billing", "billing", "--counts", "--format", "csv")
	require.ErrorContains(t, err, "1 table(s) could not be counted")
	assert.Contains(t, out, "clients,,rows unknown,3,")
}

func TestSameType(t *testing.T) {
	for _, c := range []struct {
		a, b  string
		cross bool
		want  bool
	}{
		{"varchar(64)", "text", true, true},
		{"varchar(64)", "varchar(65)", false, false},
		{"tinyint(1)", "boolean", true, true},
		{"tinyint", "boolean", true, true},
		{"smallint", "boolean", true, false},
		{"datetime(6)", "timestamptz", true, true},
		{"binary(16)", "uuid", true, true},
		{"char(36)", "uuid", true, true},
		{"json", "text", true, false},
		{"text", "text[]", true, false},
		{"int unsigned", "bigint", true, true},
	} {
		assert.Equal(t, c.want, sameType(c.a, c.b, c.cross), "%s ~ %s", c.a, c.b)
	}
}

const testChecks = `checks:
  - {name: clean, schema: billing, sql: SELECT 1}
  - {name: orphans, description: every invoice has a client, schema: billing, sql: SELECT 2}
  - {name: broken, schema: crm, sql: SELECT 3}
`

func TestChecks(t *testing.T) {
	bad := &datasource.Result{Columns: []string{"id"}}
	for i := range 9 {
		bad.Rows = append(bad.Rows, map[string]any{"id": i})
	}

	dbs := map[string]*fakeDB{
		"new/billing": {answers: map[string]*datasource.Result{"SELECT 1": {Columns: []string{"id"}}, "SELECT 2": bad}},
		"new/crm":     {err: errors.New("connection refused")},
	}

	out, errOut, err := run(t, dbs, testChecks, "checks", "clean")
	require.NoError(t, err)
	assert.Empty(t, out, "a clean run says nothing on stdout")
	assert.Contains(t, errOut, "1 check(s), all clean")

	out, _, err = run(t, dbs, testChecks, "checks")
	require.ErrorContains(t, err, "1 of 3 checks violated, 1 did not run")
	assert.NotContains(t, out, "clean")
	assert.Contains(t, out, "VIOLATED  orphans (billing): 7+ row(s)\nevery invoice has a client\n")
	assert.Contains(t, out, "first 5 shown")
	assert.Contains(t, out, "DID NOT RUN  broken (crm): connection refused")

	out, _, err = run(t, dbs, testChecks, "checks", "--json")
	require.Error(t, err)
	assert.Contains(t, out, `"status": "ok"`)

	out, _, err = run(t, dbs, testChecks, "checks", "--list")
	require.NoError(t, err)
	assert.Contains(t, out, "every invoice has a client")

	_, _, err = run(t, dbs, testChecks, "checks", "nope")
	require.ErrorContains(t, err, "configured: clean, orphans, broken")
}

func TestChecksFileMistakes(t *testing.T) {
	for file, want := range map[string]string{
		"": "no checks configured",
		"checks:\n  - {name: a, schema: billing, sqll: SELECT 1}\n":                                               "sqll",
		"checks:\n  - {name: a, schema: billing}\n":                                                               "no sql",
		"checks:\n  - {name: a, schema: billing, sql: SELECT 1}\n  - {name: a, schema: billing, sql: SELECT 1}\n": "listed twice",
	} {
		_, _, err := run(t, nil, file, "checks")
		require.ErrorContains(t, err, want)
	}
}
