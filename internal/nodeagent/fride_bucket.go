package nodeagent

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// The buckets of the node's own FrIDE that its owner opened to the
// companion (FrIDE's docs/COMPANION.md, "Buckets"). FrIDE checks that each
// call is for an open one and only for what the core began there; the
// agent passes on the calls a bucket takes and no others.

// frideBucketMethods are the calls a bucket takes.
var frideBucketMethods = []string{
	nodeproto.MethodFrideTask, nodeproto.MethodFrideStatus, nodeproto.MethodFrideReply,
	nodeproto.MethodFrideTaskInfo, nodeproto.MethodFrideClose, nodeproto.MethodFrideDelete,
}

// frideBucketCall refuses a call that no bucket takes.
func frideBucketCall(id, method string) *nodeproto.Error {
	if err := nodeproto.CheckFrideBucketID(id); err != nil {
		return nodeproto.Errorf(nodeproto.CodeBadRequest, "%v", err)
	}
	if !slices.Contains(frideBucketMethods, method) {
		return nodeproto.Errorf(nodeproto.CodeUnsupported, "%s: a bucket's work stays in it, as files too", method)
	}
	return nil
}

// frideBuckets asks FrIDE which buckets are open. One whose declaration
// would not pass is left out alone.
func (a *Agent) frideBuckets(ctx context.Context, cfg *FrideConfig, token string) ([]nodeproto.FrideBucket, error) {
	ctx, cancel := context.WithTimeout(ctx, frideProbeTimeout)
	defer cancel()
	var got struct {
		Buckets []nodeproto.FrideBucket `json:"buckets"`
	}
	if err := a.nativeConn(cfg, token).do(ctx, http.MethodGet, "/api/companion/buckets", nil, &got); err != nil {
		return nil, err
	}
	var out []nodeproto.FrideBucket
	for _, b := range got.Buckets {
		one := nodeproto.FrideCap{URL: cfg.URL, Buckets: append(slices.Clone(out), b)}
		if err := one.Check(); err != nil {
			a.logf("node: leaving out a bucket of FrIDE's: %v", err)
			continue
		}
		out = one.Buckets
	}
	return out, nil
}

// sameBuckets reports whether two declarations of buckets are the same.
func sameBuckets(a, b []nodeproto.FrideBucket) bool {
	return slices.EqualFunc(a, b, func(x, y nodeproto.FrideBucket) bool {
		return x.ID == y.ID && x.State == y.State && x.Walled == y.Walled && slices.Equal(x.Repos, y.Repos)
	})
}

// frideAsleep is FrIDE's answer that the bucket sleeps, nil for another
// failure.
func frideAsleep(err error) *nodeproto.Error {
	if fe, ok := errors.AsType[*FrideError](err); ok && fe.Status == http.StatusConflict {
		return nodeproto.Errorf(nodeproto.CodeAsleep, "%s", fe.Message)
	}
	return nil
}
