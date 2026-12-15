// Command mock-ota serves the otasim OTA target.
//
//	go run ./examples/mock-ota -addr 127.0.0.1:8088          # buggy firmware
//	go run ./examples/mock-ota -addr 127.0.0.1:8088 -fixed   # all seeded bugs fixed
package main

import (
	"flag"
	"log"
	"net/http"

	"github.com/pogodyne-systems/rattle/examples/mock-ota/otasim"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8088", "listen address")
	fixed := flag.Bool("fixed", false, "serve firmware with the seeded bugs fixed")
	flag.Parse()
	log.Printf("mock-ota listening on %s (fixed=%v)", *addr, *fixed)
	log.Fatal(http.ListenAndServe(*addr, otasim.New(*fixed).Handler()))
}
