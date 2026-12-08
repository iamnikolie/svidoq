package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// write lays down a profile in a throwaway SVIDOQ_HOME and returns its name.
func write(t *testing.T, profile, body string) string {
	t.Helper()

	home := t.TempDir()
	t.Setenv("SVIDOQ_HOME", home)

	dir := filepath.Join(home, profile)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(body), 0o600))

	return profile
}

const sample = `
default_env: prod
environments:
  prod:
    host: db-prod.internal
    user: readonly
    password: s3cret
    limit: 10
    max_limit: 100
    timeout: 5s
  staging:
    host: db-staging.internal
    user: readonly
    password: stagepw
schemas:
  billing:
    description: "invoices"
  analytics:
    host: analytics.internal
    database: analytics_rollup
`

func TestResolveComposesDSNFromEnvironmentAndSchema(t *testing.T) {
	p := write(t, "acme", sample)

	cfg, err := Load(p)
	require.NoError(t, err)

	target, err := cfg.Resolve("", "billing")
	require.NoError(t, err)

	assert.Equal(t, "prod", target.Env, "empty --env resolves to default_env")
	assert.Equal(t, "readonly:s3cret@tcp(db-prod.internal:3306)/billing?parseTime=true", target.DSN)
	assert.Equal(t, 10, target.Limit)
	assert.Equal(t, 100, target.MaxLimit)
	assert.Equal(t, 5*time.Second, target.Timeout)
}

// The point of the three-level model: a schema that lives elsewhere overrides
// only what differs, and inherits the credential.
func TestSchemaOverridesOnlyWhatItSets(t *testing.T) {
	p := write(t, "acme", sample)

	cfg, err := Load(p)
	require.NoError(t, err)

	target, err := cfg.Resolve("prod", "analytics")
	require.NoError(t, err)

	assert.Equal(t, "readonly:s3cret@tcp(analytics.internal:3306)/analytics_rollup?parseTime=true", target.DSN)
}

func TestSameSchemaFollowsTheEnvironment(t *testing.T) {
	p := write(t, "acme", sample)

	cfg, err := Load(p)
	require.NoError(t, err)

	target, err := cfg.Resolve("staging", "billing")
	require.NoError(t, err)

	assert.Contains(t, target.DSN, "db-staging.internal")
	assert.Equal(t, DefaultLimit, target.Limit, "an environment without limits gets the defaults")
	assert.Equal(t, DefaultTimeout, target.Timeout)
}

func TestDisplayNeverCarriesThePassword(t *testing.T) {
	p := write(t, "acme", sample)

	cfg, err := Load(p)
	require.NoError(t, err)

	target, err := cfg.Resolve("prod", "billing")
	require.NoError(t, err)

	assert.NotContains(t, target.Display, "s3cret")
	assert.Contains(t, target.Display, "db-prod.internal")
}

func TestPasswordFromEnvironmentVariable(t *testing.T) {
	p := write(t, "acme", `
default_env: prod
environments:
  prod:
    host: h
    user: u
    password_env: ACME_PW
schemas:
  billing: {}
`)
	t.Setenv("ACME_PW", "from-env")

	cfg, err := Load(p)
	require.NoError(t, err)

	target, err := cfg.Resolve("", "billing")
	require.NoError(t, err)

	assert.Contains(t, target.DSN, ":from-env@")
}

func TestPasswordEnvPointingAtNothingIsAnError(t *testing.T) {
	p := write(t, "acme", `
default_env: prod
environments:
  prod:
    host: h
    user: u
    password_env: ACME_PW_UNSET
schemas:
  billing: {}
`)

	cfg, err := Load(p)
	require.NoError(t, err)

	_, err = cfg.Resolve("", "billing")
	require.ErrorIs(t, err, ErrIncomplete, "a dangling password_env must fail loudly, not connect without a password")
}

// A literal password is used exactly as written. Expanding it would truncate
// every password containing a dollar sign — an entirely ordinary character in
// a generated password, and the bug that this test exists to prevent.
func TestLiteralPasswordIsNotExpanded(t *testing.T) {
	p := write(t, "acme", `
default_env: prod
environments:
  prod:
    host: h
    user: u
    password: "aA1$bC2dE3f"
schemas:
  billing: {}
`)
	t.Setenv("bC2dE3f", "SHOULD-NOT-APPEAR")

	cfg, err := Load(p)
	require.NoError(t, err)

	target, err := cfg.Resolve("", "billing")
	require.NoError(t, err)

	assert.Contains(t, target.DSN, ":aA1$bC2dE3f@")
	assert.NotContains(t, target.DSN, "SHOULD-NOT-APPEAR")
}

// The same hazard through the full-DSN escape hatch.
func TestURLIsNotExpanded(t *testing.T) {
	p := write(t, "acme", `
default_env: prod
environments:
  prod: {host: h, user: u}
schemas:
  legacy:
    url: "u:pa$$word@tcp(1.2.3.4:3306)/legacy?parseTime=true"
`)

	cfg, err := Load(p)
	require.NoError(t, err)

	target, err := cfg.Resolve("", "legacy")
	require.NoError(t, err)

	assert.Equal(t, "u:pa$$word@tcp(1.2.3.4:3306)/legacy?parseTime=true", target.DSN)
}

func TestPasswordFromCommand(t *testing.T) {
	p := write(t, "acme", `
default_env: prod
environments:
  prod:
    host: h
    user: u
    password_command: "printf 'from-command\n'"
schemas:
  billing: {}
`)

	cfg, err := Load(p)
	require.NoError(t, err)

	target, err := cfg.Resolve("", "billing")
	require.NoError(t, err)

	assert.Contains(t, target.DSN, ":from-command@", "trailing newline must be trimmed")
}

func TestPasswordCommandFailureIsReported(t *testing.T) {
	p := write(t, "acme", `
default_env: prod
environments:
  prod:
    host: h
    user: u
    password_command: "echo 'not signed in' >&2; exit 1"
schemas:
  billing: {}
`)

	cfg, err := Load(p)
	require.NoError(t, err)

	_, err = cfg.Resolve("", "billing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not signed in", "stderr from the secret manager is the useful part")
}

func TestPasswordFromProcessEnvFallback(t *testing.T) {
	p := write(t, "acme", `
default_env: prod
environments:
  prod:
    host: h
    user: u
schemas:
  billing: {}
`)
	t.Setenv("SVIDOQ_PASSWORD_PROD", "fallback")

	cfg, err := Load(p)
	require.NoError(t, err)

	target, err := cfg.Resolve("", "billing")
	require.NoError(t, err)

	assert.Contains(t, target.DSN, ":fallback@")
}

func TestURLEscapeHatchWins(t *testing.T) {
	p := write(t, "acme", `
default_env: prod
environments:
  prod:
    host: ignored
    user: ignored
schemas:
  legacy:
    url: "u:p@tcp(1.2.3.4:3307)/legacy?parseTime=true"
`)

	cfg, err := Load(p)
	require.NoError(t, err)

	target, err := cfg.Resolve("", "legacy")
	require.NoError(t, err)

	assert.Equal(t, "u:p@tcp(1.2.3.4:3307)/legacy?parseTime=true", target.DSN)
	assert.Equal(t, "u:***@tcp(1.2.3.4:3307)/legacy?parseTime=true", target.Display)
}

func TestUnknownEnvironmentAndSchemaListWhatExists(t *testing.T) {
	p := write(t, "acme", sample)

	cfg, err := Load(p)
	require.NoError(t, err)

	_, err = cfg.Resolve("nope", "billing")
	require.ErrorIs(t, err, ErrUnknownEnvironment)
	assert.Contains(t, err.Error(), "prod", "the error should list the configured environments")

	_, err = cfg.Resolve("prod", "nope")
	require.ErrorIs(t, err, ErrUnknownSchema)
	assert.Contains(t, err.Error(), "billing")
}

func TestIncompleteConfigurationIsRejectedBeforeDialing(t *testing.T) {
	p := write(t, "acme", `
default_env: prod
environments:
  prod:
    user: u
schemas:
  billing: {}
`)

	cfg, err := Load(p)
	require.NoError(t, err)

	_, err = cfg.Resolve("", "billing")
	require.ErrorIs(t, err, ErrIncomplete)
}

func TestMissingDefaultEnvIsAnActionableError(t *testing.T) {
	p := write(t, "acme", `
environments:
  prod: {host: h, user: u}
  staging: {host: h2, user: u}
schemas:
  billing: {}
`)

	cfg, err := Load(p)
	require.NoError(t, err)

	_, err = cfg.Resolve("", "billing")
	require.ErrorIs(t, err, ErrUnknownEnvironment)
	assert.Contains(t, err.Error(), "--env")
}

func TestProfilesListsOnlyDirectoriesWithAConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SVIDOQ_HOME", home)

	require.NoError(t, os.MkdirAll(filepath.Join(home, "acme"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, "acme", "config.yaml"), []byte("environments: {}"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "empty"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, "stray.txt"), []byte("x"), 0o600))

	names, err := Profiles()
	require.NoError(t, err)
	assert.Equal(t, []string{"acme"}, names)
}

func TestSchemaNamesUnionsEnvironmentOverrides(t *testing.T) {
	p := write(t, "acme", `
default_env: prod
environments:
  prod:
    host: h
    user: u
    schemas:
      prod_only: {}
schemas:
  billing: {}
`)

	cfg, err := Load(p)
	require.NoError(t, err)

	names, err := cfg.SchemaNames("prod")
	require.NoError(t, err)
	assert.Equal(t, []string{"billing", "prod_only"}, names)
}

func TestNoProfileIsNotAPathTraversal(t *testing.T) {
	_, err := Dir("")
	require.ErrorIs(t, err, ErrNoProfile)
}

// A profile name comes from --config or SVIDOQ_CONFIG, which a prompt can
// steer. It must name a directory under SVIDOQ_HOME and nothing else, or a
// planted config.yaml elsewhere would run its password_command.
func TestProfileNameCannotLeaveHome(t *testing.T) {
	t.Setenv("SVIDOQ_HOME", t.TempDir())

	for _, name := range []string{"..", ".", "../other", "a/b", "/etc", `a\b`, "a b", "~"} {
		_, err := Dir(name)
		assert.Error(t, err, "Dir(%q) must be refused", name)

		_, err = Load(name)
		assert.Error(t, err, "Load(%q) must be refused", name)
	}

	for _, name := range []string{"acme", "acme-prod", "acme_2", "acme.eu"} {
		_, err := Dir(name)
		assert.NoError(t, err, "Dir(%q)", name)
	}
}

// A config writable by others is a command anyone could rewrite.
func TestLoadRefusesAConfigWritableByOthers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix mode bits")
	}

	name := write(t, "acme", sample)
	path, err := Path(name)
	require.NoError(t, err)

	for _, mode := range []os.FileMode{0o620, 0o602, 0o666} {
		require.NoError(t, os.Chmod(path, mode))

		_, err := Load(name)
		require.Error(t, err, "mode %04o", mode)
		assert.Contains(t, err.Error(), "writable by others")
	}

	for _, mode := range []os.FileMode{0o600, 0o644} {
		require.NoError(t, os.Chmod(path, mode))

		_, err := Load(name)
		assert.NoError(t, err, "mode %04o", mode)
	}

	// Whoever may write the profile directory or Home may swap the file.
	for _, dir := range []string{filepath.Dir(path), filepath.Dir(filepath.Dir(path))} {
		require.NoError(t, os.Chmod(dir, 0o777))

		_, err := Load(name)
		require.Error(t, err, "%s at 0777", dir)
		assert.Contains(t, err.Error(), "writable by others")

		require.NoError(t, os.Chmod(dir, 0o755))
	}

	_, err = Load(name)
	assert.NoError(t, err, "directories at 0755")
}

func TestMaxTimeoutDefaultsAndNeverUndercutsTimeout(t *testing.T) {
	cfg, err := Load(write(t, "acme", `
default_env: prod
environments:
  prod:
    host: db.internal
    user: readonly
    password: x
  slow:
    host: db.internal
    user: readonly
    password: x
    timeout: 10m
  capped:
    host: db.internal
    user: readonly
    password: x
    max_timeout: 1m
schemas:
  billing: {}
`))
	require.NoError(t, err)

	for env, want := range map[string]time.Duration{
		"prod":   DefaultMaxTimeout,
		"slow":   10 * time.Minute,
		"capped": time.Minute,
	} {
		tgt, err := cfg.Resolve(env, "billing")
		require.NoError(t, err)
		assert.Equal(t, want, tgt.MaxTimeout, env)
	}
}

const discovering = `
default_env: dev
environments:
  dev:
    host: db-dev.internal
    user: readonly
    password: devpw
    discover: true
  prod:
    host: db-prod.internal
    user: readonly
    password: s3cret
schemas:
  billing:
    description: "invoices"
  analytics:
    database: analytics_rollup
`

// The point of discover: a database created after the config was written is
// reachable by name, with nothing to edit.
func TestDiscoverResolvesAnUnlistedDatabase(t *testing.T) {
	p := write(t, "acme", discovering)

	cfg, err := Load(p)
	require.NoError(t, err)

	assert.True(t, cfg.Discovers("dev"))
	assert.False(t, cfg.Discovers("prod"))

	target, err := cfg.Resolve("dev", "created-tomorrow")
	require.NoError(t, err)
	assert.Equal(t, "readonly:devpw@tcp(db-dev.internal:3306)/created-tomorrow?parseTime=true", target.DSN)
	assert.Empty(t, target.Description)

	listed, err := cfg.Resolve("dev", "billing")
	require.NoError(t, err)
	assert.Equal(t, "invoices", listed.Description, "a listed schema keeps its description under discover")

	_, err = cfg.Resolve("prod", "created-tomorrow")
	require.ErrorIs(t, err, ErrUnknownSchema, "discover is per environment, not per profile")
}

// A discovered name lands in the DSN path; anything that could end the path
// and append driver parameters must never be dialed.
func TestDiscoverRefusesNamesThatAreNotPlainDatabaseNames(t *testing.T) {
	p := write(t, "acme", discovering)

	cfg, err := Load(p)
	require.NoError(t, err)

	for _, name := range []string{
		"",
		"x?allowAllFiles=true",
		"x&multiStatements=true",
		"a/b",
		"a b",
		"a)b",
		"a.b",
		strings.Repeat("a", 65),
	} {
		_, err := cfg.Resolve("dev", name)
		require.ErrorIs(t, err, ErrUnknownSchema, "%q must be refused", name)
	}
}

func TestWithDiscoveredMergesWithoutDuplicatesOrSystemSchemas(t *testing.T) {
	p := write(t, "acme", discovering)

	cfg, err := Load(p)
	require.NoError(t, err)

	names, err := cfg.WithDiscovered("dev", []string{
		"billing",          // configured by name
		"analytics_rollup", // configured through database:
		"order-events",
		"information_schema", "mysql", "performance_schema", "sys",
		"we?ird",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"analytics", "billing", "order-events"}, names)
}

func TestServerTargetSelectsNoDatabase(t *testing.T) {
	p := write(t, "acme", discovering)

	cfg, err := Load(p)
	require.NoError(t, err)

	target, err := cfg.ServerTarget("dev")
	require.NoError(t, err)
	assert.Equal(t, "readonly:devpw@tcp(db-dev.internal:3306)/?parseTime=true", target.DSN)
	assert.Equal(t, "readonly@tcp(db-dev.internal:3306)/?parseTime=true", target.Display)
}

const withSSH = `
default_env: dev
environments:
  dev:
    host: 127.0.0.1
    user: readonly
    password: pw
    ssh:
      host: bastion.internal
      user: tunnel
      key: ~/.ssh/id_ed25519
  other:
    host: db.internal
    user: readonly
    ssh:
      host: bastion.internal
      port: 2222
      user: tunnel
      known_hosts: /etc/ssh/ssh_known_hosts
schemas:
  billing: {}
  raw:
    url: "readonly:pw@tcp(127.0.0.1:3306)/raw"
`

func TestSSHBlockAppliesDefaultsAndKeepsTheDatabaseAddressRemote(t *testing.T) {
	cfg, err := Load(write(t, "acme", withSSH))
	require.NoError(t, err)

	target, err := cfg.Resolve("", "billing")
	require.NoError(t, err)

	require.NotNil(t, target.SSH)
	assert.Equal(t, SSH{Host: "bastion.internal", Port: 22, User: "tunnel", Key: "~/.ssh/id_ed25519", KnownHosts: "~/.ssh/known_hosts"}, *target.SSH)
	assert.Equal(t, "readonly:pw@tcp(127.0.0.1:3306)/billing?parseTime=true", target.DSN,
		"host and port are the database as seen from the ssh host")
	assert.Equal(t, "readonly@tcp(127.0.0.1:3306)/billing?parseTime=true via ssh tunnel@bastion.internal:22", target.Display)

	other, err := cfg.Resolve("other", "billing")
	require.NoError(t, err)
	assert.Equal(t, 2222, other.SSH.Port)
	assert.Equal(t, "/etc/ssh/ssh_known_hosts", other.SSH.KnownHosts)
}

func TestSSHBlockCarriesURLSchemasAndServerTargets(t *testing.T) {
	cfg, err := Load(write(t, "acme", withSSH))
	require.NoError(t, err)

	raw, err := cfg.Resolve("", "raw")
	require.NoError(t, err)
	require.NotNil(t, raw.SSH, "a url: schema is reached through the same hop")
	assert.Equal(t, "readonly:***@tcp(127.0.0.1:3306)/raw via ssh tunnel@bastion.internal:22", raw.Display)

	server, err := cfg.ServerTarget("")
	require.NoError(t, err)
	require.NotNil(t, server.SSH, "discovery goes through the hop too")
}

func TestNoSSHBlockMeansADirectConnection(t *testing.T) {
	cfg, err := Load(write(t, "acme", sample))
	require.NoError(t, err)

	target, err := cfg.Resolve("", "billing")
	require.NoError(t, err)
	assert.Nil(t, target.SSH)
	assert.NotContains(t, target.Display, "via ssh")
}

func TestIncompleteSSHBlockIsRejectedBeforeDialing(t *testing.T) {
	for name, block := range map[string]string{
		"no host":  "ssh: {user: tunnel}",
		"no user":  "ssh: {host: bastion.internal}",
		"bad port": "ssh: {host: bastion.internal, user: tunnel, port: 70000}",
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(write(t, "acme", "environments:\n  dev:\n    host: 127.0.0.1\n    user: u\n    "+block+"\nschemas:\n  billing: {}\n"))
			require.NoError(t, err)

			_, err = cfg.Resolve("dev", "billing")
			require.ErrorIs(t, err, ErrIncomplete)
			assert.Contains(t, err.Error(), "ssh")
		})
	}
}
