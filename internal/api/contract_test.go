package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
)

// specPath is api/openapi.yaml, seen from this package.
const specPath = "../../api/openapi.yaml"

// contract checks requests and responses against api/openapi.yaml. The tests
// of every endpoint send their requests through serve, so a status, header or
// body the spec does not describe fails them. kin-openapi is used only here:
// it is not linked into the daemon.
type contract struct {
	doc    *openapi3.T
	router routers.Router
}

// newContract loads and validates the spec.
func newContract(t testing.TB) *contract {
	t.Helper()
	doc, err := loadSpec(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	router, err := legacy.NewRouter(doc)
	if err != nil {
		t.Fatalf("router of %s: %v", specPath, err)
	}
	return &contract{doc: doc, router: router}
}

// loadSpec loads the spec and validates it as an OpenAPI 3.1 document.
func loadSpec(ctx context.Context) (*openapi3.T, error) {
	loader := openapi3.NewLoader()
	loader.Context = ctx
	doc, err := loader.LoadFromFile(specPath)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", specPath, err)
	}
	if err := doc.Validate(ctx); err != nil {
		return nil, fmt.Errorf("validate %s: %w", specPath, err)
	}
	return doc, nil
}

// serve sends req to h and checks the exchange against the spec with check.
// It returns the recorded response.
func (c *contract) serve(t testing.TB, h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			t.Fatalf("read request body: %v", err)
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	// The handler gets its own copy, so that check sees the request as sent.
	sent := req.Clone(req.Context())
	sent.Body = io.NopCloser(bytes.NewReader(body))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, sent)
	if err := c.check(req, rec); err != nil {
		t.Errorf("%s %s → %d: %v\nresponse: %s", req.Method, req.URL, rec.Code, err, rec.Body)
	}
	return rec
}

// check matches a request and its response against the spec:
//
//   - the route must be in the spec;
//   - the status must be documented for the operation, and the headers and
//     body must match what the spec says for that status;
//   - a request answered with success (below 400) must itself be valid,
//     the API key included: the server must not accept what the spec rejects.
//
// A request the spec rejects may be answered with an error: that is what the
// tests of the error cases send. The body of req must be readable again from
// the start, as serve leaves it.
func (c *contract) check(req *http.Request, rec *httptest.ResponseRecorder) error {
	route, pathParams, err := c.router.FindRoute(req)
	if err != nil {
		return fmt.Errorf("route not in the spec: %w", err)
	}
	ctx := req.Context()
	opts := &openapi3filter.Options{
		IncludeResponseStatus: true,
		MultiError:            true,
		AuthenticationFunc:    requireAPIKey,
	}
	opts.WithCustomSchemaErrorFunc(shortSchemaError)
	in := &openapi3filter.RequestValidationInput{
		Request:    req,
		PathParams: pathParams,
		Route:      route,
		Options:    opts,
	}
	if rec.Code < 400 {
		if err := openapi3filter.ValidateRequest(ctx, in); err != nil {
			return fmt.Errorf("answered with success, but the spec rejects the request: %w", err)
		}
	}
	out := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: in,
		Status:                 rec.Code,
		Header:                 rec.Header(),
		Options:                opts,
	}
	out.SetBodyBytes(rec.Body.Bytes())
	if err := openapi3filter.ValidateResponse(ctx, out); err != nil {
		return fmt.Errorf("response does not match the spec: %w", err)
	}
	return nil
}

// requireAPIKey accepts a request with any X-API-Key header: whether the key
// is right is for the server to tell, the spec only says it must be sent.
func requireAPIKey(_ context.Context, in *openapi3filter.AuthenticationInput) error {
	name := in.SecurityScheme.Name
	if in.RequestValidationInput.Request.Header.Get(name) == "" {
		return fmt.Errorf("no %s header", name)
	}
	return nil
}

// shortSchemaError leaves the schema out of a schema error: by default the
// message carries all of it.
func shortSchemaError(err *openapi3.SchemaError) string {
	return fmt.Sprintf("/%s: %s", strings.Join(err.JSONPointer(), "/"), err.Reason)
}
