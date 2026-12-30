package migrations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestRunAgainstPostgres starts the embedded migrations against databases that
// are empty, older, equal and newer. It uses the server at TEST_DATABASE_URL,
// or starts one with Testcontainers, and creates a database for each case.
func TestRunAgainstPostgres(t *testing.T) {
	server := postgresServer(t)
	release := embeddedFiles(t)
	latest := latestIn(t, release)

	// The release after this one: one more migration, the one a rollback leaves behind.
	newer := latest + 1
	nextRelease := withMigration(release, newer, "CREATE TABLE added_by_next_release (id int);")

	t.Run("empty database", func(t *testing.T) {
		url, db := newDatabase(t, server)
		log, warnings := observedLog()

		require.NoError(t, Run(url, log))

		assertVersion(t, db, latest, false)
		assert.Zero(t, warnings.Len())
	})

	t.Run("equal version", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, Run(url, zap.NewNop()))
		before := state(t, db)
		log, warnings := observedLog()

		require.NoError(t, Run(url, log))

		assert.Equal(t, before, state(t, db))
		assert.Zero(t, warnings.Len())
	})

	t.Run("older version", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, runFiles(t, upTo(t, release, latest-1), url, zap.NewNop()))
		assertVersion(t, db, latest-1, false)

		require.NoError(t, Run(url, zap.NewNop()))

		assertVersion(t, db, latest, false)
	})

	t.Run("newer clean version", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, runFiles(t, nextRelease, url, zap.NewNop()))
		before := state(t, db)
		log, warnings := observedLog()

		require.NoError(t, Run(url, log))

		assert.Equal(t, before, state(t, db), "schema and version row must be untouched")
		require.Equal(t, 1, warnings.Len())
		fields := warnings.All()[0].ContextMap()
		assert.EqualValues(t, newer, fields["databaseVersion"])
		assert.EqualValues(t, latest, fields["latestKnownVersion"])
	})

	t.Run("newer dirty version", func(t *testing.T) {
		url, db := newDatabase(t, server)
		failing := withMigration(release, newer, "SELECT 1/0;")
		require.Error(t, runFiles(t, failing, url, zap.NewNop()))
		assertVersion(t, db, newer, true)
		before := state(t, db)
		log, warnings := observedLog()

		err := Run(url, log)

		var dirty migrate.ErrDirty
		require.ErrorAs(t, err, &dirty)
		assert.EqualValues(t, newer, dirty.Version)
		assert.Equal(t, before, state(t, db))
		assert.Zero(t, warnings.Len())
	})

	t.Run("dirty older or equal version", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, Run(url, zap.NewNop()))

		for _, version := range []uint{latest - 1, latest} {
			setVersion(t, db, version, true)

			var dirty migrate.ErrDirty
			require.ErrorAs(t, Run(url, zap.NewNop()), &dirty)
			assertVersion(t, db, version, true)
		}
	})

	t.Run("database turns dirty during the start", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, runFiles(t, nextRelease, url, zap.NewNop()))
		log, warnings := observedLog()
		// The missing file is looked up after the first dirty check, so a
		// newer pod can have started another migration by then.
		src := beforeReadDown{sourceFor(t, release), func() { setVersion(t, db, newer+1, true) }}

		err := run(src, url, log)

		require.ErrorIs(t, err, os.ErrNotExist)
		assert.Zero(t, warnings.Len())
		assertVersion(t, db, newer+1, true)
	})

	t.Run("gap below the newest file", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, runFiles(t, upTo(t, release, latest-1), url, zap.NewNop()))
		before := state(t, db)
		log, warnings := observedLog()

		err := runFiles(t, without(t, release, latest-1), url, log)

		require.ErrorIs(t, err, os.ErrNotExist)
		assert.Equal(t, before, state(t, db))
		assert.Zero(t, warnings.Len())
	})

	t.Run("version below the first file", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, Run(url, zap.NewNop()))
		setVersion(t, db, 0, false)

		require.ErrorIs(t, Run(url, zap.NewNop()), os.ErrNotExist)
		assertVersion(t, db, 0, false)
	})

	t.Run("another error on a newer database", func(t *testing.T) {
		url, _ := newDatabase(t, server)
		require.NoError(t, runFiles(t, nextRelease, url, zap.NewNop()))
		readFailed := errors.New("source read failed")
		log, warnings := observedLog()

		err := run(unreadableVersion{sourceFor(t, release), newer, readFailed}, url, log)

		require.ErrorIs(t, err, readFailed)
		assert.Zero(t, warnings.Len())
	})

	t.Run("unreachable database", func(t *testing.T) {
		err := Run("postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable&connect_timeout=2", zap.NewNop())

		require.Error(t, err)
	})

	// Pods that start together while a CREATE INDEX CONCURRENTLY migration is
	// pending can deadlock with the migration lock. That does not depend on the
	// newer-version rule, so the cases with pending migrations leave those out.
	plain := withoutConcurrentIndexes(release)
	plainLatest := latestIn(t, plain)

	t.Run("several starts at once on an empty database", func(t *testing.T) {
		url, db := newDatabase(t, server)
		pods := []source.Driver{sourceFor(t, plain), sourceFor(t, plain), sourceFor(t, plain)}

		startTogether(t,
			func() error { return run(pods[0], url, zap.NewNop()) },
			func() error { return run(pods[1], url, zap.NewNop()) },
			func() error { return run(pods[2], url, zap.NewNop()) },
		)

		assertVersion(t, db, plainLatest, false)
	})

	t.Run("several starts at once on an equal version", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, Run(url, zap.NewNop()))
		before := state(t, db)

		startTogether(t,
			func() error { return Run(url, zap.NewNop()) },
			func() error { return Run(url, zap.NewNop()) },
			func() error { return Run(url, zap.NewNop()) },
		)

		assert.Equal(t, before, state(t, db))
	})

	t.Run("several starts at once on a newer database", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, runFiles(t, nextRelease, url, zap.NewNop()))
		before := state(t, db)
		log, warnings := observedLog()

		startTogether(t,
			func() error { return Run(url, log) },
			func() error { return Run(url, log) },
			func() error { return Run(url, log) },
		)

		assert.Equal(t, before, state(t, db))
		assert.Equal(t, 3, warnings.Len(), "one warning for each start")
	})

	t.Run("old and new pod at once from the old pod's version", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, Run(url, zap.NewNop()))
		next := sourceFor(t, nextRelease)

		startTogether(t,
			func() error { return Run(url, zap.NewNop()) },
			func() error { return run(next, url, zap.NewNop()) },
		)

		assertVersion(t, db, newer, false)
	})

	t.Run("old and new pod at once from an older version", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, runFiles(t, upTo(t, plain, plainLatest-1), url, zap.NewNop()))
		old := sourceFor(t, plain)
		next := sourceFor(t, withMigration(plain, newer, "CREATE TABLE added_by_next_release (id int);"))

		startTogether(t,
			func() error { return run(old, url, zap.NewNop()) },
			func() error { return run(next, url, zap.NewNop()) },
		)

		assertVersion(t, db, newer, false)
	})

	t.Run("old pod starts while the new pod is migrating", func(t *testing.T) {
		url, db := newDatabase(t, server)
		require.NoError(t, Run(url, zap.NewNop()))
		slow := sourceFor(t, withMigration(release, newer,
			"SELECT pg_sleep(2); CREATE TABLE added_by_next_release (id int);"))
		newPod := make(chan error, 1)
		go func() { newPod <- run(slow, url, zap.NewNop()) }()
		require.Eventually(t, func() bool {
			version, dirty := versionRow(t, db)
			return version == newer && dirty
		}, 10*time.Second, 20*time.Millisecond, "the new pod never started its migration")
		log, warnings := observedLog()

		require.NoError(t, Run(url, log))

		require.NoError(t, <-newPod)
		assertVersion(t, db, newer, false)
		assert.Equal(t, 1, warnings.Len())
	})
}

// unreadableVersion fails to read one version with an error that does not mean
// the file is missing.
type unreadableVersion struct {
	source.Driver
	version uint
	err     error
}

func (u unreadableVersion) ReadUp(version uint) (io.ReadCloser, string, error) {
	if version == u.version {
		return nil, "", u.err
	}
	return u.Driver.ReadUp(version)
}

// beforeReadDown calls hook when a down file is asked for, which Up does last
// when it looks for the database's version.
type beforeReadDown struct {
	source.Driver
	hook func()
}

func (b beforeReadDown) ReadDown(version uint) (io.ReadCloser, string, error) {
	b.hook()
	return b.Driver.ReadDown(version)
}

// postgresServer returns the URL of a PostgreSQL server that may create databases.
func postgresServer(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if server := os.Getenv("TEST_DATABASE_URL"); server != "" {
		return server
	}

	// Without Docker a developer's run skips. In CI it must fail instead.
	if os.Getenv("CI") == "" {
		testcontainers.SkipIfProviderIsNotHealthy(t)
	}

	ctx := context.Background()
	container, err := tcpostgres.Run(ctx, "postgres:16-alpine", tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Terminate(ctx) })

	server, err := container.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	return server
}

var databaseNumber atomic.Int64

func newDatabase(t *testing.T, server string) (string, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, server)
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	name := fmt.Sprintf("migrations_%d_%d", time.Now().UnixNano(), databaseNumber.Add(1))
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		assert.NoError(t, err)
	})

	parsed, err := url.Parse(server)
	require.NoError(t, err)
	parsed.Path = "/" + name
	db, err := pgxpool.New(ctx, parsed.String())
	require.NoError(t, err)
	t.Cleanup(db.Close)
	return parsed.String(), db
}

func embeddedFiles(t *testing.T) fstest.MapFS {
	t.Helper()
	files := fstest.MapFS{}
	names, err := fs.Glob(sqlFiles, "*.sql")
	require.NoError(t, err)
	for _, name := range names {
		body, err := fs.ReadFile(sqlFiles, name)
		require.NoError(t, err)
		files[name] = &fstest.MapFile{Data: body}
	}
	return files
}

func versionOf(t *testing.T, name string) uint {
	t.Helper()
	parsed, err := source.DefaultParse(name)
	require.NoError(t, err)
	return parsed.Version
}

func latestIn(t *testing.T, files fstest.MapFS) uint {
	t.Helper()
	var latest uint
	for name := range files {
		latest = max(latest, versionOf(t, name))
	}
	return latest
}

func upTo(t *testing.T, files fstest.MapFS, last uint) fstest.MapFS {
	t.Helper()
	kept := maps.Clone(files)
	maps.DeleteFunc(kept, func(name string, _ *fstest.MapFile) bool { return versionOf(t, name) > last })
	return kept
}

func without(t *testing.T, files fstest.MapFS, version uint) fstest.MapFS {
	t.Helper()
	kept := maps.Clone(files)
	maps.DeleteFunc(kept, func(name string, _ *fstest.MapFile) bool { return versionOf(t, name) == version })
	return kept
}

func withoutConcurrentIndexes(files fstest.MapFS) fstest.MapFS {
	kept := maps.Clone(files)
	maps.DeleteFunc(kept, func(_ string, file *fstest.MapFile) bool {
		return bytes.Contains(file.Data, []byte("INDEX CONCURRENTLY IF NOT EXISTS"))
	})
	return kept
}

func withMigration(files fstest.MapFS, version uint, up string) fstest.MapFS {
	added := maps.Clone(files)
	added[fmt.Sprintf("%03d_next_release.up.sql", version)] = &fstest.MapFile{Data: []byte(up)}
	return added
}

func sourceFor(t *testing.T, files fstest.MapFS) source.Driver {
	t.Helper()
	src, err := iofs.New(files, ".")
	require.NoError(t, err)
	return src
}

func runFiles(t *testing.T, files fstest.MapFS, url string, log *zap.Logger) error {
	t.Helper()
	return run(sourceFor(t, files), url, log)
}

func startTogether(t *testing.T, pods ...func() error) {
	t.Helper()
	begin := make(chan struct{})
	results := make(chan error, len(pods))
	for _, pod := range pods {
		go func() {
			<-begin
			results <- pod()
		}()
	}
	close(begin)
	for range pods {
		assert.NoError(t, <-results)
	}
}

func observedLog() (*zap.Logger, *observer.ObservedLogs) {
	core, warnings := observer.New(zapcore.WarnLevel)
	return zap.New(core), warnings
}

func versionRow(t *testing.T, db *pgxpool.Pool) (uint, bool) {
	var version int64
	var dirty bool
	err := db.QueryRow(context.Background(), "SELECT version, dirty FROM schema_migrations").Scan(&version, &dirty)
	assert.NoError(t, err)
	return uint(version), dirty
}

func assertVersion(t *testing.T, db *pgxpool.Pool, version uint, dirty bool) {
	t.Helper()
	gotVersion, gotDirty := versionRow(t, db)
	assert.Equal(t, version, gotVersion, "schema version")
	assert.Equal(t, dirty, gotDirty, "dirty flag")
}

func setVersion(t *testing.T, db *pgxpool.Pool, version uint, dirty bool) {
	t.Helper()
	_, err := db.Exec(context.Background(),
		"UPDATE schema_migrations SET version = $1, dirty = $2", int64(version), dirty)
	require.NoError(t, err)
}

// state describes the columns, indexes and version row. The row's xmin changes
// if the row is written again, even with the same values.
func state(t *testing.T, db *pgxpool.Pool) string {
	t.Helper()
	var described string
	err := db.QueryRow(context.Background(), `
		SELECT string_agg(line, E'\n' ORDER BY line) FROM (
			SELECT format('column %s.%s %s', table_name, column_name, data_type) AS line
			FROM information_schema.columns WHERE table_schema = 'public'
			UNION ALL
			SELECT indexdef FROM pg_indexes WHERE schemaname = 'public'
			UNION ALL
			SELECT format('version %s dirty %s xmin %s', version, dirty, xmin) FROM schema_migrations
		) AS lines`).Scan(&described)
	require.NoError(t, err)
	return described
}
