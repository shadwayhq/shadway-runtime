// Package frontend loads the OpenAPI contract into libopenapi's high-level model.
// libopenapi owns all OpenAPI 3.1 and JSON Schema semantics — parsing, $ref
// resolution, allOf, discriminators. sdkgen never parses YAML or resolves refs
// itself; the IR builder consumes only the resolved model this package returns.
package frontend

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"

	"github.com/pb33f/libopenapi"
	v3 "github.com/pb33f/libopenapi/datamodel/high/v3"
)

// Document is the resolved contract model plus the content hash of the bytes it
// was built from. The hash goes into each SDK's lockfile so a regenerated SDK
// records exactly which contract revision produced it.
type Document struct {
	Model   *v3.Document
	SpecSHA string
}

// Load reads and parses the contract at path.
func Load(path string) (*Document, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read spec %q: %w", path, err)
	}
	doc, err := libopenapi.NewDocument(raw)
	if err != nil {
		return nil, fmt.Errorf("parse spec: %w", err)
	}
	model, err := doc.BuildV3Model()
	if err != nil {
		return nil, fmt.Errorf("build v3 model: %w", err)
	}
	sum := sha256.Sum256(raw)
	return &Document{Model: &model.Model, SpecSHA: hex.EncodeToString(sum[:])}, nil
}
