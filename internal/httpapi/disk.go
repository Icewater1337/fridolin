package httpapi

import (
	"context"
	"net/http"
)

// DiskAPI serves the disk watch: the disks of the core and its nodes with
// their free space and level (docs/DISK.md).
type DiskAPI struct {
	Status func(context.Context) (any, error)
}

// Register adds the watch's route.
func (a *DiskAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/disk", func(w http.ResponseWriter, r *http.Request) {
		out, err := a.Status(r.Context())
		if err != nil {
			writeResult(w, nil, err)
			return
		}
		WriteJSONIfChanged(w, r, out)
	})
}
