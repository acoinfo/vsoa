// Package subpath implements the shared client and server subscription rules.
package subpath

import "strings"

func Normalize(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

// Alternate returns the other spelling of the parent path, with or without
// the trailing slash. Subscribe still records the requested spelling.
func Alternate(path string) string {
	if path == "/" {
		return path
	}
	if trimmed, ok := strings.CutSuffix(path, "/"); ok {
		return trimmed
	}
	return path + "/"
}

func Matches(pattern, topic string) bool {
	return pattern == "/" || pattern == topic || Alternate(pattern) == topic ||
		(strings.HasSuffix(pattern, "/") && strings.HasPrefix(topic, pattern))
}

// RemovalKey prefers the requested subscription. It falls back to the other
// spelling only if the requested spelling has no active record.
func RemovalKey[T any](active map[string]T, path string) string {
	if _, ok := active[path]; !ok {
		if alternate := Alternate(path); alternate != path {
			if _, ok := active[alternate]; ok {
				return alternate
			}
		}
	}
	return path
}
