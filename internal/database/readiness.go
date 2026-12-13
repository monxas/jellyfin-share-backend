package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"syscall"
	"time"

	"github.com/lib/pq"
)

// Probe checks PostgreSQL without borrowing or changing a connection from the
// application pool. lib/pq uses PingContext to request server-side cancellation,
// which cannot interrupt a stalled startup or an unresponsive server by itself.
// Closing this probe's private socket on cancellation bounds both phases.
func (db *DB) Probe(ctx context.Context) error {
	connector, err := pq.NewConnector(db.dsn)
	if err != nil {
		return err
	}
	connector.Dialer(&probeDialer{ctx: ctx})
	probe := sql.OpenDB(connector)
	defer probe.Close()
	return probe.PingContext(ctx)
}

type probeDialer struct {
	net.Dialer
	ctx context.Context
}

func (d *probeDialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(d.ctx, timeout)
	defer cancel()
	return d.DialContext(ctx, network, address)
}

func (d *probeDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if err := d.ctx.Err(); err != nil {
		return nil, err
	}
	// The driver may supply a background context during migration. Bind
	// DNS and TCP setup to the caller's lifetime as well as the driver.
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(d.ctx, cancel)
	defer stop()
	conn, err := d.Dialer.DialContext(dialCtx, network, address)
	if err == nil {
		context.AfterFunc(d.ctx, func() { _ = conn.Close() })
	}
	return conn, err
}

func waitForPostgres(ctx context.Context, ping func(context.Context) error) error {
	for delay := 100 * time.Millisecond; ; delay = min(2*delay, time.Second) {
		if err := ctx.Err(); err != nil {
			return err
		}
		attempt, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := ping(attempt)
		attemptErr := attempt.Err()
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			return nil
		}
		var pgErr *pq.Error
		if errors.As(err, &pgErr) && pgErr.Code.Class() == "28" {
			return errors.New("PostgreSQL authentication rejected")
		}
		if !transientPostgresError(err) && (pgErr != nil || !errors.Is(attemptErr, context.DeadlineExceeded)) {
			// Driver messages can contain connection details and must not be logged.
			return errors.New("non-transient PostgreSQL connection error")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func transientPostgresError(err error) bool {
	var pgErr *pq.Error
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "57P01", "57P02", "57P03", "08001", "08006", "53300":
			return true
		}
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		// A sleeping container's DNS name may not exist until it joins the network.
		return dnsErr.IsNotFound || dnsErr.Timeout() || dnsErr.Temporary()
	}
	var netErr net.Error
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, driver.ErrBadConn) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) ||
		errors.As(err, &netErr) && netErr.Timeout()
}
