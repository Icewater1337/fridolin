package httpapi

import (
	"net/http"
	"time"
)

// NewServer is the server for the dashboard, /send, /ingest and
// /brain/. Any local program can connect, so none may hold a connection
// for ever: reading a request (headers and a JSON body, which is 1 MiB at
// most) is cut off after 30 seconds and an idle keep-alive connection after
// two minutes. A signed-in upload (the Files page, the app's attachments
// and voice messages) is the exception: its body may take as long as it
// needs while bytes keep arriving, and is cut off after uploadIdle without
// any (CheckWrite). There is no write timeout, because some handlers rightly take
// minutes: a folder picker waits for you, rclone lists versions, a sign-in
// checks back with Google.
func NewServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}
