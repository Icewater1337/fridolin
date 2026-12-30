package httpapi

import (
	"context"
	"net/http"
)

// DiskCleanRequest is the body of POST /api/disk/clean.
type DiskCleanRequest struct {
	// All deletes every cache that can be made again, not only what
	// nobody used for a day.
	All bool `json:"all"`
	// DryRun true only reports, whatever disk.dry_run says.
	DryRun bool `json:"dry_run"`
}

// DiskAPI serves the disk watch: the disks of the core and its nodes with
// their free space and level, and a cleanup now (docs/DISK.md).
type DiskAPI struct {
	Status func(context.Context) (any, error)
	Clean  func(ctx context.Context, all, dryRun bool) (any, error)
}

// Register adds the watch's routes.
func (a *DiskAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/disk", func(w http.ResponseWriter, r *http.Request) {
		out, err := a.Status(r.Context())
		if err != nil {
			writeResult(w, nil, err)
			return
		}
		WriteJSONIfChanged(w, r, out)
	})
	mux.HandleFunc("POST /api/disk/clean", func(w http.ResponseWriter, r *http.Request) {
		var req DiskCleanRequest
		if err := DecodeOptionalJSON(r, &req); err != nil {
			WriteErr(w, http.StatusBadRequest, err.Error())
			return
		}
		out, err := a.Clean(r.Context(), req.All, req.DryRun)
		writeResult(w, out, err)
	})
}
