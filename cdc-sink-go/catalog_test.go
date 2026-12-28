package main

import (
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestStorageAsRegistersEveryScheme(t *testing.T) {
	names := Settings{}.storageAs(aws.Config{}, true, &area{}).Names()
	for _, want := range []string{"s3", "gs", "abfss", "file"} {
		if !slices.Contains(names, want) {
			t.Errorf("%q is missing in %v", want, names)
		}
	}
}
