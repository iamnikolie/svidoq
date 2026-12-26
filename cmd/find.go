package cmd

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/iamnikolie/svidoq/internal/datasource"
	"github.com/spf13/cobra"
)

var findCmd = &cobra.Command{
	Use:   "find <name>",
	Short: "Find tables and columns by name across every schema",
	Long: `Find tables and columns by name across every schema of the environment.

The name matches anywhere, in any case: "telegram" finds telegram_users and
user.telegram_id. With a % in it, it has to match the whole name instead, % standing
for anything: "%_id". An underscore is an ordinary character.

Only names are searched, never the data. A schema that could not be searched is
named on stderr, and the command then fails: no match there means nothing.`,
	Args: cobra.ExactArgs(1),
	Example: `  svidoq --config acme find telegram_id
  svidoq --config acme --env staging find "invoice%"`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if strings.Trim(args[0], "% ") == "" {
			return errors.New("find needs a name to look for")
		}

		names, discoverErr, err := schemaNames(cmd)
		if err != nil {
			return err
		}

		start := time.Now()
		match := nameMatcher(args[0])
		found := make([][]map[string]any, len(names))
		errs := make([]error, len(names))

		parallel(len(names), func(i int) {
			cat, _, err := readCatalog(cmd.Context(), envFlag, names[i])
			if err != nil {
				errs[i] = err

				return
			}

			found[i] = findIn(names[i], cat, match)
		})

		res := &datasource.Result{
			Env:     cfg.ResolveEnv(envFlag),
			Columns: []string{"schema", "table", "column", "type"},
			Rows:    []map[string]any{},
		}

		for _, rows := range found {
			res.Rows = append(res.Rows, rows...)
		}

		res.ElapsedMS = time.Since(start).Milliseconds()

		if err := emit(capRows(res)); err != nil {
			return err
		}

		return reportUnsearched(names, errs, discoverErr)
	},
}

// findIn lists a schema's matches: a table by its name, a column by its own.
func findIn(schema string, cat *datasource.Catalog, match func(string) bool) []map[string]any {
	var rows []map[string]any

	for _, t := range cat.Tables {
		if match(t.Name) {
			rows = append(rows, map[string]any{"schema": schema, "table": t.Name, "column": "", "type": "(" + t.Kind + ")"})
		}

		for _, c := range t.Columns {
			if match(c.Name) {
				rows = append(rows, map[string]any{"schema": schema, "table": t.Name, "column": c.Name, "type": c.Type})
			}
		}
	}

	return rows
}

// reportUnsearched names the schemas a search did not cover. One whose
// database is gone holds nothing to find, so it is noted but not a failure.
func reportUnsearched(names []string, errs []error, discoverErr error) error {
	failed := 0

	if discoverErr != nil {
		failed++

		fmt.Fprintf(stderr, "not searched: databases missing from the profile — %s\n", firstLine(discoverErr.Error()))
	}

	for i, err := range errs {
		if err == nil {
			continue
		}

		if !errors.Is(err, datasource.ErrNoDatabase) {
			failed++
		}

		fmt.Fprintf(stderr, "not searched: %s — %s\n", names[i], firstLine(err.Error()))
	}

	if failed > 0 {
		return errors.New("the search is incomplete")
	}

	return nil
}

// nameMatcher matches case-insensitively: a plain word anywhere in the name,
// a pattern with % against the whole of it. An underscore stays literal —
// names are full of them, and LIKE's any-character reading only surprises.
func nameMatcher(pattern string) func(string) bool {
	if !strings.Contains(pattern, "%") {
		want := strings.ToLower(pattern)

		return func(name string) bool { return strings.Contains(strings.ToLower(name), want) }
	}

	parts := strings.Split(pattern, "%")
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}

	re := regexp.MustCompile("(?is)^" + strings.Join(parts, ".*") + "$")

	return re.MatchString
}

func init() {
	rootCmd.AddCommand(findCmd)
}
