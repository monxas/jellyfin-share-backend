package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

type DB struct {
	*sqlx.DB
	dsn string
}

func New(ctx context.Context, dsn string) (*DB, error) {
	connector, err := pq.NewConnector(dsn)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection configuration")
	}

	pool := sqlx.NewDb(sql.OpenDB(connector), "postgres")
	pool.SetMaxOpenConns(25)
	pool.SetMaxIdleConns(5)
	db := &DB{DB: pool, dsn: dsn}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := waitForPostgres(ctx, db.Probe); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func (db *DB) RunMigrationsFromPath(ctx context.Context, path string) error {
	// The migration driver performs a Ping without context. Use a dedicated
	// connection whose socket is closed on cancellation, including its handshake.
	// Do not retry migrations: interruption must fail this startup, not repeat DDL.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	connector, err := pq.NewConnector(db.dsn)
	if err != nil {
		return errors.New("invalid PostgreSQL migration configuration")
	}
	connector.Dialer(&probeDialer{ctx: ctx})
	migrationDB := sql.OpenDB(connector)
	defer migrationDB.Close()
	driver, err := postgres.WithInstance(migrationDB, &postgres.Config{})
	if err != nil {
		return fmt.Errorf("failed to create migration driver: %w", err)
	}

	m, err := migrate.NewWithDatabaseInstance("file://"+path, "postgres", driver)
	if err != nil {
		return fmt.Errorf("failed to create migrate instance: %w", err)
	}

	defer m.Close()
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return fmt.Errorf("failed to run migrations: %w", err)
	}

	log.Println("Database migrations completed successfully")
	return nil
}

func (db *DB) Close() error {
	return db.DB.Close()
}
