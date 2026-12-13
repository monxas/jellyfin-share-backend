package database

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lib/pq"
)

func TestTransientPostgresError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		transient bool
	}{
		{"starting", &pq.Error{Code: "57P03"}, true},
		{"shutdown", &pq.Error{Code: "57P01"}, true},
		{"refused", syscall.ECONNREFUSED, true},
		{"reset", syscall.ECONNRESET, true},
		{"temporary capacity", &pq.Error{Code: "53300"}, true},
		{"route recovering", syscall.EHOSTUNREACH, true},
		{"network recovering", syscall.ENETUNREACH, true},
		{"eof", io.EOF, true},
		{"dns not yet registered", &net.DNSError{IsNotFound: true}, true},
		{"password", &pq.Error{Code: "28P01"}, false},
		{"database missing", &pq.Error{Code: "3D000"}, false},
		{"permissions", &pq.Error{Code: "42501"}, false},
		{"configuration", errors.New("bad option"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := transientPostgresError(tc.err); got != tc.transient {
				t.Fatalf("got %v, want %v", got, tc.transient)
			}
		})
	}
}

func TestWaitRetriesOnlyTransientFailures(t *testing.T) {
	calls := 0
	err := waitForPostgres(context.Background(), func(context.Context) error {
		calls++
		if calls == 1 {
			return &pq.Error{Code: "57P03"}
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	for _, code := range []pq.ErrorCode{"28P01", "3D000"} {
		calls = 0
		err = waitForPostgres(context.Background(), func(context.Context) error {
			calls++
			return &pq.Error{Code: code, Message: "postgres://private-user:private-password@private-host/private-db"}
		})
		if err == nil || calls != 1 || strings.Contains(err.Error(), "private-") {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	}
}

func TestWaitCancellationDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	start := time.Now()
	timer := time.AfterFunc(20*time.Millisecond, cancel)
	defer timer.Stop()
	err := waitForPostgres(ctx, func(context.Context) error { calls++; return syscall.ECONNREFUSED })
	if !errors.Is(err, context.Canceled) || calls != 1 || time.Since(start) > time.Second {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestProbeBoundsSilentPostgresHandshake(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan struct{})
	defer close(done)
	accepted := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		<-done
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	db := &DB{dsn: "postgres://synthetic:synthetic@" + listener.Addr().String() + "/synthetic?sslmode=disable&connect_timeout=90"}
	if err := db.Probe(ctx); err == nil {
		t.Fatal("silent server must not be ready")
	}
	if time.Since(start) > time.Second {
		t.Fatal("probe exceeded deadline")
	}
	select {
	case <-accepted:
	default:
		t.Fatal("handshake was not exercised")
	}
}

// The migrator opens a new connection after the initial probe. Its context-less
// Ping must be bounded too, including a peer that accepts TCP and stays silent.
func TestMigrationConnectionCancellation(t *testing.T) {
	for _, cancelEarly := range []bool{false, true} {
		t.Run(map[bool]string{false: "deadline", true: "cancel"}[cancelEarly], func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan struct{})
			defer close(done)
			accepted := make(chan struct{})
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				close(accepted)
				<-done
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			if cancelEarly {
				go func() {
					select {
					case <-accepted:
						cancel()
					case <-done:
					}
				}()
			}
			db := &DB{dsn: "postgres://synthetic:synthetic@" + listener.Addr().String() + "/synthetic?sslmode=disable&connect_timeout=90"}
			start := time.Now()
			if err := db.RunMigrationsFromPath(ctx, "not-reached"); err == nil {
				t.Fatal("silent migration connection must fail")
			}
			if time.Since(start) > time.Second {
				t.Fatal("migration connection ignored cancellation")
			}
			select {
			case <-accepted:
			default:
				t.Fatal("migration handshake was not exercised")
			}
		})
	}
}

// The migration driver can dial with a background context. Cancel an in-flight
// connection before a socket is available for the handshake deadline to close.
func TestMigrationDialCancellation(t *testing.T) {
	lifetime, cancel := context.WithCancel(context.Background())
	defer cancel()
	dialer := &probeDialer{ctx: lifetime}
	dialer.ControlContext = func(ctx context.Context, _, _ string, _ syscall.RawConn) error {
		cancel()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
			return errors.New("dial ignored cancellation")
		}
	}
	_, err := dialer.DialContext(context.Background(), "tcp4", "127.0.0.1:1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected a cancelled dial, got %v", err)
	}
}
