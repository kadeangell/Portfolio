package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"charm.land/ssh"
	"charm.land/wish/v2"
	gossh "golang.org/x/crypto/ssh"
)

const guestUser = "guest@kadeangell.com"

var (
	vimBin   string
	bwrapBin string
)

// findTools locates vim (resolving symlinks like /etc/alternatives) and bwrap.
func findTools(vimOverride string) {
	if p, err := exec.LookPath("bwrap"); err == nil {
		bwrapBin = p
	}
	v := vimOverride
	if v == "" {
		if p, err := exec.LookPath("vim"); err == nil {
			v = p
		}
	}
	if v != "" {
		if r, err := filepath.EvalSymlinks(v); err == nil {
			vimBin = r
		}
	}
	if vimBin == "" || bwrapBin == "" {
		log.Printf("vim sandbox unavailable (vim=%q bwrap=%q)", vimBin, bwrapBin)
	}
}

func main() {
	addr := flag.String("addr", ":2222", "listen address")
	hostKey := flag.String("host-key", "host_key_ed25519", "host key path (created if missing)")
	api := flag.String("api", "https://www.kadeangell.com", "site origin whose /api/fs stores files ('' = in-memory only)")
	maxSessions := flag.Int("max-sessions", 20, "maximum concurrent sessions")
	httpAddr := flag.String("http-addr", "", "if set, serve a 301 redirect to www.kadeangell.com on this address")
	tlsAddr := flag.String("tls-addr", "", "if set, serve the web handler over HTTPS on this address with an automatic Let's Encrypt certificate")
	tlsHost := flag.String("tls-host", "kadeangell.com", "hostname to obtain the certificate for")
	tlsDir := flag.String("tls-dir", "certs", "directory where certificates are stored")
	vimFlag := flag.String("vim", "", "path to the vim binary (default: first vim on PATH)")
	flag.Parse()
	findTools(*vimFlag)

	sem := make(chan struct{}, *maxSessions)
	if *httpAddr != "" {
		go serveRedirect(*httpAddr)
	}
	if *tlsAddr != "" {
		go serveTLS(*tlsAddr, *tlsHost, *tlsDir)
	}

	srv, err := wish.NewServer(
		wish.WithAddress(*addr),
		wish.WithHostKeyPath(*hostKey),
		// Open to everyone: no password or key required. Everyone is the guest.
		wish.WithPublicKeyAuth(func(ssh.Context, ssh.PublicKey) bool { return true }),
		wish.WithPasswordAuth(func(ssh.Context, string) bool { return true }),
		wish.WithKeyboardInteractiveAuth(func(ssh.Context, gossh.KeyboardInteractiveChallenge) bool { return true }),
		wish.WithIdleTimeout(10*time.Minute),
		wish.WithMaxTimeout(2*time.Hour),
		wish.WithMiddleware(func(next ssh.Handler) ssh.Handler {
			return func(sess ssh.Session) {
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
					handle(sess, *api)
				default:
					sess.Write([]byte("Too many people are connected right now. Try again in a minute.\r\n"))
					sess.Close()
				}
			}
		}),
	)
	if err != nil {
		log.Fatal(err)
	}

	done := make(chan os.Signal, 1)
	signal.Notify(done, os.Interrupt, syscall.SIGTERM)
	go func() {
		log.Printf("listening on %s", *addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, ssh.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			log.Fatal(err)
		}
	}()
	<-done
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
}

// Resizer tracks the terminal size and notifies whoever is currently running
// full-screen (vim or the shop) when it changes.
type Resizer struct {
	mu   sync.Mutex
	w, h int
	cb   func(w, h int)
}

func (r *Resizer) get() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.w, r.h
}

func (r *Resizer) set(cb func(w, h int)) {
	r.mu.Lock()
	r.cb = cb
	r.mu.Unlock()
}

func (r *Resizer) update(w, h int) {
	r.mu.Lock()
	r.w, r.h = w, h
	cb := r.cb
	r.mu.Unlock()
	if cb != nil {
		cb(w, h)
	}
}

func handle(sess ssh.Session, api string) {
	defer sess.Close()
	pty, winCh, isPty := sess.Pty()
	if !isPty {
		sess.Write([]byte("This site needs a terminal. Run: ssh -t " + sess.User() + "@kadeangell.com\n"))
		return
	}
	fs, err := NewFS(api, guestUser)
	if err != nil {
		log.Printf("fs: %v", err)
		return
	}
	rz := &Resizer{w: max(pty.Window.Width, 20), h: max(pty.Window.Height, 10)}
	go func() {
		for w := range winCh {
			rz.update(max(w.Width, 20), max(w.Height, 10))
		}
	}()
	// One reader owns the session's input; whatever is in the foreground
	// (the shell, vim, the shop) takes chunks from this channel.
	in := make(chan []byte)
	go func() {
		defer close(in)
		buf := make([]byte, 4096)
		for {
			n, err := sess.Read(buf)
			if n > 0 {
				in <- append([]byte(nil), buf[:n]...)
			}
			if err != nil {
				return
			}
		}
	}()
	newShell(sess, in, rz, pty.Term, sess.Environ(), fs).Run()
}

//go:embed content/curl.txt
var curlText string

// isCLI reports whether the User-Agent is a command-line HTTP client.
func isCLI(ua string) bool {
	ua = strings.ToLower(ua)
	for _, c := range []string{"curl/", "wget/", "httpie/", "xh/", "libcurl"} {
		if strings.Contains(ua, c) {
			return true
		}
	}
	return false
}

// webHandler is what the apex domain serves: command-line clients get a short
// plain-text message, browsers get a permanent redirect to the website.
func webHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isCLI(r.UserAgent()) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			if r.Method != http.MethodHead {
				io.WriteString(w, curlText)
			}
			return
		}
		http.Redirect(w, r, "https://www.kadeangell.com"+r.URL.RequestURI(), http.StatusMovedPermanently)
	})
}

// serveRedirect serves webHandler on addr. Used when the apex domain points here.
func serveRedirect(addr string) {
	if err := http.ListenAndServe(addr, webHandler()); err != nil {
		log.Printf("web server: %v", err)
	}
}
