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
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/action/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// largeAPK is the size above which Amazon wants uploadLargeAPK and attachAPK.
const largeAPK = 300_000_000

type uploadAPK struct{ client *client }

type uploadInput struct {
	AppID        types.String `tfsdk:"app_id"`
	APK          types.String `tfsdk:"apk"`
	SHA256       types.String `tfsdk:"sha256"`
	VersionCode  types.Int64  `tfsdk:"version_code"`
	ReleaseNotes types.Map    `tfsdk:"release_notes"`
}

func (*uploadAPK) Metadata(_ context.Context, r action.MetadataRequest, s *action.MetadataResponse) {
	s.TypeName = r.ProviderTypeName + "_upload_apk"
}

func (*uploadAPK) Schema(_ context.Context, _ action.SchemaRequest, s *action.SchemaResponse) {
	s.Schema = schema.Schema{
		Description: "Put one signed APK into the app's open edit (opened when there is none) in place of the APKs " +
			"there, keeping the device targeting, set the release notes and validate the edit. The edit stays a draft: " +
			"amazonappstore_commit submits it. The app's first version goes in by hand in the Developer Console.",
		Attributes: map[string]schema.Attribute{
			"app_id":       schema.StringAttribute{Required: true},
			"apk":          schema.StringAttribute{Required: true, Description: "Absolute path of the signed .apk"},
			"sha256":       schema.StringAttribute{Required: true, Description: "Lowercase SHA-256 of the .apk"},
			"version_code": schema.Int64Attribute{Required: true, Description: "The APK's versionCode, checked against Amazon's reading"},
			"release_notes": schema.MapAttribute{Required: true, ElementType: types.StringType,
				Description: "What's new, per listing language (en_US, ...)"},
		},
	}
}

func (a *uploadAPK) Configure(_ context.Context, r action.ConfigureRequest, _ *action.ConfigureResponse) {
	if c, ok := r.ProviderData.(*client); ok {
		a.client = c
	}
}

// checkAPK opens the file, checks its hash and that it is an APK, and leaves it at its start.
func checkAPK(name, hash string) (*os.File, int64, error) {
	if !filepath.IsAbs(name) || !strings.HasSuffix(name, ".apk") {
		return nil, 0, fmt.Errorf("%s: give an absolute path of an .apk (the API takes no App Bundles)", name)
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, 0, err
	}
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err == nil && hex.EncodeToString(h.Sum(nil)) != hash {
		err = fmt.Errorf("%s: the SHA-256 is %x, not the one given", name, h.Sum(nil))
	}
	if err == nil {
		var z *zip.Reader
		if z, err = zip.NewReader(f, size); err == nil {
			if _, e := z.Open("AndroidManifest.xml"); e != nil {
				err = fmt.Errorf("%s: no AndroidManifest.xml inside: not an APK", name)
			}
		}
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, size, nil
}

type apkResource struct {
	ID          string `json:"id"`
	VersionCode int64  `json:"versionCode"`
}

func (c *client) putAPK(ctx context.Context, app, name, hash string, code int64, notes map[string]string, progress func(string)) error {
	f, size, err := checkAPK(name, hash)
	if err != nil {
		return err
	}
	defer f.Close()
	for language := range notes {
		if !languages[language] {
			return fmt.Errorf("release_notes: %s is not a listing language of the API", language)
		}
	}

	c.mu.Lock()
	edit, err := c.openEdit(ctx, app)
	if err == nil {
		err = c.swapAPK(ctx, edit, f, size, code, progress)
	}
	c.mu.Unlock()
	if err != nil {
		return err
	}
	for language, text := range notes {
		if err := c.writeListing(ctx, app, language, map[string]any{"recentChanges": text}); err != nil {
			return err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.do(ctx, http.MethodPost, edit+"/validate", "", "application/json", nil, 0, nil, nil); err != nil {
		return fmt.Errorf("the APK is in the edit, but the edit does not validate: %w", err)
	}
	progress("The edit validates; it waits as a draft for amazonappstore_commit.")
	return nil
}

func (c *client) swapAPK(ctx context.Context, edit string, f *os.File, size, code int64, progress func(string)) error {
	var old []apkResource
	if _, err := c.get(ctx, edit+"/apks", &old); err != nil {
		return err
	}
	header := map[string]string{"fileName": filepath.Base(f.Name())}
	const apkType = "application/vnd.android.package-archive"
	var uploaded apkResource
	var err error
	one := func(id string) string { return edit + "/apks/" + url.PathEscape(id) }
	switch {
	case size > largeAPK:
		// Large files cannot replace an APK in place: they are attached beside it and the old ones go below.
		var asset map[string]any
		if _, err = c.do(ctx, http.MethodPost, edit+"/apks/large/upload", "", apkType, f, size, header, &asset); err != nil {
			return err
		}
		var body []byte
		if body, err = json.Marshal(asset); err != nil {
			return err
		}
		if _, err = c.do(ctx, http.MethodPost, edit+"/apks/attach", "", "application/json", strings.NewReader(string(body)), 0, nil, &uploaded); err != nil {
			return err
		}
	case len(old) > 0:
		var etag string
		if etag, err = c.get(ctx, one(old[0].ID), nil); err != nil {
			return err
		}
		if _, err = c.do(ctx, http.MethodPut, one(old[0].ID)+"/replace", etag, apkType, f, size, header, &uploaded); err != nil {
			return err
		}
		old = old[1:]
	default:
		if _, err = c.do(ctx, http.MethodPost, edit+"/apks/upload", "", apkType, f, size, header, &uploaded); err != nil {
			return err
		}
	}
	for _, apk := range old {
		var etag string
		if etag, err = c.get(ctx, one(apk.ID), nil); err != nil {
			return err
		}
		if _, err = c.do(ctx, http.MethodDelete, one(apk.ID), etag, "", nil, 0, nil, nil); err != nil {
			return err
		}
	}
	var now []apkResource
	if _, err = c.get(ctx, edit+"/apks", &now); err != nil {
		return err
	}
	if len(now) != 1 || now[0].VersionCode != code {
		return fmt.Errorf("the edit now holds %+v, not one APK with versionCode %d; nothing was submitted", now, code)
	}
	progress(fmt.Sprintf("The edit holds %s, versionCode %d.", filepath.Base(f.Name()), code))
	return nil
}

func (a *uploadAPK) Invoke(ctx context.Context, r action.InvokeRequest, s *action.InvokeResponse) {
	var v uploadInput
	s.Diagnostics.Append(r.Config.Get(ctx, &v)...)
	notes := map[string]string{}
	s.Diagnostics.Append(v.ReleaseNotes.ElementsAs(ctx, &notes, false)...)
	if s.Diagnostics.HasError() {
		return
	}
	progress := func(m string) { s.SendProgress(action.InvokeProgressEvent{Message: m}) }
	if err := a.client.putAPK(ctx, v.AppID.ValueString(), v.APK.ValueString(), v.SHA256.ValueString(),
		v.VersionCode.ValueInt64(), notes, progress); err != nil {
		s.Diagnostics.AddError("APK not uploaded to the Amazon Appstore", err.Error())
	}
}

type commitEdit struct{ client *client }

type commitInput struct {
	AppID       types.String `tfsdk:"app_id"`
	VersionCode types.Int64  `tfsdk:"version_code"`
}

func (*commitEdit) Metadata(_ context.Context, r action.MetadataRequest, s *action.MetadataResponse) {
	s.TypeName = r.ProviderTypeName + "_commit"
}

func (*commitEdit) Schema(_ context.Context, _ action.SchemaRequest, s *action.SchemaResponse) {
	s.Schema = schema.Schema{
		Description: "Submit the app's open edit (its APK and every listing and image change in it) for Amazon's review. " +
			"It goes live when the review passes. Refuses when no edit is open or it holds another versionCode.",
		Attributes: map[string]schema.Attribute{
			"app_id":       schema.StringAttribute{Required: true},
			"version_code": schema.Int64Attribute{Required: true, Description: "The versionCode the edit must hold"},
		},
	}
}

func (a *commitEdit) Configure(_ context.Context, r action.ConfigureRequest, _ *action.ConfigureResponse) {
	if c, ok := r.ProviderData.(*client); ok {
		a.client = c
	}
}

func (c *client) commit(ctx context.Context, app string, code int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	edit, err := c.activeEdit(ctx, app)
	if err != nil {
		return err
	}
	if edit == "" {
		return fmt.Errorf("no edit is open: there is nothing to submit")
	}
	var apks []apkResource
	if _, err := c.get(ctx, edit+"/apks", &apks); err != nil {
		return err
	}
	for _, apk := range apks {
		if apk.VersionCode != code {
			return fmt.Errorf("the edit holds versionCode %d, not %d", apk.VersionCode, code)
		}
	}
	if len(apks) == 0 {
		return fmt.Errorf("the edit holds no APK")
	}
	if _, err := c.do(ctx, http.MethodPost, edit+"/validate", "", "application/json", nil, 0, nil, nil); err != nil {
		return err
	}
	etag, err := c.get(ctx, edit, nil)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodPost, edit+"/commit", etag, "application/json", nil, 0, nil, nil)
	return err
}

func (a *commitEdit) Invoke(ctx context.Context, r action.InvokeRequest, s *action.InvokeResponse) {
	var v commitInput
	s.Diagnostics.Append(r.Config.Get(ctx, &v)...)
	if s.Diagnostics.HasError() {
		return
	}
	if err := a.client.commit(ctx, v.AppID.ValueString(), v.VersionCode.ValueInt64()); err != nil {
		s.Diagnostics.AddError("Not submitted to the Amazon Appstore", err.Error())
		return
	}
	s.SendProgress(action.InvokeProgressEvent{Message: "Submitted for Amazon's review."})
}
