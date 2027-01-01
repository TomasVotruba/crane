package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestUniqueErrors(t *testing.T) {
	if uniqueErrors(nil) != nil {
		t.Error("want no error")
	}
	err := uniqueErrors(errors.Join(errors.New("no DNS"), errors.New("timeout"), errors.New("no DNS")))
	if err.Error() != "no DNS\ntimeout" {
		t.Errorf("got %q", err)
	}
}

// frozenConn loses everything once frozen, as a connection does after the laptop slept
type frozenConn struct {
	net.Conn
	frozen atomic.Bool
}

func (c *frozenConn) Write(b []byte) (int, error) {
	if c.frozen.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

func TestDropDeadConnections(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.Proto)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	var conns []*frozenConn
	transport := server.Client().Transport.(*http.Transport)
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		conns = append(conns, &frozenConn{Conn: conn})
		return conns[len(conns)-1], nil
	}
	dropDeadConnections(transport, 200*time.Millisecond)

	get := func() (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		resp, err := transport.RoundTrip(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}

	if proto, err := get(); err != nil || proto != "HTTP/2.0" {
		t.Fatalf("got %q, %v", proto, err)
	}
	conns[0].frozen.Store(true)
	get() // may fail, it was sent to the dead connection
	if _, err := get(); err != nil || len(conns) < 2 {
		t.Errorf("want a new connection, got %d connections, %v", len(conns), err)
	}
}
