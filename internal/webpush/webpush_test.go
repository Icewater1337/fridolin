package webpush

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCheckTakesOnlyPushServices(t *testing.T) {
	t.Parallel()
	for endpoint, ok := range map[string]bool{
		"https://fcm.googleapis.com/fcm/send/abc":                 true,
		"https://web.push.apple.com/QGx":                          true,
		"https://updates.push.services.mozilla.com/wpush/v2/gAAA": true,
		"https://wns2-db5p.notify.windows.com/w/?token=x":         true,
		"http://fcm.googleapis.com/fcm/send/abc":                  false,
		"https://evil.example.com/fcm.googleapis.com":             false,
		"https://fcm.googleapis.com.evil.example.com/x":           false,
		"https://user@fcm.googleapis.com/x":                       false, // personal-data:ignore (a URL with a user)
		"https://fcm.googleapis.com:8443/x":                       false,
		"https://127.0.0.1/x":                                     false,
		"":                                                        false,
	} {
		if err := (Subscription{Endpoint: endpoint}).Check(); (err == nil) != ok {
			t.Errorf("Check(%q) = %v, want ok %v", endpoint, err, ok)
		}
	}
}

func TestKeyRoundTripsAndItsPublicKeyIsThePoint(t *testing.T) {
	t.Parallel()
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	s, err := MarshalKey(k)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseKey(s)
	if err != nil || !back.Equal(k) {
		t.Fatalf("ParseKey: %v", err)
	}
	pub, err := PublicKey(k)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := b64.DecodeString(pub)
	if err != nil || len(raw) != 65 || raw[0] != 4 {
		t.Fatalf("public key %q: %d bytes, %v", pub, len(raw), err)
	}
	if _, err := ParseKey("bm90IGEga2V5"); err == nil {
		t.Error("ParseKey took garbage")
	}
}

// verify checks jwt's ES256 signature with the public key pub.
func verify(t *testing.T, jwt, pub string) map[string]any {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", jwt)
	}
	raw, _ := b64.DecodeString(pub)
	p, err := ecdh.P256().NewPublicKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	x, y := new(big.Int).SetBytes(p.Bytes()[1:33]), new(big.Int).SetBytes(p.Bytes()[33:])
	sig, _ := b64.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	key := ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
	if len(sig) != 64 || !ecdsa.Verify(&key, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("the JWT's signature does not verify")
	}
	body, _ := b64.DecodeString(parts[1])
	var claims map[string]any
	if err := json.Unmarshal(body, &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestSendPushesNothingSignedForThePushService(t *testing.T) {
	t.Parallel()
	k, _ := NewKey()
	pub, _ := PublicKey(k)
	var got *http.Request
	status := http.StatusCreated
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		if r.ContentLength != 0 {
			t.Errorf("the push carries %d bytes", r.ContentLength)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	now := time.Unix(1_800_000_000, 0)
	sub := Subscription{Endpoint: srv.URL + "/push/abc"}
	if err := Send(context.Background(), srv.Client(), k, sub, "https://example.com", time.Hour, now); err != nil {
		t.Fatal(err)
	}
	auth := got.Header.Get("Authorization")
	jwt, rest, ok := strings.Cut(strings.TrimPrefix(auth, "vapid t="), ", k=")
	if !ok || rest != pub {
		t.Fatalf("Authorization: %q", auth)
	}
	claims := verify(t, jwt, pub)
	if claims["aud"] != srv.URL || claims["sub"] != "https://example.com" || claims["exp"] != float64(now.Add(12*time.Hour).Unix()) {
		t.Errorf("claims: %v", claims)
	}
	if got.Header.Get("TTL") != "3600" || got.Header.Get("Urgency") != "high" {
		t.Errorf("headers: %v", got.Header)
	}
	status = http.StatusGone
	if err := Send(context.Background(), srv.Client(), k, sub, "https://example.com", time.Hour, now); !errors.Is(err, ErrGone) {
		t.Errorf("410: %v, want ErrGone", err)
	}
	status = http.StatusTooManyRequests
	if err := Send(context.Background(), srv.Client(), k, sub, "https://example.com", time.Hour, now); err == nil || errors.Is(err, ErrGone) {
		t.Errorf("429: %v", err)
	}
}
