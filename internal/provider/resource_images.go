package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// imageTypes maps the API's image types to the most files each holds (docs/app-submission-api/flows.html).
var imageTypes = map[string]int{"small-icons": 1, "large-icons": 1, "screenshots": 10, "promo-images": 1,
	"firetv-screenshots": 10, "firetv-icons": 1, "firetv-backgrounds": 1, "firetv-featured-backgrounds": 1,
	"firetv-featured-logos": 1}

// images is one image slot of one language. Amazon returns only the images' ids, so the files are compared by the
// SHA-256 in the configuration and the ids tell whether someone changed them in the console.
type images struct{ client *client }

var _ resource.ResourceWithValidateConfig = (*images)(nil)

type imagesModel struct {
	ID       types.String `tfsdk:"id"`
	AppID    types.String `tfsdk:"app_id"`
	Language types.String `tfsdk:"language"`
	Type     types.String `tfsdk:"type"`
	Files    types.List   `tfsdk:"files"`
	SHA256   types.List   `tfsdk:"sha256"`
	ImageIDs types.List   `tfsdk:"image_ids"`
}

func (*images) Metadata(_ context.Context, r resource.MetadataRequest, s *resource.MetadataResponse) {
	s.TypeName = r.ProviderTypeName + "_images"
}

func (*images) Schema(_ context.Context, _ resource.SchemaRequest, s *resource.SchemaResponse) {
	s.Schema = schema.Schema{
		Description: "All images of one type in one language of the listing, in order. A change replaces the whole set " +
			"in the open edit. Destroying the resource only drops it from the state: an app cannot be without its icons.",
		Attributes: map[string]schema.Attribute{
			"id":       idAttribute(),
			"app_id":   schema.StringAttribute{Required: true, PlanModifiers: replaceString()},
			"language": schema.StringAttribute{Required: true, PlanModifiers: replaceString()},
			"type":     schema.StringAttribute{Required: true, PlanModifiers: replaceString(), Description: "small-icons, large-icons, screenshots, promo-images or a firetv- type"},
			"files":    schema.ListAttribute{Required: true, ElementType: types.StringType, Description: "PNG or JPEG files"},
			"sha256":   schema.ListAttribute{Required: true, ElementType: types.StringType, Description: "filesha256() of each file"},
			"image_ids": schema.ListAttribute{Computed: true, ElementType: types.StringType,
				Description: "Amazon's ids of the uploaded images"},
		},
	}
}

func (i *images) Configure(_ context.Context, r resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	if c, ok := r.ProviderData.(*client); ok {
		i.client = c
	}
}

func (*images) ValidateConfig(ctx context.Context, r resource.ValidateConfigRequest, s *resource.ValidateConfigResponse) {
	var m imagesModel
	s.Diagnostics.Append(r.Config.Get(ctx, &m)...)
	if s.Diagnostics.HasError() || m.Type.IsUnknown() {
		return
	}
	most, ok := imageTypes[m.Type.ValueString()]
	if !ok {
		s.Diagnostics.AddAttributeError(path.Root("type"), "Unknown image type", m.Type.ValueString())
		return
	}
	if n := len(m.Files.Elements()); !m.Files.IsUnknown() && (n < 1 || n > most) {
		s.Diagnostics.AddAttributeError(path.Root("files"), "Wrong number of files",
			fmt.Sprintf("%s takes 1 to %d.", m.Type.ValueString(), most))
	}
	if !m.Files.IsUnknown() && !m.SHA256.IsUnknown() && len(m.Files.Elements()) != len(m.SHA256.Elements()) {
		s.Diagnostics.AddAttributeError(path.Root("sha256"), "One hash per file", "files and sha256 differ in length.")
	}
}

// imageIDs reads the ids from any of the shapes the API documents: {"images": [...]}, {"image": {...}}, a bare
// list, or one bare image.
func imageIDs(raw json.RawMessage) []string {
	type image struct {
		ID string `json:"id"`
	}
	var list []image
	var one struct {
		ID     string  `json:"id"`
		Image  *image  `json:"image"`
		Images []image `json:"images"`
	}
	if json.Unmarshal(raw, &list) != nil {
		list = nil
		if json.Unmarshal(raw, &one) == nil {
			list = one.Images
			if one.Image != nil {
				list = append(list, *one.Image)
			}
			if one.ID != "" {
				list = append(list, image{one.ID})
			}
		}
	}
	ids := []string{}
	for _, im := range list {
		if im.ID != "" {
			ids = append(ids, im.ID)
		}
	}
	return ids
}

func (c *client) readImages(ctx context.Context, p string) (ids []string, etag string, err error) {
	var raw json.RawMessage
	etag, err = c.get(ctx, p, &raw)
	return imageIDs(raw), etag, err
}

func (c *client) replaceImages(ctx context.Context, app, language, kind string, files, hashes []string) ([]string, error) {
	// Every file is read and checked before the old images go.
	data := make([][]byte, len(files))
	for n, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != hashes[n] {
			return nil, fmt.Errorf("%s changed after the plan", f)
		}
		data[n] = b
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	edit, err := c.openEdit(ctx, app)
	if err != nil {
		return nil, err
	}
	p := listingPath(edit, language) + "/" + kind
	old, etag, err := c.readImages(ctx, p)
	if err != nil {
		return nil, err
	}
	if len(old) > 0 && imageTypes[kind] > 1 { // an upload to a single-image type replaces the image itself
		if _, err := c.do(ctx, http.MethodDelete, p, etag, "", nil, 0, nil, nil); err != nil {
			return nil, err
		}
	}
	for n, b := range data {
		if _, etag, err = c.readImages(ctx, p); err != nil {
			return nil, err
		}
		if _, err := c.do(ctx, http.MethodPost, p+"/upload", etag, http.DetectContentType(b), bytes.NewReader(b),
			int64(len(b)), nil, nil); err != nil {
			return nil, fmt.Errorf("%s: %w", files[n], err)
		}
	}
	ids, _, err := c.readImages(ctx, p)
	return ids, err
}

func (i *images) apply(ctx context.Context, m *imagesModel) error {
	var files, hashes []string
	m.Files.ElementsAs(ctx, &files, false)
	m.SHA256.ElementsAs(ctx, &hashes, false)
	app, language, kind := m.AppID.ValueString(), m.Language.ValueString(), m.Type.ValueString()
	ids, err := i.client.replaceImages(ctx, app, language, kind, files, hashes)
	if err != nil {
		return err
	}
	m.ID = types.StringValue(app + "/" + language + "/" + kind)
	m.ImageIDs, _ = types.ListValueFrom(ctx, types.StringType, ids)
	return nil
}

func (i *images) Create(ctx context.Context, r resource.CreateRequest, s *resource.CreateResponse) {
	var m imagesModel
	s.Diagnostics.Append(r.Plan.Get(ctx, &m)...)
	if s.Diagnostics.HasError() {
		return
	}
	if err := i.apply(ctx, &m); err != nil {
		s.Diagnostics.AddError("Amazon images not uploaded", err.Error())
		return
	}
	s.Diagnostics.Append(s.State.Set(ctx, &m)...)
}

func (i *images) Update(ctx context.Context, r resource.UpdateRequest, s *resource.UpdateResponse) {
	var m imagesModel
	s.Diagnostics.Append(r.Plan.Get(ctx, &m)...)
	if s.Diagnostics.HasError() {
		return
	}
	if err := i.apply(ctx, &m); err != nil {
		s.Diagnostics.AddError("Amazon images not uploaded", err.Error())
		return
	}
	s.Diagnostics.Append(s.State.Set(ctx, &m)...)
}

func (i *images) Read(ctx context.Context, r resource.ReadRequest, s *resource.ReadResponse) {
	var m imagesModel
	s.Diagnostics.Append(r.State.Get(ctx, &m)...)
	if s.Diagnostics.HasError() {
		return
	}
	c := i.client
	c.mu.Lock()
	defer c.mu.Unlock()
	edit, err := c.activeEdit(ctx, m.AppID.ValueString())
	if err != nil {
		s.Diagnostics.AddError("Amazon images not read", err.Error())
		return
	}
	if edit == "" {
		return
	}
	live, _, err := c.readImages(ctx, listingPath(edit, m.Language.ValueString())+"/"+m.Type.ValueString())
	if err != nil {
		s.Diagnostics.AddError("Amazon images not read", err.Error())
		return
	}
	var ids []string
	m.ImageIDs.ElementsAs(ctx, &ids, false)
	if len(ids) != len(live) {
		// A new edit may give the same images new ids; another count means they were changed in the console, so
		// the hashes are dropped and the next plan uploads the set again.
		m.SHA256, _ = types.ListValueFrom(ctx, types.StringType, []string{})
	}
	m.ImageIDs, _ = types.ListValueFrom(ctx, types.StringType, live)
	s.Diagnostics.Append(s.State.Set(ctx, &m)...)
}

func (*images) Delete(context.Context, resource.DeleteRequest, *resource.DeleteResponse) {}
