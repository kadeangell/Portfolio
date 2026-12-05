package main

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The web TLS config must keep Go's post-quantum hybrid key exchange.
func TestWebTLSNegotiatesMLKEM(t *testing.T) {
	srv := httptest.NewUnstartedServer(webHandler())
	srv.TLS = webTLSConfig(&tls.Config{}) // same wrapper as production
	srv.StartTLS()
	defer srv.Close()

	var got tls.CurveID
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true,
		CurvePreferences:   []tls.CurveID{tls.X25519MLKEM768},
		VerifyConnection: func(cs tls.ConnectionState) error {
			got = cs.CurveID
			return nil
		},
	}}}
	req, _ := http.NewRequest("GET", srv.URL, nil)
	req.Header.Set("User-Agent", "curl/8.0")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if got != tls.X25519MLKEM768 {
		t.Fatalf("negotiated %v, want X25519MLKEM768", got)
	}
}
