package gitident

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// CheckTimeout bounds a check when the caller's context has no deadline.
const CheckTimeout = 15 * time.Second

// api asks GitLab's API for path (GET <base_url>/api/v4, with
// PRIVATE-TOKEN) and returns at most limit bytes of the answer. It follows
// no redirect: a 3xx is an answer like any other, so the token never goes
// on to another host. A nil client is a plain one.
func api(ctx context.Context, client *http.Client, c Connection, path string, limit int64) ([]byte, error) {
	if c.Token == "" || c.BaseURL == "" {
		return nil, errors.New("no GitLab connection: set one on the dashboard's Integrations page")
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, CheckTimeout)
		defer cancel()
	}
	hc := &http.Client{}
	if client != nil {
		cp := *client
		hc = &cp
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v4"+path, nil)
	if err != nil {
		return nil, fmt.Errorf("GitLab's address: %v", err)
	}
	req.Header.Set("PRIVATE-TOKEN", c.Token)
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("GitLab at %s did not answer in time", c.Host())
		}
		return nil, fmt.Errorf("GitLab at %s does not answer: %s", c.Host(), scrub(err.Error(), c.Token))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, errors.New("GitLab says the token is wrong or expired (401)")
	case resp.StatusCode == http.StatusForbidden:
		return nil, errors.New("GitLab refused the token (403): it needs the read_user or api scope")
	case resp.StatusCode/100 == 3:
		return nil, fmt.Errorf("GitLab at %s answered with a redirect (%d): check the address", c.Host(), resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GitLab at %s answered %d", c.Host(), resp.StatusCode)
	}
	return body, nil
}

// Check asks GitLab who the token is and returns the username.
func Check(ctx context.Context, client *http.Client, c Connection) (string, error) {
	body, err := api(ctx, client, c, "/user", 64<<10)
	if err != nil {
		return "", err
	}
	var u struct {
		Username string `json:"username"`
	}
	if err := json.Unmarshal(body, &u); err != nil || u.Username == "" {
		return "", fmt.Errorf("GitLab at %s answered, but not as GitLab's API does: check the address", c.Host())
	}
	return u.Username, nil
}

// scrub takes the token out of an error text, should anything have
// echoed it.
func scrub(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "[token]")
}

// Project is a project the connection's token can push to.
type Project struct {
	// Path is the project with its groups: group/name.
	Path string `json:"path_with_namespace"`
	// URL is what git clones over https.
	URL string `json:"http_url_to_repo"`
}

// projectPages is how many pages of 100 Projects reads.
const projectPages = 3

// Projects are the projects of the token's user, those that changed last
// first.
func Projects(ctx context.Context, client *http.Client, c Connection) ([]Project, error) {
	var out []Project
	for page := 1; page <= projectPages; page++ {
		body, err := api(ctx, client, c, fmt.Sprintf("/projects?membership=true&simple=true&archived=false&min_access_level=30&order_by=last_activity_at&per_page=100&page=%d", page), 8<<20)
		if err != nil {
			return nil, err
		}
		var got []Project
		if err := json.Unmarshal(body, &got); err != nil {
			return nil, fmt.Errorf("GitLab at %s answered, but not as GitLab's API does: check the address", c.Host())
		}
		out = append(out, got...)
		if len(got) < 100 {
			break
		}
	}
	return out, nil
}
