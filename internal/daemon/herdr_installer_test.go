package daemon

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestFetchHerdrInstaller(t *testing.T) {
	const script = "#!/bin/sh\necho installed\n"
	var plainHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainHits.Add(1)
		w.Write([]byte(script))
	}))
	t.Cleanup(plain.Close)
	mux := http.NewServeMux()
	mux.HandleFunc("/install.sh", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(script)) })
	mux.HandleFunc("/sized", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		w.Write([]byte(strings.Repeat("#", n)))
	})
	mux.HandleFunc("/hops", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		if n == 0 {
			w.Write([]byte(script))
			return
		}
		http.Redirect(w, r, "/hops?n="+strconv.Itoa(n-1), http.StatusFound)
	})
	mux.HandleFunc("/to-http", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL, http.StatusFound)
	})
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())

	for _, tc := range []struct {
		name, path, refused string
		size                int
	}{
		{name: "the script", path: "/install.sh", size: len(script)},
		{name: "five https redirects", path: "/hops?n=5", size: len(script)},
		{name: "a script at the cap", path: "/sized?n=" + strconv.Itoa(herdrInstallerMax), size: herdrInstallerMax},
		{name: "a script over the cap", path: "/sized?n=" + strconv.Itoa(herdrInstallerMax+1), refused: "larger than"},
		{name: "a redirect to http", path: "/to-http", refused: "not https"},
		{name: "six redirects", path: "/hops?n=6", refused: "more than 5 redirects"},
		{name: "an error page", path: "/missing", refused: "404"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := fetchHerdrInstaller(context.Background(), server.URL+tc.path, roots)
			if tc.refused == "" {
				if err != nil || len(got) != tc.size {
					t.Fatalf("%d bytes, %v, want %d", len(got), err, tc.size)
				}
				return
			}
			if err == nil || got != nil || !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("%d bytes, %v, want refused: %s", len(got), err, tc.refused)
			}
		})
	}
	if plainHits.Load() != 0 {
		t.Error("the http server was asked")
	}
	if _, err := fetchHerdrInstaller(context.Background(), server.URL+"/install.sh", x509.NewCertPool()); err == nil {
		t.Error("an untrusted certificate was accepted")
	}
}
