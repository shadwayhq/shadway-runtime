// Command sdkgen compiles the Shadway OpenAPI contract into the official SDKs.
//
// Usage:
//
//	sdkgen --spec openapi/openapi.yaml --lang typescript --out ../shadway-typescript/src/generated
//	sdkgen --spec openapi/openapi.yaml --lang go         --out ../shadway-go
//
// It is a plain CLI with no assumption about sibling checkouts: --spec and --out
// are explicit paths, so any SDK repo can regenerate itself from a pinned sdkgen.
// --out is the exact directory the renderer writes into, not a repo root. The
// TypeScript target writes models.ts, codecs.ts, operations.ts, and sdkgen.lock; the
// Go target writes zz_generated_models.go, zz_generated_operations.go, and
// sdkgen.lock into the SDK package directory. Both fail on any construct the
// capability matrix does not cover.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/frontend"
	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/golang"
	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"
	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/typescript"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "sdkgen:", err)
		os.Exit(1)
	}
}

func run() error {
	spec := flag.String("spec", "openapi/openapi.yaml", "path to the OpenAPI contract")
	lang := flag.String("lang", "", "target language to render (typescript, go)")
	out := flag.String("out", "", "output directory for the rendered SDK")
	genVersion := flag.String("generator-version", "dev", "generator build identity recorded in the lockfile")
	flag.Parse()

	doc, err := frontend.Load(*spec)
	if err != nil {
		return err
	}
	api, err := ir.Build(doc.Model)
	if err != nil {
		return err
	}

	if *lang == "" {
		reportSummary(api, doc.SpecSHA)
		return nil
	}
	if *out == "" {
		return fmt.Errorf("--out is required when --lang is set")
	}

	switch *lang {
	case "typescript":
		return typescript.Render(api, typescript.GenInfo{GeneratorVersion: *genVersion, SpecSHA: doc.SpecSHA}, *out)
	case "go":
		return golang.Render(api, golang.GenInfo{GeneratorVersion: *genVersion, SpecSHA: doc.SpecSHA}, *out)
	default:
		return fmt.Errorf("language %q is not implemented yet", *lang)
	}
}

func reportSummary(api *ir.API, specSHA string) {
	ops := 0
	var walk func(r *ir.Resource)
	walk = func(r *ir.Resource) {
		ops += len(r.Operations)
		for _, c := range r.Children {
			walk(c)
		}
	}
	for _, r := range api.Resources {
		walk(r)
	}
	fmt.Printf("%s (api version %s)\n", api.Title, api.APIVersion)
	fmt.Printf("spec sha256: %s\n", specSHA)
	fmt.Printf("resources: %d top-level, operations: %d, schemas: %d\n",
		len(api.Resources), ops, len(api.Schemas))
}
