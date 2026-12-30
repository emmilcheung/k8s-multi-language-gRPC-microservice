// Package migrations provides a golang-migrate runner for attendance-service.
// It embeds all SQL migration files and applies them at service startup.
package migrations

import (
	"embed"
	"errors"
	"fmt"
	"os"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres" // postgres driver
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"go.uber.org/zap"
)

//go:embed *.sql
var sqlFiles embed.FS

// Run applies all pending up migrations against the given database URL.
// It is idempotent: already-applied migrations are skipped.
// A database that is clean at a version newer than every embedded migration, as
// after a rollback to an older release, is left as it is and is not an error.
// Returns an error if any migration fails; ErrNoChange is treated as success.
func Run(databaseURL string, log *zap.Logger) error {
	src, err := iofs.New(sqlFiles, ".")
	if err != nil {
		return fmt.Errorf("migrations: create iofs source: %w", err)
	}

	return run(src, databaseURL, log)
}

func run(src source.Driver, databaseURL string, log *zap.Logger) error {
	m, err := migrate.NewWithSourceInstance("iofs", src, databaseURL)
	if err != nil {
		return fmt.Errorf("migrations: create migrator: %w", err)
	}
	defer func() {
		srcErr, dbErr := m.Close()
		if srcErr != nil {
			log.Warn("migrations: source close error", zap.Error(srcErr))
		}
		if dbErr != nil {
			log.Warn("migrations: db close error", zap.Error(dbErr))
		}
	}()

	if err := m.Up(); err != nil {
		if err == migrate.ErrNoChange {
			log.Info("migrations: no new migrations to apply")
			return nil
		}
		// Up reports os.ErrNotExist when there is no file for the database's
		// version. It is checked after Up, not before, because a newer pod can
		// migrate the database while this one waits for the migration lock.
		if errors.Is(err, os.ErrNotExist) {
			if version, latest, ok := aheadOf(m, src); ok {
				log.Warn("migrations: database is newer than this binary, leaving it unchanged",
					zap.Uint("databaseVersion", version),
					zap.Uint("latestKnownVersion", latest),
				)
				return nil
			}
		}
		return fmt.Errorf("migrations: up: %w", err)
	}

	version, dirty, err := m.Version()
	if err != nil {
		log.Warn("migrations: could not read version after apply", zap.Error(err))
	} else {
		log.Info("migrations: applied successfully",
			zap.Uint("version", version),
			zap.Bool("dirty", dirty),
		)
	}

	return nil
}

// aheadOf reports whether the database is clean at a version above the newest
// migration in src. A missing file at or below that version does not count.
func aheadOf(m *migrate.Migrate, src source.Driver) (version, latest uint, ok bool) {
	version, dirty, err := m.Version()
	if err != nil || dirty {
		return 0, 0, false
	}

	latest, err = src.First()
	for err == nil {
		var next uint
		if next, err = src.Next(latest); err == nil {
			latest = next
		}
	}
	if !errors.Is(err, os.ErrNotExist) {
		return 0, 0, false
	}

	return version, latest, version > latest
}
