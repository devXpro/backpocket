// Command pagedev serves Backpocket's page against a fake API on 127.0.0.1,
// for work on the page and for screenshots. It is a development tool only:
// it is not part of the router binary and never talks to a router.
//
//	go run ./cmd/pagedev                      # http://127.0.0.1:9192, password "demo"
//	go run ./cmd/pagedev -update downloading  # start in another update state
//
// The page is read from disk on every request, so an edit shows on reload.
// While it runs, GET /dev/update?state=S[&percent=N] switches the update state
// (idle, checking, available, downloading, installing, failed, rolled_back,
// needs_setup) and GET /dev/limits?state=S[&reason=R] the speed limits' state.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9192", "where to listen (keep it on loopback)")
	page := flag.String("page", "internal/daemon/index.html", "the page to serve, read on every request")
	update := flag.String("update", "available", "the update state at start: "+fmt.Sprint(updateStates))
	password := flag.String("password", "demo", "the fake router's admin password")
	hookLeft := flag.Bool("hook-left", false, "Remove answers hook_left, as with an unusual rc.local")
	flag.Parse()

	if _, err := os.Stat(*page); err != nil {
		log.Fatalf("%v: run pagedev from the repository's root or pass -page", err)
	}
	f := newFake(*password, *hookLeft, time.Now)
	if err := f.setUpdate(*update, -1); err != nil {
		log.Fatal(err)
	}
	log.Printf("Backpocket page against a fake API: http://%s (password %q)", *addr, *password)
	srv := &http.Server{Addr: *addr, Handler: f.handler(*page, log.Default()), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
