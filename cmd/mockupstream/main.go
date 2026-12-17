// Command mockupstream runs the programmable fault-injecting upstream used by
// the docker compose demo.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

func main() {
	listen := flag.String("listen", ":8000", "listen address")
	flag.Parse()
	s := mockupstream.New()
	srv := &http.Server{Addr: *listen, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("mockupstream listening on %s", *listen)
	log.Fatal(srv.ListenAndServe())
}
