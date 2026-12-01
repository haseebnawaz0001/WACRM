package main

import "strings"

// Public route matching (SEC-32).
//
// The auth middleware used to carry its own hand-written list of paths that
// skip authentication, next to a route table that also claimed to say which
// routes were public. The two disagreed (the table called the embedded signup
// config public; the middleware required a login), so neither could be trusted
// as the source of truth. Now the middleware asks the table.

// routePattern is one public route split into path segments.
type routePattern struct {
	method   string
	segments []string
}

// publicRoutePatterns is built once from routePermissions.
var publicRoutePatterns = buildPublicRoutePatterns()

func buildPublicRoutePatterns() []routePattern {
	var out []routePattern
	for route, access := range routePermissions {
		if access.kind != accessPublic {
			continue
		}
		method, path, ok := strings.Cut(route, " ")
		if !ok {
			continue
		}
		out = append(out, routePattern{method: method, segments: splitPath(path)})
	}
	return out
}

func splitPath(path string) []string {
	return strings.Split(strings.Trim(path, "/"), "/")
}

// isPublicRoute reports whether a request matches a route the table declares
// public(). A {param} segment matches any one non-empty segment; a {param:*}
// segment matches the rest of the path.
func isPublicRoute(method, path string) bool {
	if method == "HEAD" {
		method = "GET"
	}
	segs := splitPath(path)
	for _, p := range publicRoutePatterns {
		if p.method == method && matchSegments(p.segments, segs) {
			return true
		}
	}
	return false
}

func matchSegments(pattern, path []string) bool {
	for i, ps := range pattern {
		isParam := strings.HasPrefix(ps, "{") && strings.HasSuffix(ps, "}")
		if isParam && strings.HasSuffix(ps, ":*}") {
			return len(path) > i
		}
		if i >= len(path) {
			return false
		}
		if isParam {
			if path[i] == "" {
				return false
			}
			continue
		}
		if ps != path[i] {
			return false
		}
	}
	return len(path) == len(pattern)
}
