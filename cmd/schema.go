package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/iamnikolie/svidoq/internal/datasource"
	"github.com/spf13/cobra"
)

var schemaFilter string

var schemaCmd = &cobra.Command{
	Use:   "schema <schema>",
	Short: "Show a whole database's structure in one compact page",
	Long: `Show a whole database's structure in one compact page: every table with its
columns, types, primary key and foreign keys, one line per table.

  * after a column: part of the primary key
  ? after a type:   the column may be NULL
  -> table.column:  a foreign key

Use it before writing SQL against an unfamiliar database; describe has a single
table's defaults, constraints and indexes.`,
	Args: cobra.ExactArgs(1),
	Example: `  svidoq --config acme schema billing
  svidoq --config acme schema billing --filter invoice`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cat, target, err := readCatalog(cmd.Context(), envFlag, args[0])
		if target != nil {
			announce(target)
		}

		if err != nil {
			return err
		}

		if schemaFilter != "" {
			match := nameMatcher(schemaFilter)
			cat.Tables = slices.DeleteFunc(cat.Tables, func(t *datasource.CatalogTable) bool { return !match(t.Name) })
		}

		format := formatFlag
		if jsonOutput {
			format = "json"
		}

		switch format {
		case "json":
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")

			return enc.Encode(struct {
				Schema string `json:"schema"`
				Env    string `json:"env"`
				*datasource.Catalog
			}{args[0], target.Env, cat})
		case "table", "":
			if err := writeCatalog(stdout, cat); err != nil {
				return err
			}

			if !quiet {
				fmt.Fprintf(stderr, "%d table(s)\n", len(cat.Tables))
			}

			return nil
		default:
			res := catalogRows(cat)
			res.Schema, res.Env = args[0], target.Env

			return emit(res)
		}
	},
}

// writeCatalog prints one line per table.
func writeCatalog(w io.Writer, cat *datasource.Catalog) error {
	for _, t := range cat.Tables {
		name := t.Name
		if t.Kind != "table" {
			name += " (" + t.Kind + ")"
		}

		parts := make([]string, 0, len(t.Columns))

		for _, c := range t.Columns {
			s := c.Name
			if slices.Contains(t.PrimaryKey, c.Name) {
				s += "*"
			}

			s += " " + c.Type
			if c.Nullable {
				s += "?"
			}

			for _, ref := range references(t, c.Name) {
				s += " -> " + ref
			}

			parts = append(parts, s)
		}

		for _, fk := range t.ForeignKeys {
			if len(fk.Columns) > 1 {
				parts = append(parts, fmt.Sprintf("(%s) -> %s(%s)",
					strings.Join(fk.Columns, ", "), fk.RefTable, strings.Join(fk.RefColumns, ", ")))
			}
		}

		if _, err := fmt.Fprintf(w, "%s: %s\n", name, strings.Join(parts, ", ")); err != nil {
			return err
		}
	}

	return nil
}

// references lists what a column points at by itself; a key over several
// columns is a property of the table, not of one of them.
func references(t *datasource.CatalogTable, column string) []string {
	var out []string

	for _, fk := range t.ForeignKeys {
		if len(fk.Columns) == 1 && fk.Columns[0] == column {
			out = append(out, fk.RefTable+"."+fk.RefColumns[0])
		}
	}

	return out
}

// catalogRows flattens a catalog to one row per column, for csv and tsv.
func catalogRows(cat *datasource.Catalog) *datasource.Result {
	res := &datasource.Result{Columns: []string{"table", "kind", "column", "type", "nullable", "primary_key", "references"}}

	for _, t := range cat.Tables {
		for _, c := range t.Columns {
			var refs []string

			for _, fk := range t.ForeignKeys {
				if i := slices.Index(fk.Columns, c.Name); i >= 0 {
					refs = append(refs, fk.RefTable+"."+fk.RefColumns[i])
				}
			}

			res.Rows = append(res.Rows, map[string]any{
				"table": t.Name, "kind": t.Kind, "column": c.Name, "type": c.Type, "nullable": c.Nullable,
				"primary_key": slices.Contains(t.PrimaryKey, c.Name), "references": strings.Join(refs, " "),
			})
		}
	}

	res.RowCount = len(res.Rows)

	return res
}

func init() {
	schemaCmd.Flags().StringVar(&schemaFilter, "filter", "", "only tables whose name contains this (% matches anything)")
	rootCmd.AddCommand(schemaCmd)
}
