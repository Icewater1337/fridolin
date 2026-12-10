package app

import (
	"net"
	"strings"

	"github.com/Icewater1337/fridolin/internal/httpapi"
)

func (b *App) newDashboardAuth() *httpapi.DashboardAuth {
	return &httpapi.DashboardAuth{
		Sessions:   func() httpapi.DashboardSessionStore { return b.sessions },
		Token:      func() httpapi.DashboardAuthToken { return b.token },
		CookieName: func() string { return b.sessionCookie },
		TailnetURL: b.tailnetDashboardURL,
	}
}

// tailnetDashboardURL is where the dashboard answers on the tailnet, ""
// while the core is not on it (core.tailnet) or has not joined yet.
func (b *App) tailnetDashboardURL() string {
	if st := b.tailnetStatus(); st != nil && st.State == "up" {
		return st.URL
	}
	return ""
}

// tailnetIPLoginURL is the sign-in link at the core's tailnet IPv4 address,
// for browsers whose DNS skips MagicDNS (Android's Private DNS). Only over
// plain HTTP: with TLS the certificate names the MagicDNS name, and port
// 80 redirects to it.
func (b *App) tailnetIPLoginURL(base, code string) string {
	st := b.tailnetStatus()
	if st == nil || !strings.HasPrefix(base, "http://") {
		return ""
	}
	for _, ip := range st.IPs {
		if a := net.ParseIP(ip); a != nil && a.To4() != nil {
			return httpapi.TailnetLoginURL("http://"+ip+"/", code)
		}
	}
	return ""
}
