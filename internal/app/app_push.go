package app

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/webpush"
)

// The Fridolin app's notifications (docs/APP.md, "Notifications"): an
// empty Web Push to every browser that subscribed, when a run asks the
// owner something the Questions tab shows. The VAPID key and the
// subscriptions are kept in core/app-push.json.

// appPushFile is core/app-push.json.
type appPushFile struct {
	Key           string                 `json:"key"`
	Subscriptions []webpush.Subscription `json:"subscriptions"`
}

const (
	// maxAppDevices bounds the subscriptions kept: the oldest goes first.
	maxAppDevices = 10
	// appPushSubject is whom a push service may contact about the pushes
	// (RFC 8292: an https: or mailto: URI; Apple refuses localhost). The
	// config holds no public https origin of the app, so a neutral one.
	appPushSubject = "https://example.com"
	// appPushTTL is how long a push service keeps a push for a device
	// that is offline.
	appPushTTL = 24 * time.Hour
)

// appPushClient sends the pushes.
var appPushClient = &http.Client{Timeout: 20 * time.Second}

func (b *App) appPushPath() string { return b.cfgs.Boot().Layout().AppPush() }

// loadAppPush reads core/app-push.json, with a new key when it has none.
// b.appPush is held.
func (b *App) loadAppPush() (appPushFile, *ecdsa.PrivateKey, error) {
	var f appPushFile
	data, err := os.ReadFile(b.appPushPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return f, nil, err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &f); err != nil {
			return f, nil, err
		}
	}
	if f.Key != "" {
		k, err := webpush.ParseKey(f.Key)
		return f, k, err
	}
	k, err := webpush.NewKey()
	if err != nil {
		return f, nil, err
	}
	if f.Key, err = webpush.MarshalKey(k); err != nil {
		return f, nil, err
	}
	return f, k, b.saveAppPush(f)
}

// saveAppPush writes f. b.appPush is held.
func (b *App) saveAppPush(f appPushFile) error {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(b.cfgs.Boot().Layout().Core(), 0o700); err != nil {
		return err
	}
	return fsx.WriteFileAtomic(b.appPushPath(), data, 0o600, false)
}

// appPushKey answers GET /api/app/push.
func (b *App) appPushKey(context.Context) (httpapi.AppPush, error) {
	b.appPush.Lock()
	defer b.appPush.Unlock()
	f, k, err := b.loadAppPush()
	if err != nil {
		return httpapi.AppPush{}, err
	}
	pub, err := webpush.PublicKey(k)
	return httpapi.AppPush{PublicKey: pub, Devices: len(f.Subscriptions)}, err
}

// appSubscribe answers POST /api/app/push: a browser's subscription, kept
// in place of one with the same endpoint.
func (b *App) appSubscribe(_ context.Context, sub webpush.Subscription) error {
	if err := sub.Check(); err != nil {
		return apperr.New(apperr.Invalid, err.Error())
	}
	b.appPush.Lock()
	defer b.appPush.Unlock()
	f, _, err := b.loadAppPush()
	if err != nil {
		return err
	}
	f.Subscriptions = slices.DeleteFunc(f.Subscriptions, func(s webpush.Subscription) bool { return s.Endpoint == sub.Endpoint })
	f.Subscriptions = append(f.Subscriptions, sub)
	if n := len(f.Subscriptions); n > maxAppDevices {
		f.Subscriptions = f.Subscriptions[n-maxAppDevices:]
	}
	return b.saveAppPush(f)
}

// notifyApp pushes to every subscribed browser, and drops the
// subscriptions their push services no longer have. A failure is logged:
// WhatsApp still has the question.
func (b *App) notifyApp() {
	b.appPush.Lock()
	defer b.appPush.Unlock()
	// Nothing subscribed, nothing to do: and no key made or file written
	// for a bridge whose owner never opened the app.
	if _, err := os.Stat(b.appPushPath()); err != nil {
		return
	}
	f, k, err := b.loadAppPush()
	if err != nil {
		log.Printf("app push: %v", err)
		return
	}
	if len(f.Subscriptions) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	kept := f.Subscriptions[:0:0]
	for _, s := range f.Subscriptions {
		err := webpush.Send(ctx, cmp.Or(b.hooks.appPush, appPushClient), k, s, appPushSubject, appPushTTL, time.Now())
		if errors.Is(err, webpush.ErrGone) {
			continue
		}
		if err != nil {
			log.Printf("app push: %v", err)
		}
		kept = append(kept, s)
	}
	if len(kept) != len(f.Subscriptions) {
		f.Subscriptions = kept
		if err := b.saveAppPush(f); err != nil {
			log.Printf("app push: %v", err)
		}
	}
}
