package main

import (
	"flag"
	"log"
	"net/http"
	"time"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	data := flag.String("data", "./data", "storage directory")
	maxSize := flag.Int64("max-size", 100<<20, "max upload size in bytes")
	maxText := flag.Int64("max-text", 1<<20, "max paste size in bytes")
	flag.Parse()

	st, err := OpenStore(*data)
	if err != nil {
		log.Fatal(err)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           NewServer(st, *maxText, *maxSize).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("listening on %s", *addr)
	log.Fatal(srv.ListenAndServe())
}
