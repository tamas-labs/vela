// Package gen holds the code generated from api/openapi.yaml by oapi-codegen:
// the models, the strict server interface and the net/http routing.
//
// Run `make gen` after changing the spec; never edit api.gen.go by hand.
package gen

// oapi-codegen is pinned in tools/go.mod, so that it does not move the
// dependencies of the daemon.
//go:generate go tool -modfile=../../../tools/go.mod oapi-codegen -config oapi-codegen.yaml ../../../api/openapi.yaml
