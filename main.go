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

type Config struct {
	Addr       string
	DataDir    string
	MaxSize    int64
	MaxText    int64
	Quota      int64
	RatePerMin int
	Burst      int
}

func defaultConfig() Config {
	return Config{
		Addr:       ":8080",
		DataDir:    "./data",
		MaxSize:    100 << 20,
		MaxText:    1 << 20,
		Quota:      20 << 30,
		RatePerMin: 120,
		Burst:      30,
	}
}

func bindFlags(fs *flag.FlagSet, cfg *Config) {
	fs.StringVar(&cfg.Addr, "addr", cfg.Addr, "listen address")
	fs.StringVar(&cfg.DataDir, "data", cfg.DataDir, "storage directory")
	fs.Int64Var(&cfg.MaxSize, "max-size", cfg.MaxSize, "max upload size in bytes")
	fs.Int64Var(&cfg.MaxText, "max-text", cfg.MaxText, "max paste size in bytes")
	fs.Int64Var(&cfg.Quota, "quota", cfg.Quota, "total blob storage budget in bytes")
	fs.IntVar(&cfg.RatePerMin, "rate", cfg.RatePerMin, "requests per minute per ip")
	fs.IntVar(&cfg.Burst, "burst", cfg.Burst, "token bucket size per ip")
}

func main() {
	cfg := defaultConfig()
	bindFlags(flag.CommandLine, &cfg)
	flag.Parse()

	st, err := OpenStore(cfg.DataDir, cfg.Quota)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go st.Janitor(ctx)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           NewServer(&cfg, st).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("listening on %s", cfg.Addr)
	log.Fatal(srv.ListenAndServe())
}
