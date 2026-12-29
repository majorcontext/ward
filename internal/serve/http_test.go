package serve

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.majorcontext.com/motte/signing"
	"go.majorcontext.com/ward/internal/mirror"
	"go.majorcontext.com/ward/internal/server"
	"go.majorcontext.com/ward/internal/token"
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

func caller(t *testing.T, scope token.Scope) (*token.Verifier, string) {
	t.Helper()
	key, err := signing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	// A bubble starts its clock in the year 2000.
	tok, err := token.Signer{Kid: "k", Key: key}.Mint(token.Claims{Scope: scope, Repo: "r", Exp: time.Date(2000, 1, 1, 0, 5, 0, 0, time.UTC).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return token.NewVerifier(token.Key{Kid: "k", Public: key.Public(), Scopes: []token.Scope{scope}}), tok
}

// exchange sends request to a server with the handler h in a bubble, and returns the status and the time that it took.
func exchange(t *testing.T, h http.Handler, request string) (status string, took time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		srv := newHTTPServer(t.Context(), h)
		ln := pipeListener{make(chan net.Conn), make(chan struct{})}
		go srv.Serve(ln)
		client, peer := net.Pipe()
		t.Cleanup(func() { _ = client.Close(); _ = srv.Close(); time.Sleep(time.Second) })
		ln.conns <- peer
		start := time.Now()
		go client.Write([]byte(request))
		_ = client.SetReadDeadline(start.Add(time.Minute))
		resp, err := http.ReadResponse(bufio.NewReader(client), nil)
		if err != nil {
			t.Fatalf("no answer within a minute: %v", err)
		}
		status, took = resp.Status[:3], time.Since(start)
	})
	return status, took
}

type nobody struct{}

func (nobody) Authenticate(*http.Request, string) (token.Claims, error) {
	return token.Claims{}, token.ErrToken
}

func TestLandWithoutACredentialIsRefusedBeforeItsBodyArrives(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		header string
		atOnce bool
	}{
		"no credential":                         {"", true},
		"a credential in Authorization":         {"Authorization: Bearer x\r\n", false},
		"a credential in the header of a proxy": {"X-Identity: x\r\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			h := server.New(server.Deps{Human: nobody{}, HumanHeader: "X-Identity"})
			status, took := exchange(t, h, "POST /v1/lands HTTP/1.1\r\nHost: x\r\n"+tc.header+"Content-Length: 10\r\n\r\nx")
			if status != "401" || (took < time.Second) != tc.atOnce {
				t.Errorf("got %s after %s", status, took)
			}
		})
	}
}

// deadlineWriter ends the body of a request at the read deadline, as a stream of HTTP/2 does.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	body *io.PipeWriter
}

func (w deadlineWriter) SetReadDeadline(at time.Time) error {
	time.AfterFunc(time.Until(at), func() { _ = w.body.CloseWithError(os.ErrDeadlineExceeded) })
	return nil
}

func TestABodyHasADeadlineWhateverItsLengthSays(t *testing.T) {
	t.Parallel()
	for _, length := range []int64{0, -1, 10} {
		synctest.Test(t, func(t *testing.T) {
			body, open := io.Pipe()
			time.AfterFunc(time.Minute, func() { _ = open.Close() })
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/hooks/motte", body)
			r.ContentLength = length
			start, w := time.Now(), httptest.NewRecorder()
			server.New(server.Deps{Engine: &mirror.Engine{}}).ServeHTTP(deadlineWriter{w, open}, r)
			if took := time.Since(start); w.Code != http.StatusBadRequest || took > 15*time.Second {
				t.Errorf("length %d: %d after %s", length, w.Code, took)
			}
		})
	}
}

func TestServerCutsOffAConnectionThatHoldsResourcesWithoutWork(t *testing.T) {
	t.Parallel()
	verifier, tok := caller(t, token.ScopeCheck)
	for _, tc := range []struct {
		name, request string
		idle          time.Duration
		want          string
	}{
		{"a hook body that stalls", "POST /v1/hooks/motte HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nx", 0, "400"},
		{"a header past the limit", "GET /health HTTP/1.1\r\nHost: x\r\nX-Pad: " + strings.Repeat("a", 200<<10) + "\r\n\r\n", 0, "431"},
		{"a result body that stalls", "POST /v1/results HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer " + tok + "\r\nContent-Length: 10\r\n\r\nx", 0, "400"},
		{"a body of a request for the server itself", "OPTIONS * HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nx", 0, "404"},
		{"an idle connection", "GET /health HTTP/1.1\r\nHost: x\r\n\r\n", 10 * time.Minute, "closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := newHTTPServer(t.Context(), server.New(server.Deps{Engine: &mirror.Engine{}, Verifier: verifier}))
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
