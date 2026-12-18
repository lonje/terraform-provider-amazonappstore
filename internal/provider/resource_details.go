package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// details are the app's contact details. The default language is Amazon's own and cannot be changed by the API.
type details struct{ client *client }

type detailsModel struct {
	ID      types.String `tfsdk:"id"`
	AppID   types.String `tfsdk:"app_id"`
	Website types.String `tfsdk:"contact_website"`
	Email   types.String `tfsdk:"contact_email"`
	Phone   types.String `tfsdk:"contact_phone"`
}

func (*details) Metadata(_ context.Context, r resource.MetadataRequest, s *resource.MetadataResponse) {
	s.TypeName = r.ProviderTypeName + "_details"
}

func (*details) Schema(_ context.Context, _ resource.SchemaRequest, s *resource.SchemaResponse) {
	s.Schema = schema.Schema{
		Description: "An app's support contacts, written into its open edit. A contact left out keeps its value. " +
			"Destroying the resource only drops it from the state.",
		Attributes: map[string]schema.Attribute{
			"id":              idAttribute(),
			"app_id":          schema.StringAttribute{Required: true, PlanModifiers: replaceString()},
			"contact_website": schema.StringAttribute{Optional: true},
			"contact_email":   schema.StringAttribute{Optional: true},
			"contact_phone":   schema.StringAttribute{Optional: true},
		},
	}
}

func (d *details) Configure(_ context.Context, r resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	if c, ok := r.ProviderData.(*client); ok {
		d.client = c
	}
}

func (d *details) apply(ctx context.Context, m *detailsModel) error {
	c := d.client
	c.mu.Lock()
	defer c.mu.Unlock()
	m.ID = m.AppID
	edit, err := c.openEdit(ctx, m.AppID.ValueString())
	if err != nil {
		return err
	}
	current, etag, err := c.getObject(ctx, edit+"/details")
	if err != nil {
		return err
	}
	for k, v := range map[string]types.String{"contactWebsite": m.Website, "contactEmail": m.Email, "contactPhone": m.Phone} {
		if !v.IsNull() {
			current[k] = v.ValueString()
		}
	}
	return c.putJSON(ctx, edit+"/details", etag, current, nil)
}

func (d *details) Create(ctx context.Context, r resource.CreateRequest, s *resource.CreateResponse) {
	var m detailsModel
	s.Diagnostics.Append(r.Plan.Get(ctx, &m)...)
	if s.Diagnostics.HasError() {
		return
	}
	if err := d.apply(ctx, &m); err != nil {
		s.Diagnostics.AddError("Amazon details not written", err.Error())
		return
	}
	s.Diagnostics.Append(s.State.Set(ctx, &m)...)
}

func (d *details) Update(ctx context.Context, r resource.UpdateRequest, s *resource.UpdateResponse) {
	var m detailsModel
	s.Diagnostics.Append(r.Plan.Get(ctx, &m)...)
	if s.Diagnostics.HasError() {
		return
	}
	if err := d.apply(ctx, &m); err != nil {
		s.Diagnostics.AddError("Amazon details not written", err.Error())
		return
	}
	s.Diagnostics.Append(s.State.Set(ctx, &m)...)
}

func (d *details) Read(ctx context.Context, r resource.ReadRequest, s *resource.ReadResponse) {
	var m detailsModel
	s.Diagnostics.Append(r.State.Get(ctx, &m)...)
	if s.Diagnostics.HasError() {
		return
	}
	d.client.mu.Lock()
	defer d.client.mu.Unlock()
	edit, err := d.client.activeEdit(ctx, m.AppID.ValueString())
	if err != nil {
		s.Diagnostics.AddError("Amazon details not read", err.Error())
		return
	}
	if edit == "" {
		return
	}
	var live struct {
		Website string `json:"contactWebsite"`
		Email   string `json:"contactEmail"`
		Phone   string `json:"contactPhone"`
	}
	if _, err := d.client.get(ctx, edit+"/details", &live); err != nil {
		s.Diagnostics.AddError("Amazon details not read", err.Error())
		return
	}
	for _, f := range []struct {
		state *types.String
		live  string
	}{{&m.Website, live.Website}, {&m.Email, live.Email}, {&m.Phone, live.Phone}} {
		if !f.state.IsNull() {
			*f.state = refreshed(*f.state, f.live)
		}
	}
	s.Diagnostics.Append(s.State.Set(ctx, &m)...)
}

func (*details) Delete(context.Context, resource.DeleteRequest, *resource.DeleteResponse) {}
