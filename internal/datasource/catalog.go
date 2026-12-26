package datasource

import "errors"

// ErrNoDatabase means the server answered and has no database of that name —
// a stale entry in the profile, not a network or credentials problem.
var ErrNoDatabase = errors.New("no such database on the server")

// CatalogLimit caps each catalog query. It is a safety net, not a page size: a
// driver returns an error rather than a catalog with tables missing from it.
const CatalogLimit = 200000

// Catalog is a database's structure: its tables, their columns and keys.
type Catalog struct {
	Tables []*CatalogTable `json:"tables"`
}

// CatalogTable is one table or view.
type CatalogTable struct {
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	Columns     []CatalogColumn `json:"columns"`
	PrimaryKey  []string        `json:"primary_key,omitempty"`
	ForeignKeys []ForeignKey    `json:"foreign_keys,omitempty"`

	// SQLName is the name quoted for the engine, ready for a FROM clause.
	SQLName string `json:"-"`
}

// CatalogColumn is one column.
type CatalogColumn struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Nullable bool   `json:"nullable"`
}

// ForeignKey is one foreign key; Columns and RefColumns pair up by position.
type ForeignKey struct {
	Columns    []string `json:"columns"`
	RefTable   string   `json:"ref_table"`
	RefColumns []string `json:"ref_columns"`
}

// HoldsRows reports whether the table stores rows of its own, rather than
// showing another's: counting a view runs whatever query is behind it.
func (t *CatalogTable) HoldsRows() bool {
	return t.Kind == "table" || t.Kind == "partitioned table"
}

// AddKeyColumn records one column of a key. Rows of one key arrive together,
// in key order; first says that this row starts a new key.
func (t *CatalogTable) AddKeyColumn(primary, first bool, column, refTable, refColumn string) {
	if primary {
		t.PrimaryKey = append(t.PrimaryKey, column)

		return
	}

	if first || len(t.ForeignKeys) == 0 {
		t.ForeignKeys = append(t.ForeignKeys, ForeignKey{RefTable: refTable})
	}

	fk := &t.ForeignKeys[len(t.ForeignKeys)-1]
	fk.Columns = append(fk.Columns, column)
	fk.RefColumns = append(fk.RefColumns, refColumn)
}
