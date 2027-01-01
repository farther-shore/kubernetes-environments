// Command fakegit runs the fake Git host as a server, for the end-to-end test.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/farther-shore/kubernetes-environments/test/fakegit"
)

func main() {
	addr := flag.String("addr", ":8080", "address to listen on")
	flag.Parse()
	server := &http.Server{Addr: *addr, Handler: fakegit.New(), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("fake Git host listening on %s", *addr)
	log.Fatal(server.ListenAndServe())
}
