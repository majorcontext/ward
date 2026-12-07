package gitbin

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"
)

// bearerProxy forwards the requests of one git run to target and sets a fresh bearer token on each. git can set a header
// only once for a run, and a token that lives for one run outlives its allowed life on a long fetch or push. The secret
// path prefix keeps another local process from using the proxy.
func bearerProxy(target string, token func(context.Context) (string, error)) (base string, stop func(), err error) {
	dst, err := url.Parse(target)
	if err != nil {
		return "", nil, err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", nil, err
	}
	prefix := "/" + hex.EncodeToString(id[:])
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if ca := os.Getenv("GIT_SSL_CAINFO"); ca != "" {
		pem, err := os.ReadFile(ca)
		if err != nil {
			return "", nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return "", nil, errors.New("GIT_SSL_CAINFO holds no certificate")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	rp := &httputil.ReverseProxy{
		Rewrite:       func(r *httputil.ProxyRequest) { r.SetURL(dst) },
		Transport:     tr,
		FlushInterval: -1,
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{ReadHeaderTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			http.NotFound(w, r)
			return
		}
		tok, err := token(r.Context())
		if err != nil {
			http.Error(w, "no token", http.StatusInternalServerError)
			return
		}
		r = r.Clone(r.Context())
		r.URL.Path, r.URL.RawPath = rest, ""
		r.Header.Set("Authorization", "Bearer "+tok)
		rp.ServeHTTP(w, r)
	})}
	go srv.Serve(ln)
	return "http://" + ln.Addr().String() + prefix, func() { srv.Close(); tr.CloseIdleConnections() }, nil
}
