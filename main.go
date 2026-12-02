package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

type Config struct {
	Addr       string
	Domain     string
	ACMEEmail  string
	ACMEDir    string
	BaseURL    string
	DataDir    string
	MaxSize    int64
	MaxText    int64
	Quota      int64
	RatePerMin int
	Burst      int
	TrustProxy bool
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
	fs.StringVar(&cfg.Addr, "addr", cfg.Addr, "listen address when -domain is not set")
	fs.StringVar(&cfg.Domain, "domain", cfg.Domain, "public hostname; enables automatic https via let's encrypt")
	fs.StringVar(&cfg.ACMEEmail, "acme-email", cfg.ACMEEmail, "contact email for the acme account (optional)")
	fs.StringVar(&cfg.ACMEDir, "acme-cache", cfg.ACMEDir, "certificate cache dir (default <data>/acme)")
	fs.StringVar(&cfg.BaseURL, "base-url", cfg.BaseURL, "public base url for generated links (default: from request)")
	fs.StringVar(&cfg.DataDir, "data", cfg.DataDir, "storage directory")
	fs.Int64Var(&cfg.MaxSize, "max-size", cfg.MaxSize, "max upload size in bytes")
	fs.Int64Var(&cfg.MaxText, "max-text", cfg.MaxText, "max paste size in bytes")
	fs.Int64Var(&cfg.Quota, "quota", cfg.Quota, "total blob storage budget in bytes")
	fs.IntVar(&cfg.RatePerMin, "rate", cfg.RatePerMin, "requests per minute per ip")
	fs.IntVar(&cfg.Burst, "burst", cfg.Burst, "token bucket size per ip")
	fs.BoolVar(&cfg.TrustProxy, "trust-proxy", cfg.TrustProxy, "honour x-forwarded-for and x-forwarded-proto")
}

func main() {
	cfg := defaultConfig()
	bindFlags(flag.CommandLine, &cfg)
	flag.Parse()

	if cfg.ACMEDir == "" {
		cfg.ACMEDir = filepath.Join(cfg.DataDir, "acme")
	}

	st, err := OpenStore(cfg.DataDir, cfg.Quota)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go st.Janitor(ctx)

	srv := &http.Server{
		Handler:           NewServer(&cfg, st).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: it would cut off large downloads. Uploads are
		// bounded by MaxBytesReader instead.
	}

	errCh := make(chan error, 2)

	if cfg.Domain != "" {
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(cfg.Domain),
			Email:      cfg.ACMEEmail,
			Cache:      autocert.DirCache(cfg.ACMEDir),
		}

		// :80 answers the acme http-01 challenge and redirects everything else.
		go func() {
			log.Printf("http on :80 (acme + redirect)")
			errCh <- http.ListenAndServe(":80", m.HTTPHandler(redirectHTTPS(cfg.Domain)))
		}()

		srv.Addr = ":443"
		srv.TLSConfig = &tls.Config{
			GetCertificate: m.GetCertificate,
			MinVersion:     tls.VersionTLS12,
			NextProtos:     []string{"h2", "http/1.1", acme.ALPNProto},
		}
		go func() {
			log.Printf("https on :443 for %s", cfg.Domain)
			errCh <- srv.ListenAndServeTLS("", "")
		}()
	} else {
		srv.Addr = cfg.Addr
		go func() {
			log.Printf("listening on %s", cfg.Addr)
			errCh <- srv.ListenAndServe()
		}()
	}

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("serve: %v", err)
			stop()
		}
	case <-ctx.Done():
	}

	log.Printf("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
}

func redirectHTTPS(domain string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, ok := strings.Cut(host, ":"); ok {
			host = h
		}
		if host != domain {
			host = domain
		}
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusMovedPermanently)
	})
}
