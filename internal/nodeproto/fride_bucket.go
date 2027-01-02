package nodeproto

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A FrIDE keeps work apart in buckets, each with its own repositories,
// logins and, when it is walled, its own small virtual machine. Its owner
// opens a bucket to the companion in FrIDE; the node declares those, and a
// fride call names one in FrideOn.Instance as "@work": no instance's name
// has an "@". Approving fride covers them, as FrIDE's own tasks can do
// more on the machine than a bucket's.

// FrideBucketMark begins a bucket's name in FrideOn.Instance.
const FrideBucketMark = "@"

// FrideBucket is a bucket that is open to the companion.
type FrideBucket struct {
	ID string `json:"id"`
	// State is FrIDE's word: asleep, starting, awake, stopping or failed.
	State string `json:"state,omitempty"`
	// Walled says it runs in a virtual machine of its own; one that is not
	// only sorts.
	Walled bool     `json:"walled,omitempty"`
	Repos  []string `json:"repos,omitempty"`
}

var (
	frideBucketID    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)
	frideBucketState = regexp.MustCompile(`^[a-z]{0,20}$`)
)

// maxFrideBuckets bounds a declaration.
const maxFrideBuckets = 64

// FrideBucketOn is how a fride call and its thread name bucket id.
func FrideBucketOn(id string) string { return FrideBucketMark + id }

// FrideBucketOf is the bucket that instance names, "" when it names none.
func FrideBucketOf(instance string) (id string, ok bool) {
	if id, ok = strings.CutPrefix(instance, FrideBucketMark); !ok {
		return "", false
	}
	return id, true
}

// CheckFrideBucketID reports whether id may name a bucket.
func CheckFrideBucketID(id string) error {
	if !frideBucketID.MatchString(id) {
		return fmt.Errorf("a bucket's name is a lower-case letter, then up to 23 lower-case letters, digits and dashes: %q", id)
	}
	return nil
}

// check reports what is wrong with the declared bucket.
func (b FrideBucket) check() error {
	if err := CheckFrideBucketID(b.ID); err != nil {
		return err
	}
	if !frideBucketState.MatchString(b.State) {
		return fmt.Errorf("bucket %s: state %q", b.ID, b.State)
	}
	return checkFrideRepos(b.Repos)
}

// checkFrideRepos bounds the names of repositories a node declares.
func checkFrideRepos(repos []string) error {
	if len(repos) > maxFrideRepos {
		return fmt.Errorf("at most %d repositories", maxFrideRepos)
	}
	for _, r := range repos {
		if r == "" || len(r) > maxFrideRepoLen || !utf8.ValidString(r) || strings.ContainsFunc(r, unicode.IsControl) {
			return fmt.Errorf("repository name %q", r)
		}
	}
	return nil
}

// Bucket is the bucket id that FrIDE declares open, nil for none.
func (f *FrideCap) Bucket(id string) *FrideBucket {
	if f == nil {
		return nil
	}
	for i := range f.Buckets {
		if f.Buckets[i].ID == id {
			return &f.Buckets[i]
		}
	}
	return nil
}

// Clone is a copy that shares nothing with f.
func (f *FrideCap) Clone() *FrideCap {
	if f == nil {
		return nil
	}
	c := *f
	c.Repos = append([]string(nil), f.Repos...)
	c.Buckets = nil
	for _, b := range f.Buckets {
		b.Repos = append([]string(nil), b.Repos...)
		c.Buckets = append(c.Buckets, b)
	}
	return &c
}
