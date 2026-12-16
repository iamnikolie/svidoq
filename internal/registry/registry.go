// Package registry opens a configured schema as a concrete driver. It imports
// both the datasource contract and the drivers, keeping that knowledge out of
// the leaf packages.
package registry

import (
	"fmt"

	"github.com/iamnikolie/svidoq/internal/config"
	"github.com/iamnikolie/svidoq/internal/datasource"
	mysqldrv "github.com/iamnikolie/svidoq/internal/driver/mysql"
	pgdrv "github.com/iamnikolie/svidoq/internal/driver/postgres"
	"github.com/iamnikolie/svidoq/internal/tunnel"
)

// Open resolves a schema in an environment and dials it.
func Open(cfg *config.Config, env, schema string) (datasource.Datasource, *config.Target, error) {
	target, err := cfg.Resolve(env, schema)
	if err != nil {
		return nil, nil, err
	}

	return dial(target)
}

// OpenServer dials an environment's server with no database selected, for
// discovery.
func OpenServer(cfg *config.Config, env string) (datasource.Datasource, *config.Target, error) {
	target, err := cfg.ServerTarget(env)
	if err != nil {
		return nil, nil, err
	}

	return dial(target)
}

func dial(target *config.Target) (datasource.Datasource, *config.Target, error) {
	switch target.Driver {
	case "mysql", "mariadb":
		// A nil *tunnel.Tunnel must not become a non-nil interface.
		var via mysqldrv.Transport
		if target.SSH != nil {
			via = tunnel.New(*target.SSH, config.ConnectTimeout)
		}

		ds, err := mysqldrv.Open(target.Schema, target.DSN, config.ConnectTimeout, via)
		if err != nil {
			return nil, nil, err
		}

		return ds, target, nil
	case config.DriverPostgres:
		var via pgdrv.Transport
		if target.SSH != nil {
			via = tunnel.New(*target.SSH, config.ConnectTimeout)
		}

		ds, err := pgdrv.Open(target.Schema, target.DSN, target.SearchPath, config.ConnectTimeout, via)
		if err != nil {
			return nil, nil, err
		}

		return ds, target, nil
	default:
		return nil, nil, fmt.Errorf("unsupported driver %q (supported: mysql, mariadb, postgres)", target.Driver)
	}
}
