// Command fakes serves, for the end-to-end test, everything outside the
// cluster that the phases talk to: the fake database providers under /db/
// and the fake Farther Shore API under /platform/.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/farther-shore/kubernetes-environments/test/fakedb"
	"github.com/farther-shore/kubernetes-environments/test/fakeplatform"
)

func main() {
	addr := flag.String("addr", ":8080", "address to listen on")
	neonToken := flag.String("neon-token", "neon-token", "token the fake Neon API accepts")
	supabaseToken := flag.String("supabase-token", "supabase-token", "token the fake Supabase API accepts")
	flag.Parse()

	mux := http.NewServeMux()
	mux.Handle("/db/", http.StripPrefix("/db", fakedb.New(fakedb.Options{NeonToken: *neonToken, SupabaseToken: *supabaseToken})))
	mux.Handle("/platform/", http.StripPrefix("/platform", fakeplatform.New()))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })

	server := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("fakes listening on %s", *addr)
	log.Fatal(server.ListenAndServe())
}
