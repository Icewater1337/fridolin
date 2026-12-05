package httpapi

import (
	"net/http"

	"github.com/Icewater1337/fridolin/internal/selfheal"
)

// SelfHealAPI serves the self-heal watcher's log: the mode it is in and
// the newest failures and repair attempts.
type SelfHealAPI struct {
	Mode   func() string
	Recent func(limit int) ([]selfheal.Record, error)
}

// Register adds GET /api/selfheal.
func (a *SelfHealAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/selfheal", func(w http.ResponseWriter, r *http.Request) {
		recs, err := a.Recent(200)
		if err != nil {
			writeResult(w, nil, err)
			return
		}
		if recs == nil {
			recs = []selfheal.Record{}
		}
		WriteJSONIfChanged(w, r, map[string]any{"mode": a.Mode(), "records": recs})
	})
}
