package httpapi

import (
	"net/http"
	"time"
)

// Which repositories the owner let the core hand to which nodes
// (docs/NODES.md, "Repositories and nodes"): GET /api/nodes/repo-approvals
// lists them, POST /api/nodes/repo-approvals/revoke forgets one, so that
// the next hand-over asks again. A yes is only ever given in WhatsApp.

// RepoApproval is one (repository, node) pair.
type RepoApproval struct {
	Repo string `json:"repo"`
	Node string `json:"node"`
	// NodeName is the node's name when it was asked about.
	NodeName string `json:"node_name,omitempty"`
	// State is approved, denied or pending.
	State string    `json:"state"`
	By    string    `json:"by,omitempty"`
	At    time.Time `json:"at"`
}

// RepoApprovalsResponse is GET /api/nodes/repo-approvals.
type RepoApprovalsResponse struct {
	Pairs []RepoApproval `json:"pairs"`
}

// RepoApprovals answers GET /api/nodes/repo-approvals.
func (a *NodesAPI) RepoApprovals(w http.ResponseWriter, r *http.Request) {
	pairs := a.ListRepoApprovals()
	if pairs == nil {
		pairs = []RepoApproval{}
	}
	WriteJSONIfChanged(w, r, RepoApprovalsResponse{Pairs: pairs})
}

// RevokeRepoApproval answers POST /api/nodes/repo-approvals/revoke:
// {"repo": "...", "node": "id or name"}.
func (a *NodesAPI) RevokeRepoApproval(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Repo string `json:"repo"`
		Node string `json:"node"`
	}
	if err := DecodeJSON(r, &req); err != nil {
		WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Repo == "" || req.Node == "" {
		WriteErr(w, http.StatusBadRequest, "repo and node are required")
		return
	}
	id := req.Node
	if n, err := a.Nodes().FindNode(req.Node); err == nil {
		id = n.ID
	}
	if err := a.RevokeRepoPair(req.Repo, id); err != nil {
		WriteErr(w, http.StatusNotFound, err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}
