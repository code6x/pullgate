package telegram

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestCertificateThatIsNotTrusted: the error says so, and shows neither the
// token nor a raw line of the certificate, which the server chooses.
func TestCertificateThatIsNotTrusted(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"a\nfake line\x1b[2J123:made-up"}}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(http.NotFoundHandler())
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	s.StartTLS()
	defer s.Close()
	err = New(strings.Replace(s.URL, "127.0.0.1", "localhost", 1), "123:made-up").DeleteWebhook(t.Context())
	if !errors.Is(err, ErrCertificate) || strings.ContainsAny(err.Error(), "\n\x1b") || strings.Contains(err.Error(), "123:made-up") {
		t.Fatalf("got %q", err)
	}
}
