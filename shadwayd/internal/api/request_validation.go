package api

import (
	"errors"
	"net/http"
	"sync"

	"github.com/pb33f/libopenapi"
	validator "github.com/pb33f/libopenapi-validator"
	validatorconfig "github.com/pb33f/libopenapi-validator/config"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/docs"
)

// contractValidator is compiled once per process. The embedded spec never
// changes at runtime, and compiling it walks and hashes every schema: seconds
// per call, and tens of seconds under -race. Building it per handler made the
// conformance suite, which builds a handler per test, outrun its timeout. A
// validator already serves concurrent requests, so sharing one across handlers
// adds no new concurrency.
var contractValidator = sync.OnceValue(compileContractValidator)

func compileContractValidator() validator.Validator {
	doc, docErr := libopenapi.NewDocument(docs.Spec())
	if docErr != nil {
		panic("api: embedded OpenAPI document is invalid")
	}
	v, errs := validator.NewValidator(doc, validatorconfig.WithoutSecurityValidation())
	if len(errs) > 0 {
		panic("api: could not compile embedded OpenAPI validator")
	}
	return v
}

func validateRequests(next http.Handler) http.Handler {
	v := contractValidator()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		valid, _ := v.ValidateHttpRequestSync(r)
		if !valid {
			apierror.Write(w, r, apierror.New(apierror.CodeInvalidRequest,
				"The request does not match the API contract."))
			return
		}
		if r.Body == nil && r.ContentLength > 0 {
			apierror.Write(w, r, apierror.Internal(errors.New("api validation consumed request body")))
			return
		}
		next.ServeHTTP(w, r)
	})
}
