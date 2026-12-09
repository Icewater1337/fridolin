// Package webpush sends Web Push messages (RFC 8030) without a payload,
// signed with VAPID (RFC 8292), standard library only. An empty push
// carries nothing for the push service (Google's, Apple's, Mozilla's,
// Microsoft's) to read: it only wakes the app's service worker, which
// shows a notification and fetches what is new over the tailnet
// (docs/APP.md, "Notifications").
package webpush

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var b64 = base64.RawURLEncoding

// Subscription is what the browser's PushManager.subscribe answers, as
// its toJSON() writes it. The keys are for a payload, which these pushes
// never carry, and are kept only so that the subscription stays whole.
type Subscription struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// pushHosts are the push services browsers subscribe with, by the end of
// their host name: a subscription elsewhere is refused, so that the bridge
// never posts to an address someone made up.
var pushHosts = []string{
	"fcm.googleapis.com", "push.apple.com", "push.services.mozilla.com", "notify.windows.com",
}

// Check says what is wrong with s, nil when the bridge may push to it:
// an https endpoint of a known push service.
func (s Subscription) Check() error {
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Port() != "" {
		return errors.New("a push subscription's endpoint is an https address")
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range pushHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return nil
		}
	}
	return fmt.Errorf("%s is not a push service this bridge knows", host)
}

// NewKey makes a VAPID key: ECDSA on P-256.
func NewKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// MarshalKey and ParseKey keep a key as base64 of its PKCS #8 form.
func MarshalKey(k *ecdsa.PrivateKey) (string, error) {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	return b64.EncodeToString(der), err
}

// ParseKey reads what MarshalKey wrote.
func ParseKey(s string) (*ecdsa.PrivateKey, error) {
	der, err := b64.DecodeString(s)
	if err != nil {
		return nil, err
	}
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("not a P-256 key")
	}
	return ec, nil
}

// PublicKey is k's public key as PushManager.subscribe takes it
// (applicationServerKey): the uncompressed point, base64url.
func PublicKey(k *ecdsa.PrivateKey) (string, error) {
	pub, err := k.PublicKey.ECDH()
	if err != nil {
		return "", err
	}
	return b64.EncodeToString(pub.Bytes()), nil
}

// token is the VAPID JWT for the push service at aud, valid 12 hours.
func token(k *ecdsa.PrivateKey, aud, subject string, now time.Time) (string, error) {
	claims, err := json.Marshal(map[string]any{"aud": aud, "exp": now.Add(12 * time.Hour).Unix(), "sub": subject})
	if err != nil {
		return "", err
	}
	signed := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + b64.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, k, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signed + "." + b64.EncodeToString(sig), nil
}

// ErrGone is a subscription the push service no longer has (404, 410):
// the browser unsubscribed or the app was removed. Drop it.
var ErrGone = errors.New("the push subscription is gone")

// Send pushes nothing to sub, which wakes its service worker. subject is
// how the push service may reach whoever sends (a mailto: or https:
// address); ttl is how long the service keeps the push for a device that
// is offline. It returns ErrGone for a subscription to drop.
func Send(ctx context.Context, client *http.Client, k *ecdsa.PrivateKey, sub Subscription, subject string, ttl time.Duration, now time.Time) error {
	u, err := url.Parse(sub.Endpoint)
	if err != nil {
		return err
	}
	jwt, err := token(k, u.Scheme+"://"+u.Host, subject, now)
	if err != nil {
		return err
	}
	pub, err := PublicKey(k)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, http.NoBody)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "vapid t="+jwt+", k="+pub)
	req.Header.Set("TTL", fmt.Sprint(int(ttl/time.Second)))
	req.Header.Set("Urgency", "high")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone:
		return ErrGone
	case res.StatusCode >= 300:
		return fmt.Errorf("push service %s answered %s", u.Host, res.Status)
	}
	return nil
}
