// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package serving

import (
	"fmt"
	"net/http"
	"path"
	"strings"
)

// Routes finds the template of a request among those of the configuration.
// The templates are written as the patterns of net/http, without a method:
// "/items/{id}", "/files/{path...}" for what is left of a path, "/static/"
// for everything below it, "/{$}" for the root alone. When several match, the
// most specific one is taken. They name requests, and refuse none.
type Routes struct {
	mux   *http.ServeMux
	names map[string]string // the name of each pattern
}

// NewRoutes reads the templates. It returns nil, which matches nothing, when
// there are none.
func NewRoutes(templates []string) (*Routes, error) {
	if len(templates) == 0 {
		return nil, nil
	}
	routes := &Routes{mux: http.NewServeMux(), names: map[string]string{}}
	for index, template := range templates {
		if err := routes.add(template); err != nil {
			return nil, &RouteError{Index: index, err: err}
		}
	}
	return routes, nil
}

// RouteError is a template that cannot be used.
type RouteError struct {
	Index int
	err   error
}

func (e *RouteError) Error() string { return e.err.Error() }

func (r *Routes) add(template string) (err error) {
	if !strings.HasPrefix(template, "/") || strings.ContainsAny(template, " \t?#") {
		return fmt.Errorf("%q is not a route template, which is a path such as /items/{id}", template)
	}
	// the mux says with a panic that a pattern is malformed, or that two of
	// them match the same paths with neither more specific
	defer func() {
		if problem := recover(); problem != nil {
			err = fmt.Errorf("%q is not a route template that can be used: %v", template, problem)
		}
	}()
	r.mux.Handle(template, http.NotFoundHandler())
	r.names[template] = strings.TrimSuffix(template, "{$}")
	return nil
}

// Match returns the template of a request, or "" when none matches.
func (r *Routes) Match(request *http.Request) string {
	if r == nil {
		return ""
	}
	_, pattern := r.mux.Handler(request)
	// The mux redirects "/static" to "/static/", and answers with the pattern
	// it redirects to; the same for "/static/{$}". Nothing is redirected
	// here, and neither template is one of that path: it has no name.
	below := strings.TrimSuffix(pattern, "{$}")
	requested := request.URL.EscapedPath()
	if strings.HasSuffix(below, "/") && !strings.HasSuffix(requested, "/") &&
		strings.Count(path.Clean("/"+requested), "/") < strings.Count(below, "/") {
		return ""
	}
	return r.names[pattern]
}

// Operation names the call of a request: its method, with its route when it
// has one.
func Operation(method, route string) string {
	if route == "" {
		return method
	}
	return method + " " + route
}
