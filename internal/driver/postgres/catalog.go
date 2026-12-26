package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/iamnikolie/svidoq/internal/datasource"
)

// Like the queries in meta.go: fixed text, no caller input, run through the
// validator and the read-only transaction. They cover the same relations as
// tablesSQL — the search_path schemas, without a partitioned table's parts.
const (
	catalogColumnsSQL = `SELECT n.nspname::text AS nsp, c.relname::text AS tbl,
       CASE c.relkind WHEN 'r' THEN 'table' WHEN 'p' THEN 'partitioned table' WHEN 'v' THEN 'view'
            WHEN 'm' THEN 'materialized view' ELSE 'foreign table' END AS kind,
       a.attname::text AS col, pg_catalog.format_type(a.atttypid, a.atttypmod) AS type,
       CASE WHEN a.attnotnull THEN 'NO' ELSE 'YES' END AS nullable
  FROM pg_catalog.pg_class c
  JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
 WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f')
   AND n.nspname = ANY (pg_catalog.current_schemas(false))
   AND NOT c.relispartition
 ORDER BY n.nspname <> 'public', n.nspname, c.relname, a.attnum`

	catalogKeysSQL = `SELECT n.nspname::text AS nsp, c.relname::text AS tbl, k.conname::text AS name,
       k.contype::text AS kind, a.attname::text AS col,
       fn.nspname::text AS ref_nsp, fc.relname::text AS ref_tbl, fa.attname::text AS ref_col
  FROM pg_catalog.pg_constraint k
  JOIN pg_catalog.pg_class c ON c.oid = k.conrelid
  JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
 CROSS JOIN LATERAL unnest(k.conkey, k.confkey) WITH ORDINALITY AS p(att, fatt, ord)
  JOIN pg_catalog.pg_attribute a ON a.attrelid = k.conrelid AND a.attnum = p.att
  LEFT JOIN pg_catalog.pg_class fc ON fc.oid = k.confrelid
  LEFT JOIN pg_catalog.pg_namespace fn ON fn.oid = fc.relnamespace
  LEFT JOIN pg_catalog.pg_attribute fa ON fa.attrelid = k.confrelid AND fa.attnum = p.fatt
 WHERE k.contype IN ('p', 'f')
   AND n.nspname = ANY (pg_catalog.current_schemas(false))
   AND NOT c.relispartition
 ORDER BY n.nspname, c.relname, k.conname, p.ord`
)

// Catalog returns every relation of the search_path schemas with its columns
// and keys. A name outside public is qualified, as in Tables.
func (d *DB) Catalog(ctx context.Context, opts datasource.QueryOpts) (*datasource.Catalog, error) {
	opts.Limit = datasource.CatalogLimit

	res, err := d.run(ctx, opts, stmt{sql: catalogColumnsSQL}, stmt{sql: catalogKeysSQL})
	if err != nil {
		return nil, err
	}

	// run stops at a truncated result, so a short slice means the same.
	if len(res) < 2 || res[1].Truncated {
		return nil, fmt.Errorf("the catalog of %s has more than %d rows; use tables and describe", d.name, opts.Limit)
	}

	return buildCatalog(res[0].Rows, res[1].Rows), nil
}

func buildCatalog(cols, keys []map[string]any) *datasource.Catalog {
	cat := &datasource.Catalog{Tables: []*datasource.CatalogTable{}}
	byName := map[string]*datasource.CatalogTable{}

	for _, r := range cols {
		nsp, tbl := text(r["nsp"]), text(r["tbl"])
		id := nsp + "\x00" + tbl

		t := byName[id]
		if t == nil {
			t = &datasource.CatalogTable{
				Name: qualified(nsp, tbl), Kind: text(r["kind"]),
				SQLName: quoteIdent(nsp) + "." + quoteIdent(tbl),
			}
			byName[id] = t
			cat.Tables = append(cat.Tables, t)
		}

		t.Columns = append(t.Columns, datasource.CatalogColumn{
			Name: text(r["col"]), Type: shortTypeName(text(r["type"])), Nullable: text(r["nullable"]) == "YES",
		})
	}

	prev := ""

	for _, r := range keys {
		id := text(r["nsp"]) + "\x00" + text(r["tbl"])

		t := byName[id]
		if t == nil {
			continue
		}

		key := id + "\x00" + text(r["name"])
		t.AddKeyColumn(text(r["kind"]) == "p", key != prev, text(r["col"]),
			qualified(text(r["ref_nsp"]), text(r["ref_tbl"])), text(r["ref_col"]))
		prev = key
	}

	return cat
}

func qualified(nsp, name string) string {
	if nsp == "public" || nsp == "" {
		return name
	}

	return nsp + "." + name
}

func quoteIdent(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

func text(v any) string {
	if v == nil {
		return ""
	}

	return fmt.Sprint(v)
}
