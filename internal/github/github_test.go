package github

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"
)

func testKey(t *testing.T) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

func TestNewParsesURL(t *testing.T) {
	key := testKey(t)
	c, err := New("https://github.com/my-org", "Iv23x", 1, key)
	if err != nil || c.api != "https://api.github.com" || c.owner != "my-org" || c.repo != "" {
		t.Fatalf("org: %+v %v", c, err)
	}
	c, err = New("https://ghe.example.com/team/app/", "1", 1, key)
	if err != nil || c.api != "https://ghe.example.com/api/v3" || c.owner != "team" || c.repo != "app" {
		t.Fatalf("ghes repo: %+v %v", c, err)
	}
	if _, err := New("https://github.com/", "1", 1, key); err == nil {
		t.Fatal("want error for URL without org")
	}
}

func TestAllIn(t *testing.T) {
	have := map[string]bool{"self-hosted": true, "linux": true, "arm64": true}
	for labels, want := range map[string]bool{
		"self-hosted,Linux,ARM64": true,
		"self-hosted":             true,
		"self-hosted,linux,x64":   false,
		"ubuntu-latest":           false,
	} {
		if got := allIn(strings.Split(labels, ","), have); got != want {
			t.Errorf("allIn(%s) = %v, want %v", labels, got, want)
		}
	}
}
