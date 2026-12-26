// Command fakemetadata answers like the metadata server of a VM: it serves the files of a directory as attributes and
// writes each guest attribute into another directory.
package main

import (
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
)

func main() {
	if len(os.Args) != 4 {
		log.Fatal("usage: fakemetadata ADDRESS ATTRIBUTES GUEST_ATTRIBUTES")
	}
	attributes, guest := os.Args[2], os.Args[3]
	mux := http.NewServeMux()
	mux.HandleFunc("GET /computeMetadata/v1/instance/attributes/{name}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(attributes, filepath.Base(r.PathValue("name"))))
	})
	mux.HandleFunc("PUT /computeMetadata/v1/instance/guest-attributes/{namespace}/{name}", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err == nil {
			err = os.WriteFile(filepath.Join(guest, filepath.Base(r.PathValue("name"))), body, 0o600)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	log.Fatal(http.ListenAndServe(os.Args[1], http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "the header Metadata-Flavor is missing", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})))
}
