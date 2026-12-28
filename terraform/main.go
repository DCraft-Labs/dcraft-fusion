// terraform-provider-dcraft lets Terraform keep the sources, destinations, connections and rules of
// a DCraft installation. It uses the public API with the rights of the user that signs in.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"dcraft/platform/terraform/internal/provider"
)

var version = "dev" // set when it is built

func main() {
	// The address is the one of a folder on this computer: the provider is in no public registry yet.
	err := providerserver.Serve(context.Background(), provider.New(version), providerserver.ServeOpts{Address: "terraform.local/dcraft/dcraft"})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
