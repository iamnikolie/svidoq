package mysql

import (
	"context"
	"fmt"
	"strings"

	"github.com/iamnikolie/svidoq/internal/datasource"
)

// The catalog queries carry no caller text at all, and go through runReadOnly
// like every statement. The aliases matter: MySQL 8 returns information_schema
// column names in upper case unless they are named here.
const (
	catalogColumnsSQL = "SELECT c.table_name AS tbl, t.table_type AS kind, c.column_name AS col," +
		" c.column_type AS type, c.is_nullable AS nullable" +
		" FROM information_schema.columns c" +
		" JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name" +
		" WHERE c.table_schema = DATABASE() ORDER BY c.table_name, c.ordinal_position"

	catalogKeysSQL = "SELECT k.table_name AS tbl, k.constraint_name AS name, k.column_name AS col," +
		" k.referenced_table_schema AS ref_schema, k.referenced_table_name AS ref_tbl," +
		" k.referenced_column_name AS ref_col, DATABASE() AS db" +
		" FROM information_schema.key_column_usage k" +
		" WHERE k.table_schema = DATABASE()" +
		" AND (k.constraint_name = 'PRIMARY' OR k.referenced_table_name IS NOT NULL)" +
		" ORDER BY k.table_name, k.constraint_name, k.ordinal_position"
)

// Catalog returns every table and view with its columns and keys.
func (d *DB) Catalog(ctx context.Context, opts datasource.QueryOpts) (*datasource.Catalog, error) {
	opts.Limit = datasource.CatalogLimit

	cols, err := d.runReadOnly(ctx, catalogColumnsSQL, opts)
	if err != nil {
		return nil, err
	}

	keys, err := d.runReadOnly(ctx, catalogKeysSQL, opts)
	if err != nil {
		return nil, err
	}

	if cols.Truncated || keys.Truncated {
		return nil, fmt.Errorf("the catalog of %s has more than %d rows; use tables and describe", d.name, opts.Limit)
	}

	return buildCatalog(cols.Rows, keys.Rows), nil
}

func buildCatalog(cols, keys []map[string]any) *datasource.Catalog {
	cat := &datasource.Catalog{Tables: []*datasource.CatalogTable{}}
	byName := map[string]*datasource.CatalogTable{}

	for _, r := range cols {
		name := text(r["tbl"])

		t := byName[name]
		if t == nil {
			t = &datasource.CatalogTable{Name: name, Kind: tableKind(text(r["kind"])), SQLName: quoteIdent(name)}
			byName[name] = t
			cat.Tables = append(cat.Tables, t)
		}

		t.Columns = append(t.Columns, datasource.CatalogColumn{
			Name: text(r["col"]), Type: text(r["type"]), Nullable: text(r["nullable"]) == "YES",
		})
	}

	prev := ""

	for _, r := range keys {
		t := byName[text(r["tbl"])]
		if t == nil {
			continue
		}

		// A foreign key may point into another database on the same server.
		ref := text(r["ref_tbl"])
		if s := text(r["ref_schema"]); s != "" && s != text(r["db"]) {
			ref = s + "." + ref
		}

		key := t.Name + "\x00" + text(r["name"])
		t.AddKeyColumn(r["ref_tbl"] == nil, key != prev, text(r["col"]), ref, text(r["ref_col"]))
		prev = key
	}

	return cat
}

func tableKind(s string) string {
	if s == "BASE TABLE" {
		return "table"
	}

	return strings.ToLower(s)
}

func quoteIdent(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

func text(v any) string {
	if v == nil {
		return ""
	}

	return fmt.Sprint(v)
}
