// adm-relay routes the phone link's envelopes between the manager and the
// Android agent and keeps them while the receiver is offline. Runs on a VPS
// behind a TLS reverse proxy at wss://<host>/adm/relay, or with --cert/--key.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/relay"
)

func env(name, def string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return def
}

func envFloat(name, def string) float64 {
	f, err := strconv.ParseFloat(env(name, def), 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "adm-relay: %s: not a number\n", name)
		os.Exit(2)
	}
	return f
}

func main() {
	fs := flag.NewFlagSet("adm-relay", flag.ExitOnError)
	host := fs.String("host", env("ADM_RELAY_HOST", "127.0.0.1"), "listen address (default 127.0.0.1, behind a TLS proxy)")
	port := fs.Int("port", int(envFloat("ADM_RELAY_PORT", "7340")), "")
	db := fs.String("db", env("ADM_RELAY_DB", "adm-relay.db"), "mailbox (SQLite)")
	ttlDays := fs.Float64("ttl-days", envFloat("ADM_RELAY_TTL_DAYS", "7"), "undelivered mail is dropped after this")
	maxMB := fs.Float64("max-mb", envFloat("ADM_RELAY_MAX_MB", "50"), "per-mailbox size cap")
	maxMsgs := fs.Int64("max-messages", int64(envFloat("ADM_RELAY_MAX_MESSAGES", "10000")), "per-mailbox message cap")
	token := fs.String("token", env("ADM_RELAY_TOKEN", ""), "shared secret clients must send; empty = any paired key may connect")
	cert := fs.String("cert", env("ADM_RELAY_CERT", ""), "TLS certificate")
	key := fs.String("key", env("ADM_RELAY_KEY", ""), "TLS key")
	_ = fs.Parse(os.Args[1:])
	log.SetFlags(log.LstdFlags)

	mb, err := relay.OpenMailbox(*db)
	if err != nil {
		log.Fatalf("ERROR %s: %v", *db, err)
	}
	r := relay.New(mb, relay.Settings{TTL: time.Duration(*ttlDays * 86400 * float64(time.Second)),
		MaxBytes: int64(*maxMB * 1024 * 1024), MaxMessages: *maxMsgs, Token: *token})
	srv := &http.Server{Addr: net.JoinHostPort(*host, strconv.Itoa(*port)), Handler: r.Handler(), ReadHeaderTimeout: 15 * time.Second}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-stop
		r.Shutdown()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	if *cert != "" {
		k := *key
		if k == "" {
			k = *cert
		}
		err = srv.ListenAndServeTLS(*cert, k)
	} else {
		err = srv.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("ERROR %v", err)
	}
}
