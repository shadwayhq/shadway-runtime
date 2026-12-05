package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/pb33f/libopenapi"
)

// Routes resolves a request to the contract operation it calls. It is built
// from the same OpenAPI document the server is generated from, so a route
// here is exactly a route there.
type Routes struct {
	// mux does the matching so precedence follows net/http's rules, the same
	// ones the generated server's ServeMux uses: a literal segment beats a
	// wildcard, so POST /v1/addons/sms/sending_number is never read as
	// POST /v1/addons/{addon_id}/...
	mux        *http.ServeMux
	operations map[string]string // ServeMux pattern → operationId
}

// Route is one resolved request: its operation and the path parameters in
// the order the path declares them.
type Route struct {
	OperationID string
	Params      []Param
}

// Param is one path parameter from a resolved request.
type Param struct {
	Name  string
	Value string
}

// NewRoutes indexes the mutating operations of an OpenAPI document. Reads are
// left out: they are never audited, and leaving them out keeps a GET from
// ever resolving.
func NewRoutes(spec []byte) (*Routes, error) {
	ops, err := MutatingOperations(spec)
	if err != nil {
		return nil, err
	}
	r := &Routes{mux: http.NewServeMux(), operations: make(map[string]string, len(ops))}
	// The mux only reports which pattern matched; the handler never runs.
	noop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, op := range ops {
		pattern := op.Method + " " + op.Path
		r.mux.Handle(pattern, noop)
		r.operations[pattern] = op.OperationID
	}
	return r, nil
}

// Match returns the operation a request calls, and false when it calls no
// mutating operation in the contract.
func (r *Routes) Match(req *http.Request) (Route, bool) {
	_, pattern := r.mux.Handler(req)
	opID, ok := r.operations[pattern]
	if !ok {
		return Route{}, false
	}
	_, template, _ := strings.Cut(pattern, " ")
	return Route{OperationID: opID, Params: pathParams(template, req.URL.EscapedPath())}, true
}

// TargetID picks the id of the thing an operation changed: the last path
// parameter when the path names one (the most specific resource), otherwise
// the id in the JSON response body. It returns "" when neither has one.
func (e Entry) TargetID(route Route, body []byte) string {
	if n := len(route.Params); n > 0 {
		return route.Params[n-1].Value
	}
	return responseID(body, e.responseIDPath())
}

// Operation is one mutating operation in the contract.
type Operation struct {
	Method      string
	Path        string
	OperationID string
}

// MutatingOperations lists every POST, PUT, PATCH, and DELETE operation in an
// OpenAPI document.
func MutatingOperations(spec []byte) ([]Operation, error) {
	doc, err := libopenapi.NewDocument(spec)
	if err != nil {
		return nil, fmt.Errorf("audit: parse contract: %w", err)
	}
	model, err := doc.BuildV3Model()
	if err != nil {
		return nil, fmt.Errorf("audit: build contract model: %w", err)
	}
	if model.Model.Paths == nil {
		return nil, errors.New("audit: contract has no paths")
	}
	var ops []Operation
	for path, item := range model.Model.Paths.PathItems.FromOldest() {
		for method, op := range item.GetOperations().FromOldest() {
			method = strings.ToUpper(method)
			switch method {
			case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			default:
				continue
			}
			if op.OperationId == "" {
				return nil, fmt.Errorf("audit: %s %s has no operationId", method, path)
			}
			ops = append(ops, Operation{Method: method, Path: path, OperationID: op.OperationId})
		}
	}
	return ops, nil
}

// pathParams pairs the {name} segments of a route template with the matching
// segments of the request path. The mux has already matched the two, so they
// have the same number of segments.
func pathParams(template, escapedPath string) []Param {
	tmpl := strings.Split(template, "/")
	path := strings.Split(escapedPath, "/")
	if len(tmpl) != len(path) {
		return nil
	}
	var params []Param
	for i, seg := range tmpl {
		name, ok := strings.CutPrefix(seg, "{")
		if !ok {
			continue
		}
		value, err := url.PathUnescape(path[i])
		if err != nil {
			value = path[i]
		}
		params = append(params, Param{Name: strings.TrimSuffix(name, "}"), Value: value})
	}
	return params
}

// responseID walks keys through a JSON object and returns the string at the
// end, or "" when the body is not JSON or the path is missing. Only this one
// value is ever read out of a response body.
func responseID(body []byte, keys []string) string {
	raw := json.RawMessage(body)
	for _, key := range keys {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return ""
		}
		next, ok := obj[key]
		if !ok {
			return ""
		}
		raw = next
	}
	var id string
	if err := json.Unmarshal(raw, &id); err != nil {
		return ""
	}
	return id
}
