package cmd

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/iamnikolie/svidoq/internal/config"
	"github.com/iamnikolie/svidoq/internal/datasource"
	"github.com/iamnikolie/svidoq/internal/registry"
	"github.com/spf13/cobra"
)

var profilesCmd = &cobra.Command{
	Use:   "profiles",
	Short: "List the configured profiles (workspaces)",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		names, err := config.Profiles()
		if err != nil {
			return err
		}

		if len(names) == 0 {
			home, _ := config.Home()

			return fmt.Errorf("no profiles in %s — run 'svidoq config init --config <name>'", home)
		}

		for _, n := range names {
			fmt.Fprintln(stdout, n)
		}

		return nil
	},
}

var envsCmd = &cobra.Command{
	Use:   "envs",
	Short: "List the environments of the profile",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		names := cfg.EnvNames()
		if len(names) == 0 {
			return fmt.Errorf("no environments in %s", cfg.SourcePath())
		}

		def := cfg.ResolveEnv("")

		for _, n := range names {
			marker := ""
			if n == def {
				marker = "  (default)"
			}

			fmt.Fprintf(stdout, "%s%s\n", n, marker)
		}

		return nil
	},
}

var schemasCmd = &cobra.Command{
	Use:   "schemas",
	Short: "List the schemas reachable in an environment",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		names, discoverErr, err := schemaNames(cmd)
		if err != nil {
			return err
		}

		if discoverErr != nil {
			fmt.Fprintf(stderr, "warning: %v — listing configured schemas only\n", discoverErr)
		}

		if len(names) == 0 {
			return fmt.Errorf("no schemas in %s", cfg.SourcePath())
		}

		rows := make([]map[string]any, 0, len(names))

		for _, n := range names {
			t, resolveErr := cfg.Resolve(envFlag, n)
			if resolveErr != nil {
				rows = append(rows, map[string]any{"schema": n, "target": "!! " + resolveErr.Error(), "description": ""})

				continue
			}

			rows = append(rows, map[string]any{"schema": n, "target": t.Display, "description": t.Description})
		}

		return emit(&datasource.Result{
			Env:      cfg.ResolveEnv(envFlag),
			Columns:  []string{"schema", "description", "target"},
			Rows:     rows,
			RowCount: len(rows),
		})
	},
}

var checkCmd = &cobra.Command{
	Use:   "check",
	Short: "Connect to every schema in the environment and report what answers",
	Long: `Connect to every schema in the environment and report what answers.

Use it after editing a config, or as the first thing in triage: it separates
"the query is wrong" from "this database is unreachable from here".

  ok           connected; the detail says as whom
  missing      the server answered and has no such database: a stale entry
  unreachable  no connection, or the login was refused
  config       the profile entry itself does not resolve

'checks', with an s, runs the saved data checks instead.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		names, discoverErr, err := schemaNames(cmd)
		if err != nil {
			return err
		}

		rows := make([]map[string]any, 0, len(names)+1)
		start := time.Now()
		tally := map[string]int{}

		if discoverErr != nil {
			tally["unreachable"]++

			rows = append(rows, map[string]any{"schema": "(discover)", "status": "unreachable", "detail": firstLine(discoverErr.Error())})
		}

		probed := make([]map[string]any, len(names))

		parallel(len(names), func(i int) {
			status, detail := probe(cmd, names[i])
			probed[i] = map[string]any{"schema": names[i], "status": status, "detail": detail}
		})

		for _, row := range probed {
			tally[row["status"].(string)]++

			rows = append(rows, row)
		}

		if err := emit(&datasource.Result{
			Env:      cfg.ResolveEnv(envFlag),
			Columns:  []string{"schema", "status", "detail"},
			Rows:     rows,
			RowCount: len(rows),

			ElapsedMS: time.Since(start).Milliseconds(),
		}); err != nil {
			return err
		}

		return checkVerdict(tally, len(rows))
	},
}

// checkVerdict sums up check by what is wrong, since each kind has a
// different fix: the network, the profile, or a line to delete from it.
func checkVerdict(tally map[string]int, total int) error {
	var parts []string

	for _, status := range []string{"unreachable", "config", "missing"} {
		if n := tally[status]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, status))
		}
	}

	if len(parts) == 0 {
		return nil
	}

	return fmt.Errorf("not every schema answered (%d checked): %s", total, strings.Join(parts, ", "))
}

// probeFailure names the status of a failed probe.
func probeFailure(err error) (status, detail string) {
	if errors.Is(err, datasource.ErrNoDatabase) {
		return "missing", datasource.ErrNoDatabase.Error() + " — remove the entry from the profile, or create the database"
	}

	return "unreachable", firstLine(err.Error())
}

// discoverLimit caps SHOW DATABASES. A server with more databases than this is
// not one a person browses by name, and a truncated list must not pass silently.
const discoverLimit = 10000

// schemaNames lists an environment's schemas: the configured ones plus, when
// discover is on, every database the server shows. A failed discovery is
// returned separately so the configured names stay usable.
func schemaNames(cmd *cobra.Command) (names []string, discoverErr, err error) {
	names, err = cfg.SchemaNames(envFlag)
	if err != nil || !cfg.Discovers(envFlag) {
		return names, nil, err
	}

	databases, discoverErr := discover(cmd)
	if discoverErr != nil {
		return names, fmt.Errorf("discovery failed: %w", discoverErr), nil
	}

	names, err = cfg.WithDiscovered(envFlag, databases)

	return names, nil, err
}

// discover asks the environment's server which databases this user can see.
func discover(cmd *cobra.Command) ([]string, error) {
	ds, target, err := registry.OpenServer(cfg, envFlag)
	if err != nil {
		return nil, err
	}
	defer ds.Close()

	if l, ok := ds.(datasource.DatabaseLister); ok {
		return l.Databases(cmd.Context(), datasource.QueryOpts{Limit: discoverLimit, Timeout: queryTimeout(target)})
	}

	res, err := ds.Query(cmd.Context(), "SHOW DATABASES",
		datasource.QueryOpts{Limit: discoverLimit, Timeout: queryTimeout(target)})
	if err != nil {
		return nil, err
	}

	if res.Truncated {
		return nil, fmt.Errorf("SHOW DATABASES returned more than %d databases", discoverLimit)
	}

	if len(res.Columns) == 0 {
		return nil, fmt.Errorf("SHOW DATABASES returned no columns")
	}

	out := make([]string, 0, len(res.Rows))
	for _, row := range res.Rows {
		out = append(out, fmt.Sprint(row[res.Columns[0]]))
	}

	return out, nil
}

// probe opens one schema and asks the server who it thinks we are. It returns
// a status word and a one-line detail rather than an error, so one dead schema
// does not hide the state of the others.
func probe(cmd *cobra.Command, schema string) (status, detail string) {
	ds, target, err := openSchema(cfg, envFlag, schema)
	if err != nil {
		return "config", firstLine(err.Error())
	}
	defer ds.Close()

	if id, ok := ds.(datasource.Identifier); ok {
		detail, err := id.Identity(cmd.Context(), datasource.QueryOpts{Limit: 1, Timeout: queryTimeout(target)})
		if err != nil {
			return probeFailure(err)
		}

		return "ok", detail
	}

	res, err := ds.Query(cmd.Context(), "SELECT CURRENT_USER() AS user, DATABASE() AS db, VERSION() AS version",
		datasource.QueryOpts{Limit: 1, Timeout: queryTimeout(target)})
	if err != nil {
		return probeFailure(err)
	}

	if len(res.Rows) == 0 {
		return "unreachable", "no rows from identity query"
	}

	row := res.Rows[0]

	return "ok", fmt.Sprintf("%v @ %v (%v)", row["user"], row["db"], row["version"])
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}

	return s
}

func init() {
	rootCmd.AddCommand(profilesCmd, envsCmd, schemasCmd, checkCmd)
}
