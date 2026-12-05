package main

import (
	"context"
	"crypto/tls"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/caddyserver/certmagic"
)

// The apex's HTTPS is terminated here rather than by Fly's proxy, because
// Go's crypto/tls negotiates the X25519MLKEM768 post-quantum hybrid key
// exchange and the proxy only offers classical X25519.

// webTLSConfig wraps a certificate source in the TLS settings for the web
// handler. It leaves CurvePreferences unset on purpose: Go's defaults include
// X25519MLKEM768, and pinning a list would silently drop it.
func webTLSConfig(base *tls.Config) *tls.Config {
	c := base.Clone()
	c.MinVersion = tls.VersionTLS12
	c.NextProtos = append([]string{"h2", "http/1.1"}, c.NextProtos...)
	return c
}

// serveTLS obtains and renews a Let's Encrypt certificate for host (ECDSA
// P-384, via TLS-ALPN-01 on the same listener, so only this port is needed)
// and serves webHandler over HTTPS on addr. Certificates persist in dir.
func serveTLS(addr, host, dir string) {
	var cfg *certmagic.Config
	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return cfg, nil },
	})
	cfg = certmagic.New(cache, certmagic.Config{
		Storage:   &certmagic.FileStorage{Path: dir},
		KeySource: certmagic.StandardKeyGenerator{KeyType: certmagic.P384},
	})
	cfg.Issuers = []certmagic.Issuer{certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{
		CA:                      certmagic.LetsEncryptProductionCA,
		Agreed:                  true,
		DisableHTTPChallenge:    true,
		DisableTLSALPNChallenge: false,
		// The solver's own listener can't bind 443 as a non-root user. The
		// challenge itself arrives on 443 -> 8443 and is answered by the TLS
		// server below (cfg.TLSConfig), so this port is only a placeholder.
		AltTLSALPNPort: 8444,
	})}
	// Only ever answer for the one hostname; unknown SNI never triggers issuance.
	cfg.OnDemand = nil

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := cfg.ManageSync(ctx, []string{host}); err != nil {
			log.Printf("tls: obtaining certificate for %s: %v (will keep retrying in the background)", host, err)
			if err := cfg.ManageAsync(context.Background(), []string{host}); err != nil {
				log.Printf("tls: %v", err)
			}
		}
	}()

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("tls listen: %v", err)
		return
	}
	srv := &http.Server{
		Handler:           webHandler(),
		TLSConfig:         webTLSConfig(cfg.TLSConfig()),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := srv.ServeTLS(ln, "", ""); err != nil {
		log.Printf("tls server: %v", err)
	}
}
