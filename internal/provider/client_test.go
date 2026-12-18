package provider

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

// fake is the part of the App Submission API the provider uses: one app, one edit, an ETag that changes with every
// write and is required by every PUT, DELETE, image upload and commit, as the published schema says.
type fake struct {
	t         *testing.T
	open      bool
	review    bool
	committed int
	rev       int
	listings  map[string]map[string]any
	images    map[string][]string
	apks      []map[string]any
	details   map[string]any
	nextCode  int64
	log       []string
}

func (f *fake) etag() string { return fmt.Sprintf("v%d", f.rev) }

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		if r.FormValue("client_secret") != "mock-value" || r.FormValue("scope") != "appstore::apps:readwrite" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":"invalid_client"}`)
			return
		}
		io.WriteString(w, `{"access_token":"Atc|tok","expires_in":3600}`)
		return
	}
	if r.Header.Get("Authorization") != "Bearer Atc|tok" {
		w.WriteHeader(403)
		return
	}
	f.log = append(f.log, r.Method+" "+r.URL.Path)
	body, _ := io.ReadAll(r.Body)
	path := strings.TrimPrefix(r.URL.Path, "/app/edits")
	reply := func(v any) {
		w.Header().Set("ETag", f.etag())
		json.NewEncoder(w).Encode(v)
	}
	if path == "" {
		switch {
		case r.Method == "POST" && (f.open || f.review):
			w.WriteHeader(412)
		case r.Method == "POST":
			f.open = true
			reply(map[string]string{"id": "e1"})
		case f.open:
			reply(map[string]string{"id": "e1"})
		default:
			reply(map[string]string{})
		}
		return
	}
	path = strings.TrimPrefix(path, "/e1")
	guarded := r.Method == "PUT" || r.Method == "DELETE" || path == "/commit" ||
		(strings.HasPrefix(path, "/listings/") && strings.HasSuffix(path, "/upload"))
	if guarded && r.Header.Get("If-Match") != f.etag() {
		w.WriteHeader(412)
		return
	}
	if r.Method != "GET" && path != "/validate" {
		f.rev++
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "" || path == "/validate":
		reply(map[string]string{"id": "e1"})
	case path == "/commit":
		f.open, f.committed = false, f.committed+1
		reply(map[string]string{"id": "e1"})
	case path == "/apks":
		reply(f.apks)
	case path == "/apks/upload":
		f.apks = append(f.apks, map[string]any{"id": "new", "versionCode": f.nextCode})
		reply(f.apks[len(f.apks)-1])
	case parts[0] == "apks" && r.Method == "PUT":
		f.apks[0] = map[string]any{"id": "new", "versionCode": f.nextCode}
		reply(f.apks[0])
	case parts[0] == "apks" && r.Method == "DELETE":
		f.apks = slices.DeleteFunc(f.apks, func(a map[string]any) bool { return a["id"] == parts[1] })
	case parts[0] == "apks":
		reply(f.apks[0])
	case path == "/details":
		if r.Method == "PUT" {
			f.details = map[string]any{}
			json.Unmarshal(body, &f.details)
		}
		reply(f.details)
	case path == "/listings":
		reply(map[string]any{"listings": f.listings})
	case len(parts) == 2 && r.Method == "PUT":
		v := map[string]any{}
		json.Unmarshal(body, &v)
		f.listings[parts[1]] = v
		reply(v)
	case len(parts) == 2:
		if f.listings[parts[1]] == nil {
			w.WriteHeader(404)
			return
		}
		reply(f.listings[parts[1]])
	default:
		key := parts[1] + "/" + parts[2]
		switch r.Method {
		case "DELETE":
			f.images[key] = nil
		case "POST":
			f.images[key] = append(f.images[key], fmt.Sprintf("img%d", f.rev))
		}
		list := []map[string]string{}
		for _, id := range f.images[key] {
			list = append(list, map[string]string{"id": id})
		}
		reply(map[string]any{"images": list})
	}
}

func setup(t *testing.T) (*fake, *client) {
	t.Setenv("AMAZON_CLIENT_ID", "id")
	t.Setenv("AMAZON_CLIENT_SECRET", "mock-value")
	f := &fake{t: t, listings: map[string]map[string]any{"en_US": {"title": "Old", "recentChanges": "Keep"}},
		images: map[string][]string{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := newClient()
	c.tokenURL, c.api = srv.URL+"/token", srv.URL
	return f, c
}

func apk(t *testing.T) (string, string) {
	name := filepath.Join(t.TempDir(), "a.apk")
	out, _ := os.Create(name)
	z := zip.NewWriter(out)
	z.Create("AndroidManifest.xml")
	z.Close()
	out.Close()
	b, _ := os.ReadFile(name)
	sum := sha256.Sum256(b)
	return name, hex.EncodeToString(sum[:])
}

func TestListingOpensOneEditAndKeepsUnmanagedFields(t *testing.T) {
	f, c := setup(t)
	for _, language := range []string{"en_US", "de_DE"} {
		if err := c.writeListing(context.Background(), "app", language, map[string]any{"title": "Example App"}); err != nil {
			t.Fatal(err)
		}
	}
	if l := f.listings["en_US"]; l["title"] != "Example App" || l["recentChanges"] != "Keep" {
		t.Errorf("en_US: %v", l)
	}
	if l := f.listings["de_DE"]; l["title"] != "Example App" || l["language"] != "de_DE" {
		t.Errorf("de_DE: %v", l)
	}
	opened := 0
	for _, l := range f.log {
		if l == "POST /app/edits" {
			opened++
		}
	}
	if opened != 1 || f.committed != 0 {
		t.Errorf("edits opened %d, committed %d", opened, f.committed)
	}
}

func TestInReviewIsExplained(t *testing.T) {
	f, c := setup(t)
	f.review = true
	err := c.writeListing(context.Background(), "app", "en_US", map[string]any{"title": "x"})
	if err == nil || !strings.Contains(err.Error(), "in Amazon's review") {
		t.Fatal(err)
	}
}

func TestImagesAreReplacedInOrder(t *testing.T) {
	f, c := setup(t)
	f.images["en_US/screenshots"] = []string{"old1", "old2"}
	dir := t.TempDir()
	var files, hashes []string
	for n := range 3 {
		b := []byte(fmt.Sprintf("\x89PNG\r\n\x1a\n%d", n))
		name := filepath.Join(dir, fmt.Sprint(n, ".png"))
		os.WriteFile(name, b, 0o600)
		sum := sha256.Sum256(b)
		files, hashes = append(files, name), append(hashes, hex.EncodeToString(sum[:]))
	}
	ids, err := c.replaceImages(context.Background(), "app", "en_US", "screenshots", files, hashes)
	if err != nil || len(ids) != 3 || slices.Contains(ids, "old1") {
		t.Fatal(ids, err)
	}
	hashes[1] = strings.Repeat("0", 64)
	if _, err := c.replaceImages(context.Background(), "app", "en_US", "screenshots", files, hashes); err == nil {
		t.Fatal("a changed file was uploaded")
	}
	if len(f.images["en_US/screenshots"]) != 3 {
		t.Error("the images were removed before the files were checked")
	}
}

func TestUploadReplacesAndCommitChecksTheVersion(t *testing.T) {
	f, c := setup(t)
	f.apks = []map[string]any{{"id": "a", "versionCode": 1}, {"id": "b", "versionCode": 2}}
	f.nextCode = 7
	name, hash := apk(t)
	ctx := context.Background()
	quiet := func(string) {}
	notes := map[string]string{"en_US": "News"}
	if err := c.putAPK(ctx, "app", name, strings.Repeat("0", 64), 7, notes, quiet); err == nil || len(f.log) != 0 {
		t.Fatal("a wrong hash reached Amazon", err)
	}
	if err := c.putAPK(ctx, "app", name, hash, 8, notes, quiet); err == nil || !strings.Contains(err.Error(), "versionCode 8") {
		t.Fatal(err)
	}
	if err := c.putAPK(ctx, "app", name, hash, 7, notes, quiet); err != nil {
		t.Fatal(err)
	}
	if len(f.apks) != 1 || f.listings["en_US"]["recentChanges"] != "News" || f.committed != 0 {
		t.Errorf("%v %v %d", f.apks, f.listings["en_US"], f.committed)
	}
	if err := c.commit(ctx, "app", 9); err == nil || f.committed != 0 {
		t.Fatal("another version was submitted")
	}
	if err := c.commit(ctx, "app", 7); err != nil || f.committed != 1 {
		t.Fatal(err)
	}
	if err := c.commit(ctx, "app", 7); err == nil {
		t.Fatal("committed without an edit")
	}
}

func TestSignInErrorHoldsNoSecret(t *testing.T) {
	_, c := setup(t)
	t.Setenv("AMAZON_CLIENT_SECRET", "wrong-value")
	_, err := c.activeEdit(context.Background(), "app")
	if err == nil || strings.Contains(err.Error(), "wrong-value") {
		t.Fatal(err)
	}
}

func TestSchemasAreValid(t *testing.T) {
	ctx := context.Background()
	p := New("test")()
	for _, f := range p.Resources(ctx) {
		var s resource.SchemaResponse
		f().Schema(ctx, resource.SchemaRequest{}, &s)
		if d := s.Schema.ValidateImplementation(ctx); d.HasError() {
			t.Error(d)
		}
	}
	for _, f := range p.(provider.ProviderWithActions).Actions(ctx) {
		var s action.SchemaResponse
		f().Schema(ctx, action.SchemaRequest{}, &s)
		if d := s.Schema.ValidateImplementation(ctx); d.HasError() {
			t.Error(d)
		}
	}
}

// TestServe runs the fake on FAKE_ADDR for a run of terraform itself against a test build (README.md).
func TestServe(t *testing.T) {
	addr := os.Getenv("FAKE_ADDR")
	if addr == "" {
		t.Skip("FAKE_ADDR is not set")
	}
	t.Fatal(http.ListenAndServe(addr, &fake{t: t, nextCode: 7, images: map[string][]string{},
		listings: map[string]map[string]any{"en_US": {"title": "Old"}}}))
}
