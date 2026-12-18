package main

import (
	"context"
	"log"

	"terraform-provider-amazonappstore/internal/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
)

var version = "dev"

func main() {
	err := providerserver.Serve(context.Background(), provider.New(version), providerserver.ServeOpts{
		Address: "registry.terraform.io/local/amazonappstore",
	})
	if err != nil {
		log.Fatal(err)
	}
}
