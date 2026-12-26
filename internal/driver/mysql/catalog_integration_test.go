package mysql

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iamnikolie/svidoq/internal/datasource"
)

func TestIntegrationCatalog(t *testing.T) {
	db := testDB(t)
	o := datasource.QueryOpts{Limit: 1, Timeout: 5 * time.Second} // the caller's row cap must not cut a catalog

	cat, err := db.Catalog(context.Background(), o)
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}

	i := slices.IndexFunc(cat.Tables, func(t *datasource.CatalogTable) bool { return t.Name == "odd`name" })
	if i < 0 {
		t.Fatalf("odd`name not listed (make integration-engine seeds it): %+v", cat.Tables)
	}

	tb := cat.Tables[i]
	if tb.Kind != "table" || !slices.Equal(tb.PrimaryKey, []string{"b", "a"}) || len(tb.Columns) != 3 || !tb.Columns[2].Nullable {
		t.Errorf("got %+v", tb)
	}

	if len(tb.ForeignKeys) != 1 || tb.ForeignKeys[0].RefTable != "invoices" || tb.ForeignKeys[0].RefColumns[0] != "id" {
		t.Errorf("foreign keys: %+v", tb.ForeignKeys)
	}

	res, err := db.Query(context.Background(), "SELECT count(*) AS n FROM "+tb.SQLName, o)
	if err != nil || len(res.Rows) != 1 {
		t.Errorf("count through SQLName: %v", err)
	}
}

func TestIntegrationMissingDatabase(t *testing.T) {
	db := testDBNamed(t, "not_there")

	_, err := db.Query(context.Background(), "SELECT 1", datasource.QueryOpts{Limit: 1, Timeout: 5 * time.Second})
	if !errors.Is(err, datasource.ErrNoDatabase) {
		t.Errorf("want ErrNoDatabase, got %v", err)
	}
}
