package main

import (
	"bufio"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/majorcontext/ward/internal/mirror"
	"github.com/majorcontext/ward/internal/server"
)

// pipeListener serves in-memory connections, which a synctest bubble can wait on and advance the clock for.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l pipeListener) Close() error   { close(l.done); return nil }
func (l pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestServerCutsOffAConnectionThatHoldsResourcesWithoutWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, request string
		idle          time.Duration
		want          string
	}{
		{"a hook body that stalls", "POST /v1/hooks/motte HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nx", 0, "400"},
		{"a header past the limit", "GET /health HTTP/1.1\r\nHost: x\r\nX-Pad: " + strings.Repeat("a", 200<<10) + "\r\n\r\n", 0, "431"},
		{"an idle connection", "GET /health HTTP/1.1\r\nHost: x\r\n\r\n", 10 * time.Minute, "closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := newHTTPServer(t.Context(), server.New(server.Deps{Engine: &mirror.Engine{}}))
				ln := pipeListener{make(chan net.Conn), make(chan struct{})}
				go srv.Serve(ln)
				client, peer := net.Pipe()
				t.Cleanup(func() { _ = client.Close(); _ = srv.Close(); time.Sleep(time.Second) })
				ln.conns <- peer
				go client.Write([]byte(tc.request))
				r := bufio.NewReader(client)
				_ = client.SetReadDeadline(time.Now().Add(time.Minute))
				resp, err := http.ReadResponse(r, nil)
				if err != nil {
					t.Fatalf("no answer within a minute: %v", err)
				}
				got := resp.Status[:3]
				if tc.idle > 0 {
					_ = client.SetReadDeadline(time.Now().Add(tc.idle))
					if _, err := r.ReadByte(); err == nil || !strings.Contains(err.Error(), "EOF") {
						got = "open"
					} else {
						got = "closed"
					}
				}
				if got != tc.want {
					t.Errorf("got %s, want %s", got, tc.want)
				}
			})
		})
	}
}
