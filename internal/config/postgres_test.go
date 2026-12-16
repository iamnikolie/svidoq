package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The office's cutover: the old MySQL database and the new PostgreSQL one in
// one profile, as two environments, plus a schema that overrides its engine.
const cutover = `
default_env: dev
environments:
  dev:
    driver: postgres
    host: 10.0.0.5
    user: office_ro
    password: "p@ss/w:rd?"
    params: "sslmode=require"
  dev-mysql:
    host: 10.0.0.6
    user: readonly
    password: mypw
schemas:
  office:
    description: "the office"
    search_path: public, audit
  legacy:
    driver: mysql
    database: legacy_db
`

func TestPostgresTarget(t *testing.T) {
	cfg, err := Load(write(t, "erp", cutover))
	require.NoError(t, err)

	pg, err := cfg.Resolve("dev", "office")
	require.NoError(t, err)

	assert.Equal(t, DriverPostgres, pg.Driver)
	assert.Equal(t, "postgres://office_ro:p%40ss%2Fw%3Ard%3F@10.0.0.5:5432/office?sslmode=require", pg.DSN)
	assert.Equal(t, "postgres office_ro@10.0.0.5:5432/office", pg.Display)
	assert.Equal(t, "public, audit", pg.SearchPath)
	assert.NotContains(t, pg.Display, "p@ss")

	my, err := cfg.Resolve("dev-mysql", "office")
	require.NoError(t, err)

	assert.Equal(t, "mysql", my.Driver)
	assert.Equal(t, "readonly:mypw@tcp(10.0.0.6:3306)/office?parseTime=true", my.DSN)
	assert.Empty(t, my.SearchPath)

	// A schema's driver overrides its environment's.
	legacy, err := cfg.Resolve("dev", "legacy")
	require.NoError(t, err)

	assert.Equal(t, "mysql", legacy.Driver)
	assert.Equal(t, "office_ro:p@ss/w:rd?@tcp(10.0.0.5:3306)/legacy_db?parseTime=true&sslmode=require", legacy.DSN)
}

func TestPostgresDefaults(t *testing.T) {
	cfg, err := Load(write(t, "erp", `
environments:
  dev:
    driver: PostgreSQL
    host: db
    port: 6432
    user: ro
schemas:
  office: {}
  raw:
    url: "postgres://u:secret@h:5555/raw?sslmode=disable"
`))
	require.NoError(t, err)

	office, err := cfg.Resolve("dev", "office")
	require.NoError(t, err)
	assert.Equal(t, "postgres://ro@db:6432/office", office.DSN)
	assert.Equal(t, DefaultSearchPath, office.SearchPath)

	raw, err := cfg.Resolve("dev", "raw")
	require.NoError(t, err)
	assert.Equal(t, "postgres u@h:5555/raw", raw.Display)

	server, err := cfg.ServerTarget("dev")
	require.NoError(t, err)
	assert.Equal(t, "postgres://ro@db:6432/", server.DSN)
}
