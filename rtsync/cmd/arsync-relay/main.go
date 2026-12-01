// Command arsync-relay is the end-to-end encrypted mailbox between the two
// laptops. It stores and forwards ciphertext only; see package relay.
//
//	arsync-relay -listen 127.0.0.1:47900 -data /data -config /config/stores.json
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/huenique/ar-sync/rtsync/relay"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:47900", "address")
	data := flag.String("data", "/data", "ciphertext directory")
	cfg := flag.String("config", "/config/stores.json", "stores file (store id -> node -> sha256(token))")
	ttl := flag.Duration("ttl", 14*24*time.Hour, "delete unacknowledged segments older than this")
	flag.Parse()
	lg := log.New(os.Stderr, "", log.LstdFlags|log.LUTC)
	s, err := relay.NewServer(relay.Options{Dir: *data, ConfigPath: *cfg, TTL: *ttl, Log: lg})
	if err != nil {
		lg.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := s.Run(ctx, *listen); err != nil {
		lg.Fatal(err)
	}
}
