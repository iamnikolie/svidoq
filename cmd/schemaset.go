package cmd

import (
	"context"
	"sync"

	"github.com/iamnikolie/svidoq/internal/config"
	"github.com/iamnikolie/svidoq/internal/datasource"
	"github.com/iamnikolie/svidoq/internal/registry"
)

// openSchema is indirected so tests can stand in for a server.
var openSchema = registry.Open

// maxParallel bounds how many schemas one command talks to at once. Each may
// be an SSH login of its own, and a read-only login often has a limit of five
// connections or so, which other commands need a share of.
const maxParallel = 3

// parallel runs fn for every index below n, at most maxParallel at a time.
func parallel(n int, fn func(i int)) {
	var wg sync.WaitGroup

	slots := make(chan struct{}, maxParallel)

	for i := range n {
		wg.Add(1)

		slots <- struct{}{}

		go func() {
			defer func() { <-slots; wg.Done() }()

			fn(i)
		}()
	}

	wg.Wait()
}

// readCatalog opens one schema and reads its structure.
func readCatalog(ctx context.Context, env, schema string) (*datasource.Catalog, *config.Target, error) {
	ds, target, err := openSchema(cfg, env, schema)
	if err != nil {
		return nil, nil, err
	}
	defer ds.Close()

	cat, err := ds.Catalog(ctx, datasource.QueryOpts{Timeout: queryTimeout(target)})

	return cat, target, err
}

// capRows applies the row cap to a result svidoq assembled itself. Structure
// gets the metadata default, as in metaOpts; --limit lowers it.
func capRows(res *datasource.Result) *datasource.Result {
	limit := config.DefaultMaxLimit
	if limitFlag > 0 {
		limit = min(limit, limitFlag)
	}

	if len(res.Rows) > limit {
		res.Rows, res.Truncated = res.Rows[:limit], true
	}

	res.RowCount = len(res.Rows)

	return res
}
