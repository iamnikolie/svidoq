package cmd

import (
	"encoding/json"
	"fmt"

	"github.com/iamnikolie/svidoq/internal/datasource"
	"github.com/iamnikolie/svidoq/internal/render"
)

// emit writes a result in the requested format and reports truncation.
//
// The truncation notice goes to stderr, not stdout: a caller piping into jq
// must not have a warning land in the middle of its JSON, but a caller reading
// the output must not silently believe it saw every row.
func emit(res *datasource.Result) error {
	format := formatFlag
	if jsonOutput {
		format = "json"
	}

	switch format {
	case "json":
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")

		if err := enc.Encode(res); err != nil {
			return err
		}
	case "csv":
		if err := render.Delimited(stdout, res.Columns, res.Rows, ','); err != nil {
			return err
		}
	case "tsv":
		if err := render.Delimited(stdout, res.Columns, res.Rows, '\t'); err != nil {
			return err
		}
	case "table", "":
		if len(res.Rows) == 1 {
			if err := render.KV(stdout, res.Columns, res.Rows[0]); err != nil {
				return err
			}

			break
		}

		if err := render.Table(stdout, res.Columns, res.Rows); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown --format %q (table|json|csv|tsv)", format)
	}

	if err := emitSections(format, res.Sections); err != nil {
		return err
	}

	if !quiet && format != "json" {
		fmt.Fprintf(stderr, "%d row(s) in %dms\n", res.RowCount, res.ElapsedMS)
	}

	if res.Truncated {
		fmt.Fprintf(stderr,
			"truncated at %d rows — narrow the query, or raise --limit up to the environment's max_limit\n",
			res.RowCount)
	}

	return nil
}

// emitSections writes the further tables of a result (a table's constraints
// and indexes) after the main one, each under a "-- title" line. JSON output
// carries them inside the result object instead.
func emitSections(format string, sections []datasource.Section) error {
	if format == "json" {
		return nil
	}

	for _, s := range sections {
		if _, err := fmt.Fprintf(stdout, "\n-- %s\n", s.Title); err != nil {
			return err
		}

		var err error

		switch format {
		case "csv":
			err = render.Delimited(stdout, s.Columns, s.Rows, ',')
		case "tsv":
			err = render.Delimited(stdout, s.Columns, s.Rows, '\t')
		default:
			if len(s.Rows) == 0 {
				_, err = fmt.Fprintln(stdout, "(none)")
			} else {
				err = render.Table(stdout, s.Columns, s.Rows)
			}
		}

		if err != nil {
			return err
		}
	}

	return nil
}
