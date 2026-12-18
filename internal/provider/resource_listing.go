package provider

import (
	"context"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// languages are the API's listing locales (docs/app-submission-api/flows.html).
var languages = map[string]bool{"zh_CN": true, "de_DE": true, "en_AU": true, "en_GB": true, "en_IN": true,
	"en_US": true, "es_ES": true, "fr_FR": true, "it_IT": true, "ja_JP": true, "pt_BR": true}

type listing struct{ client *client }

var _ resource.ResourceWithImportState = (*listing)(nil)
var _ resource.ResourceWithValidateConfig = (*listing)(nil)

type listingModel struct {
	ID               types.String `tfsdk:"id"`
	AppID            types.String `tfsdk:"app_id"`
	Language         types.String `tfsdk:"language"`
	Title            types.String `tfsdk:"title"`
	ShortDescription types.String `tfsdk:"short_description"`
	FullDescription  types.String `tfsdk:"full_description"`
	FeatureBullets   types.List   `tfsdk:"feature_bullets"`
	Keywords         types.Set    `tfsdk:"keywords"`
}

func replaceString() []planmodifier.String {
	return []planmodifier.String{stringplanmodifier.RequiresReplace()}
}

func idAttribute() schema.StringAttribute {
	return schema.StringAttribute{Computed: true,
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}}
}

func (*listing) Metadata(_ context.Context, r resource.MetadataRequest, s *resource.MetadataResponse) {
	s.TypeName = r.ProviderTypeName + "_listing"
}

func (*listing) Schema(_ context.Context, _ resource.SchemaRequest, s *resource.SchemaResponse) {
	s.Schema = schema.Schema{
		Description: "One language of an app's store listing, written into the app's open edit (opened when there is " +
			"none). It reaches the store only when the edit is committed. With no edit open the live listing cannot " +
			"be read, so a refresh then keeps the state.",
		Attributes: map[string]schema.Attribute{
			"id": idAttribute(),
			"app_id": schema.StringAttribute{Required: true, PlanModifiers: replaceString(),
				Description: "The app's ID, amzn1.devportal.mobileapp.<id>"},
			"language": schema.StringAttribute{Required: true, PlanModifiers: replaceString(),
				Description: "en_US, en_GB, en_AU, en_IN, de_DE, es_ES, fr_FR, it_IT, ja_JP, pt_BR or zh_CN"},
			"title":             schema.StringAttribute{Required: true},
			"short_description": schema.StringAttribute{Required: true, Description: "Plain text, up to 2,000 bytes"},
			"full_description":  schema.StringAttribute{Required: true, Description: "Plain text, up to 4,000 characters"},
			"feature_bullets": schema.ListAttribute{Required: true, ElementType: types.StringType,
				Description: "3 to 5 product features"},
			"keywords": schema.SetAttribute{Optional: true, ElementType: types.StringType},
		},
	}
}

func (l *listing) Configure(_ context.Context, r resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	if c, ok := r.ProviderData.(*client); ok {
		l.client = c
	}
}

func (*listing) ValidateConfig(ctx context.Context, r resource.ValidateConfigRequest, s *resource.ValidateConfigResponse) {
	var m listingModel
	s.Diagnostics.Append(r.Config.Get(ctx, &m)...)
	if s.Diagnostics.HasError() {
		return
	}
	known := func(v types.String) bool { return !v.IsUnknown() && !v.IsNull() }
	if known(m.Language) && !languages[m.Language.ValueString()] {
		s.Diagnostics.AddAttributeError(path.Root("language"), "Unsupported language",
			m.Language.ValueString()+" is not one of the App Submission API's listing languages.")
	}
	if known(m.ShortDescription) && len(m.ShortDescription.ValueString()) > 2000 {
		s.Diagnostics.AddAttributeError(path.Root("short_description"), "Too long", "The limit is 2,000 bytes.")
	}
	if known(m.FullDescription) && len([]rune(m.FullDescription.ValueString())) > 4000 {
		s.Diagnostics.AddAttributeError(path.Root("full_description"), "Too long", "The limit is 4,000 characters.")
	}
	if n := len(m.FeatureBullets.Elements()); !m.FeatureBullets.IsUnknown() && (n < 3 || n > 5) {
		s.Diagnostics.AddAttributeError(path.Root("feature_bullets"), "Wrong number", "Amazon asks for 3 to 5 product features.")
	}
}

func listingPath(edit, language string) string { return edit + "/listings/" + language }

// writeListing merges the managed fields into the listing as Amazon holds it, so the fields this resource does not
// manage (recentChanges, above all) keep their values.
func (c *client) writeListing(ctx context.Context, app, language string, fields map[string]any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	edit, err := c.openEdit(ctx, app)
	if err != nil {
		return err
	}
	p := listingPath(edit, language)
	current, etag, err := c.getObject(ctx, p)
	if isStatus(err, http.StatusNotFound) {
		// A language the listing does not have yet: the collection's ETag stands for "unchanged since read".
		etag, err = c.get(ctx, edit+"/listings", nil)
	}
	if err != nil {
		return err
	}
	current["language"] = language
	for k, v := range fields {
		current[k] = v
	}
	return c.putJSON(ctx, p, etag, current, nil)
}

func (l *listing) apply(ctx context.Context, m *listingModel) error {
	var bullets, keywords []string
	m.FeatureBullets.ElementsAs(ctx, &bullets, false)
	m.Keywords.ElementsAs(ctx, &keywords, false)
	if keywords == nil {
		keywords = []string{}
	}
	app, language := m.AppID.ValueString(), m.Language.ValueString()
	m.ID = types.StringValue(app + "/" + language)
	return l.client.writeListing(ctx, app, language, map[string]any{
		"title":            m.Title.ValueString(),
		"shortDescription": m.ShortDescription.ValueString(),
		"fullDescription":  m.FullDescription.ValueString(),
		"featureBullets":   bullets,
		"keywords":         keywords,
	})
}

func (l *listing) Create(ctx context.Context, r resource.CreateRequest, s *resource.CreateResponse) {
	var m listingModel
	s.Diagnostics.Append(r.Plan.Get(ctx, &m)...)
	if s.Diagnostics.HasError() {
		return
	}
	if err := l.apply(ctx, &m); err != nil {
		s.Diagnostics.AddError("Amazon listing not written", err.Error())
		return
	}
	s.Diagnostics.Append(s.State.Set(ctx, &m)...)
}

func (l *listing) Update(ctx context.Context, r resource.UpdateRequest, s *resource.UpdateResponse) {
	var m listingModel
	s.Diagnostics.Append(r.Plan.Get(ctx, &m)...)
	if s.Diagnostics.HasError() {
		return
	}
	if err := l.apply(ctx, &m); err != nil {
		s.Diagnostics.AddError("Amazon listing not written", err.Error())
		return
	}
	s.Diagnostics.Append(s.State.Set(ctx, &m)...)
}

// sameText reports whether Amazon's copy differs only in line ends and outer white space.
func sameText(a, b string) bool {
	f := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }
	return f(a) == f(b)
}

func refreshed(state types.String, live string) types.String {
	if !state.IsNull() && sameText(state.ValueString(), live) {
		return state
	}
	return types.StringValue(live)
}

func (l *listing) Read(ctx context.Context, r resource.ReadRequest, s *resource.ReadResponse) {
	var m listingModel
	s.Diagnostics.Append(r.State.Get(ctx, &m)...)
	if s.Diagnostics.HasError() {
		return
	}
	l.client.mu.Lock()
	defer l.client.mu.Unlock()
	edit, err := l.client.activeEdit(ctx, m.AppID.ValueString())
	if err != nil {
		s.Diagnostics.AddError("Amazon listing not read", err.Error())
		return
	}
	if edit == "" {
		if m.Title.IsNull() {
			s.Diagnostics.AddError("Amazon listing not read",
				"Importing needs an open edit: the API shows a listing only inside one.")
		}
		return // the state stays as it is
	}
	var live struct {
		Title            string   `json:"title"`
		ShortDescription string   `json:"shortDescription"`
		FullDescription  string   `json:"fullDescription"`
		FeatureBullets   []string `json:"featureBullets"`
		Keywords         []string `json:"keywords"`
	}
	_, err = l.client.get(ctx, listingPath(edit, m.Language.ValueString()), &live)
	if isStatus(err, http.StatusNotFound) {
		s.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		s.Diagnostics.AddError("Amazon listing not read", err.Error())
		return
	}
	m.Title = refreshed(m.Title, live.Title)
	m.ShortDescription = refreshed(m.ShortDescription, live.ShortDescription)
	m.FullDescription = refreshed(m.FullDescription, live.FullDescription)
	bullets, d := types.ListValueFrom(ctx, types.StringType, append([]string{}, live.FeatureBullets...))
	s.Diagnostics.Append(d...)
	m.FeatureBullets = bullets
	if len(live.Keywords) > 0 || !m.Keywords.IsNull() {
		keywords, d := types.SetValueFrom(ctx, types.StringType, append([]string{}, live.Keywords...))
		s.Diagnostics.Append(d...)
		m.Keywords = keywords
	}
	s.Diagnostics.Append(s.State.Set(ctx, &m)...)
}

func (l *listing) Delete(ctx context.Context, r resource.DeleteRequest, s *resource.DeleteResponse) {
	var m listingModel
	s.Diagnostics.Append(r.State.Get(ctx, &m)...)
	if s.Diagnostics.HasError() {
		return
	}
	c := l.client
	c.mu.Lock()
	defer c.mu.Unlock()
	edit, err := c.openEdit(ctx, m.AppID.ValueString())
	if err == nil {
		p := listingPath(edit, m.Language.ValueString())
		var etag string
		if etag, err = c.get(ctx, p, nil); err == nil {
			_, err = c.do(ctx, http.MethodDelete, p, etag, "", nil, 0, nil, nil)
		}
	}
	if err != nil && !isStatus(err, http.StatusNotFound) {
		s.Diagnostics.AddError("Amazon listing not removed", err.Error())
	}
}

func (*listing) ImportState(ctx context.Context, r resource.ImportStateRequest, s *resource.ImportStateResponse) {
	app, language, ok := strings.Cut(r.ID, "/")
	if !ok {
		s.Diagnostics.AddError("Wrong import ID", "Use <app id>/<language>.")
		return
	}
	s.Diagnostics.Append(s.State.SetAttribute(ctx, path.Root("id"), r.ID)...)
	s.Diagnostics.Append(s.State.SetAttribute(ctx, path.Root("app_id"), app)...)
	s.Diagnostics.Append(s.State.SetAttribute(ctx, path.Root("language"), language)...)
}
