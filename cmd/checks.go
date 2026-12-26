package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/iamnikolie/svidoq/internal/config"
	"github.com/iamnikolie/svidoq/internal/datasource"
	"github.com/iamnikolie/svidoq/internal/render"
	"github.com/spf13/cobra"
)

var checksList bool

// checkSample is how many offending rows a violated check shows.
const checkSample = 5

var checksCmd = &cobra.Command{
	Use:   "checks [name...]",
	Short: "Run the profile's saved data checks and show what they caught",
	Long: `Run the profile's saved data checks and show what they caught.

A check is a query for what should not be there: every row it returns is a
violation. They live in checks.yaml next to the profile's config:

  checks:
    - name: paid-without-date
      description: "a paid invoice has a payment date"
      schema: billing
      sql: SELECT id FROM invoices WHERE status = 'paid' AND paid_at IS NULL

Clean checks print nothing, and the exit code is 0 only when every check ran
and found nothing. ('check', without the s, tests connections, not data.)`,
	Example: `  svidoq --config acme checks
  svidoq --config acme checks paid-without-date
  svidoq --config acme checks --list`,
	RunE: func(cmd *cobra.Command, args []string) error {
		all, err := cfg.Checks()
		if err != nil {
			return err
		}

		selected, err := selectChecks(all, args)
		if err != nil {
			return err
		}

		if checksList {
			return listChecks(selected)
		}

		out := make([]checkOutcome, len(selected))

		parallel(len(selected), func(i int) { out[i] = runCheck(cmd.Context(), selected[i]) })

		if err := emitChecks(out); err != nil {
			return err
		}

		return checksVerdict(out)
	},
}

// checkOutcome is one check's result. Status is ok, violated or error; an
// error means the check did not run, which is not the same as clean.
type checkOutcome struct {
	Check       string           `json:"check"`
	Description string           `json:"description,omitempty"`
	Schema      string           `json:"schema"`
	Status      string           `json:"status"`
	Rows        int              `json:"rows"`
	More        bool             `json:"more_rows"`
	Error       string           `json:"error,omitempty"`
	Columns     []string         `json:"columns,omitempty"`
	Sample      []map[string]any `json:"sample,omitempty"`
}

func (o checkOutcome) count() string {
	if o.More {
		return fmt.Sprintf("%d+", o.Rows)
	}

	return fmt.Sprint(o.Rows)
}

func selectChecks(all []config.Check, names []string) ([]config.Check, error) {
	if len(names) == 0 {
		return all, nil
	}

	var out []config.Check

	for _, n := range names {
		i := slices.IndexFunc(all, func(k config.Check) bool { return k.Name == n })
		if i < 0 {
			known := make([]string, len(all))
			for j, k := range all {
				known[j] = k.Name
			}

			return nil, fmt.Errorf("unknown check %q (configured: %s)", n, strings.Join(known, ", "))
		}

		out = append(out, all[i])
	}

	return out, nil
}

func listChecks(checks []config.Check) error {
	res := &datasource.Result{Env: cfg.ResolveEnv(envFlag), Columns: []string{"check", "schema", "description"}}

	for _, k := range checks {
		res.Rows = append(res.Rows, map[string]any{"check": k.Name, "schema": k.Schema, "description": k.Description})
	}

	res.RowCount = len(res.Rows)

	return emit(res)
}

// runCheck sends a check down the same path as query: the same validator, the
// same read-only transaction, the same caps.
func runCheck(ctx context.Context, k config.Check) checkOutcome {
	o := checkOutcome{Check: k.Name, Description: k.Description, Schema: k.Schema, Status: "error"}

	ds, target, err := openSchema(cfg, envFlag, k.Schema)
	if err != nil {
		o.Error = firstLine(err.Error())

		return o
	}
	defer ds.Close()

	limit, _ := rowLimit(target)

	res, err := ds.Query(ctx, k.SQL, datasource.QueryOpts{Limit: limit, Timeout: queryTimeout(target), ByteaHex: byteaHex})
	if err != nil {
		o.Error = firstLine(err.Error())

		return o
	}

	o.Status, o.Rows, o.More = "ok", len(res.Rows), res.Truncated

	if len(res.Rows) > 0 {
		o.Status, o.Columns, o.Sample = "violated", res.Columns, res.Rows[:min(len(res.Rows), checkSample)]
	}

	return o
}

func emitChecks(out []checkOutcome) error {
	format := formatFlag
	if jsonOutput {
		format = "json"
	}

	switch format {
	case "json":
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")

		return enc.Encode(struct {
			Env    string         `json:"env"`
			Checks []checkOutcome `json:"checks"`
		}{cfg.ResolveEnv(envFlag), out})
	case "table", "":
		return writeChecks(out)
	default:
		res := &datasource.Result{Columns: []string{"check", "schema", "status", "rows", "error"}}
		for _, o := range out {
			res.Rows = append(res.Rows, map[string]any{
				"check": o.Check, "schema": o.Schema, "status": o.Status, "rows": o.count(), "error": o.Error,
			})
		}

		res.RowCount = len(res.Rows)

		return emit(res)
	}
}

// writeChecks prints only what needs attention.
func writeChecks(out []checkOutcome) error {
	for _, o := range out {
		if o.Status == "ok" {
			continue
		}

		head := fmt.Sprintf("DID NOT RUN  %s (%s): %s", o.Check, o.Schema, o.Error)
		if o.Status == "violated" {
			head = fmt.Sprintf("VIOLATED  %s (%s): %s row(s)", o.Check, o.Schema, o.count())
		}

		if o.Description != "" {
			head += "\n" + o.Description
		}

		if _, err := fmt.Fprintln(stdout, head); err != nil {
			return err
		}

		if err := render.Table(stdout, o.Columns, o.Sample); err != nil {
			return err
		}

		if o.Rows > len(o.Sample) {
			fmt.Fprintf(stdout, "... first %d shown\n", len(o.Sample))
		}

		fmt.Fprintln(stdout)
	}

	return nil
}

func checksVerdict(out []checkOutcome) error {
	violated, failed := 0, 0

	for _, o := range out {
		switch o.Status {
		case "violated":
			violated++
		case "error":
			failed++
		}
	}

	if violated+failed == 0 {
		if !quiet {
			fmt.Fprintf(stderr, "%d check(s), all clean\n", len(out))
		}

		return nil
	}

	msg := fmt.Sprintf("%d of %d checks violated", violated, len(out))
	if failed > 0 {
		msg += fmt.Sprintf(", %d did not run", failed)
	}

	return errors.New(msg)
}

func init() {
	checksCmd.Flags().BoolVar(&checksList, "list", false, "list the checks without running them")
	rootCmd.AddCommand(checksCmd)
}
