package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	data := flag.String("data", "./data", "storage directory")
	maxSize := flag.Int64("max-size", 100<<20, "max upload size in bytes")
	maxText := flag.Int64("max-text", 1<<20, "max paste size in bytes")
	rate := flag.Int("rate", 120, "requests per minute per ip")
	burst := flag.Int("burst", 30, "token bucket size per ip")
	flag.Parse()

	st, err := OpenStore(*data)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go st.Janitor(ctx)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           NewServer(st, *maxText, *maxSize, *rate, *burst).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("listening on %s", *addr)
	log.Fatal(srv.ListenAndServe())
}
