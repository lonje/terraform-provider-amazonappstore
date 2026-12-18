# Amazon Appstore Terraform provider

Manage draft details, localized listings and images with `amazonappstore_details`, `amazonappstore_listing` and `amazonappstore_images`. Use `amazonappstore_upload_apk` and `amazonappstore_commit` as explicit release actions. The provider uses the Amazon App Submission API.

## Local development

Use Terraform 1.14 or later and the Go version specified in go.mod.

```sh
go test ./...
go vet ./...
go build -trimpath -o bin/terraform-provider-amazonappstore .
```

Configure a local Terraform development override for `registry.terraform.io/local/amazonappstore` pointing to the build directory. Use `local/amazonappstore` as the required provider source. This is a local build, not a published Registry package.

Set AMAZON_CLIENT_ID and AMAZON_CLIENT_SECRET in your environment. Keep credentials and state out of version control. Review the target app and build before invoking a release action. Unit tests use simulated services.
