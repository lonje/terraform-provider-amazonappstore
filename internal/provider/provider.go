// Package provider is the amazonappstore Terraform provider for the Amazon App Submission API: store listings,
// images and contact details of apps that already exist in the Developer Console, and two explicit actions, one that
// puts a signed APK into the open edit and one that submits the edit for review. The API creates no apps, in-app
// items, ratings, prices or categories; those stay in the console.
package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

var _ provider.ProviderWithActions = (*amazonProvider)(nil)

type amazonProvider struct {
	version string
	client  *client
}

// New returns the provider factory for providerserver.Serve.
func New(version string) func() provider.Provider {
	return func() provider.Provider { return &amazonProvider{version: version, client: newClient()} }
}

func (p *amazonProvider) Metadata(_ context.Context, _ provider.MetadataRequest, r *provider.MetadataResponse) {
	r.TypeName = "amazonappstore"
	r.Version = p.version
}

func (*amazonProvider) Schema(_ context.Context, _ provider.SchemaRequest, r *provider.SchemaResponse) {
	r.Schema = schema.Schema{Description: "Amazon Appstore listings and releases through the App Submission API. " +
		"The credentials are read only from AMAZON_CLIENT_ID and AMAZON_CLIENT_SECRET."}
}

func (p *amazonProvider) Configure(_ context.Context, _ provider.ConfigureRequest, r *provider.ConfigureResponse) {
	r.ResourceData = p.client
	r.ActionData = p.client
}

func (*amazonProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		func() resource.Resource { return &listing{} },
		func() resource.Resource { return &images{} },
		func() resource.Resource { return &details{} },
	}
}

func (*amazonProvider) DataSources(context.Context) []func() datasource.DataSource { return nil }

func (*amazonProvider) Actions(context.Context) []func() action.Action {
	return []func() action.Action{
		func() action.Action { return &uploadAPK{} },
		func() action.Action { return &commitEdit{} },
	}
}
