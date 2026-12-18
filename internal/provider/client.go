package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// client is the App Submission API (developer.amazon.com/docs/app-submission-api; the schema is
// amzndevresources.com/appsubapi/swagger-en/oas-en.yml). Everything it changes lives in the app's one open "edit",
// a draft of the next version; nothing reaches the store before the commit action.
type client struct {
	http     *http.Client
	tokenURL string
	api      string

	// mu serializes every call: an app has one edit, and its ETags change with each write.
	mu      sync.Mutex
	token   string
	expires time.Time
}

// The endpoints are variables so a test build can point them at its fake with -ldflags -X.
var (
	tokenURL = "https://api.amazon.com/auth/o2/token"
	apiURL   = "https://developer.amazon.com/api/appstore/v1/applications"
)

func newClient() *client {
	return &client{
		http:     &http.Client{Timeout: 10 * time.Minute},
		tokenURL: tokenURL,
		api:      apiURL,
	}
}

type apiError struct {
	status       int
	method, path string
	body         string
}

func (e *apiError) Error() string {
	hint := ""
	if e.status == http.StatusPreconditionFailed {
		hint = " (412: the version is in Amazon's review and cannot be changed, or someone else changed the edit)"
	}
	return fmt.Sprintf("%s %s: HTTP %d%s: %s", e.method, e.path, e.status, hint, e.body)
}

func isStatus(err error, status int) bool {
	var e *apiError
	return errors.As(err, &e) && e.status == status
}

// access returns a token of the security profile named by AMAZON_CLIENT_ID and AMAZON_CLIENT_SECRET. Neither the
// secret nor the token ever goes into an error.
func (c *client) access(ctx context.Context) (string, error) {
	if c.token != "" && time.Now().Before(c.expires) {
		return c.token, nil
	}
	id, secret := os.Getenv("AMAZON_CLIENT_ID"), os.Getenv("AMAZON_CLIENT_SECRET")
	if id == "" || secret == "" {
		return "", errors.New("AMAZON_CLIENT_ID and AMAZON_CLIENT_SECRET are not set (./tf reads them from secrets/amazon/)")
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {id}, "client_secret": {secret},
		"scope": {"appstore::apps:readwrite"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var reply struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply)
	if resp.StatusCode != http.StatusOK || reply.AccessToken == "" {
		return "", fmt.Errorf("Amazon sign-in: HTTP %d %s", resp.StatusCode, reply.Error)
	}
	c.token = reply.AccessToken
	c.expires = time.Now().Add(time.Duration(reply.ExpiresIn)*time.Second - 5*time.Minute)
	return c.token, nil
}

// do sends one request and returns the ETag; a JSON reply is decoded into out when it is not nil.
func (c *client) do(ctx context.Context, method, path, etag, contentType string, body io.Reader, size int64, header map[string]string, out any) (string, error) {
	token, err := c.access(ctx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.api+path, body)
	if err != nil {
		return "", err
	}
	if size > 0 {
		req.ContentLength = size
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if len(text) > 800 {
			text = text[:800]
		}
		return "", &apiError{resp.StatusCode, method, path, strings.TrimSpace(string(text))}
	}
	if out != nil && len(bytes.TrimSpace(text)) > 0 {
		if err := json.Unmarshal(text, out); err != nil {
			return "", fmt.Errorf("%s %s: the reply is not the documented JSON: %w", method, path, err)
		}
	}
	return resp.Header.Get("ETag"), nil
}

func (c *client) get(ctx context.Context, path string, out any) (string, error) {
	return c.do(ctx, http.MethodGet, path, "", "", nil, 0, nil, out)
}

func (c *client) putJSON(ctx context.Context, path, etag string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodPut, path, etag, "application/json", bytes.NewReader(body), 0, nil, out)
	return err
}

// getObject reads a JSON object to be changed and put back; an empty or null reply becomes an empty object.
func (c *client) getObject(ctx context.Context, path string) (map[string]any, string, error) {
	var object map[string]any
	etag, err := c.get(ctx, path, &object)
	if object == nil {
		object = map[string]any{}
	}
	return object, etag, err
}

func appPath(app string) string { return "/" + url.PathEscape(app) }

// activeEdit returns the path of the app's open edit, or "" when there is none.
func (c *client) activeEdit(ctx context.Context, app string) (string, error) {
	var edit struct {
		ID string `json:"id"`
	}
	if _, err := c.get(ctx, appPath(app)+"/edits", &edit); err != nil {
		return "", err
	}
	if edit.ID == "" {
		return "", nil
	}
	return appPath(app) + "/edits/" + url.PathEscape(edit.ID), nil
}

// openEdit returns the path of the app's open edit and opens one (a copy of the live version) when there is none.
func (c *client) openEdit(ctx context.Context, app string) (string, error) {
	path, err := c.activeEdit(ctx, app)
	if err != nil || path != "" {
		return path, err
	}
	var edit struct {
		ID string `json:"id"`
	}
	if _, err := c.do(ctx, http.MethodPost, appPath(app)+"/edits", "", "application/json", nil, 0, nil, &edit); err != nil {
		return "", err
	}
	if edit.ID == "" {
		return "", errors.New("Amazon opened an edit without an id")
	}
	return appPath(app) + "/edits/" + url.PathEscape(edit.ID), nil
}
