// Package datasource defines the read-only query contract every svidoq driver
// implements. It is a leaf package: drivers import it and the registry imports
// both, so it must not import a concrete driver (that would be an import cycle).
package datasource

import (
	"context"
	"errors"
	"time"
)

// ErrUnknownSchema is returned when a name is not configured in the environment.
var ErrUnknownSchema = errors.New("unknown schema")

// QueryOpts controls a single query execution. Both fields are hard limits:
// the row cap protects the caller's context window and memory, the timeout
// protects the database.
type QueryOpts struct {
	Limit   int
	Timeout time.Duration

	// ByteaHex, when positive, adds the hex of a binary value's first
	// ByteaHex bytes to its placeholder. Drivers that never print a binary
	// placeholder ignore it.
	ByteaHex int
	// PlanJSON asks Explain for the plan as JSON, where the engine can give
	// one. A driver that cannot ignores it.
	PlanJSON bool
}

// Result is a driver-agnostic query result.
type Result struct {
	Schema    string           `json:"schema"`
	Env       string           `json:"env"`
	Columns   []string         `json:"columns"`
	Rows      []map[string]any `json:"rows"`
	RowCount  int              `json:"row_count"`
	Truncated bool             `json:"truncated"`
	ElapsedMS int64            `json:"elapsed_ms"`

	// Sections are further tables that belong to the same answer — the
	// constraints and indexes under a table's columns. Empty for most results.
	Sections []Section `json:"sections,omitempty"`
}

// Section is one titled table inside a result.
type Section struct {
	Title   string           `json:"title"`
	Columns []string         `json:"columns"`
	Rows    []map[string]any `json:"rows"`
}

// DatabaseLister is implemented by a driver that lists the server's databases
// itself; the CLI falls back to SHOW DATABASES for one that does not.
type DatabaseLister interface {
	Databases(ctx context.Context, opts QueryOpts) ([]string, error)
}

// Identifier is implemented by a driver that reports who it is connected as
// in its own words; the CLI falls back to a MySQL identity query for one that
// does not.
type Identifier interface {
	Identity(ctx context.Context, opts QueryOpts) (string, error)
}

// Datasource is a read-only queryable database.
type Datasource interface {
	Name() string
	Driver() string
	Query(ctx context.Context, sql string, opts QueryOpts) (*Result, error)
	Tables(ctx context.Context, like string, opts QueryOpts) (*Result, error)
	Describe(ctx context.Context, table string, opts QueryOpts) (*Result, error)
	Explain(ctx context.Context, sql string, opts QueryOpts) (*Result, error)
	Catalog(ctx context.Context, opts QueryOpts) (*Catalog, error)
	Close() error
}
