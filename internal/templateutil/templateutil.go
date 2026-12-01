package templateutil

import (
	"fmt"
	"regexp"
	"strings"
)

// ParameterPattern matches template parameters like {{1}}, {{name}}, {{order_id}}
var ParameterPattern = regexp.MustCompile(`\{\{([^}]+)\}\}`)

// isPositionalParam returns true if the parameter name is purely numeric (e.g. "1", "2").
func isPositionalParam(name string) bool {
	for _, c := range name {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(name) > 0
}

// ValidateHeaderParamCount enforces Meta's restriction that a TEXT header may
// contain at most one variable ({{...}}); duplicate references to the same
// variable name still count as one. Callers should only invoke this for
// HeaderType == "TEXT".
func ValidateHeaderParamCount(content string) error {
	names := ExtParamNames(content)
	if len(names) > 1 {
		return fmt.Errorf("header text may contain at most one variable; found %d", len(names))
	}
	return nil
}

// ValidateNoMixedParams checks that content does not mix positional ({{1}}) and
// named ({{name}}) parameters. Returns an error if both types are present.
func ValidateNoMixedParams(content string) error {
	names := ExtParamNames(content)
	if len(names) == 0 {
		return nil
	}

	hasPositional := false
	hasNamed := false
	for _, n := range names {
		if isPositionalParam(n) {
			hasPositional = true
		} else {
			hasNamed = true
		}
		if hasPositional && hasNamed {
			return fmt.Errorf("template cannot mix positional ({{1}}, {{2}}) and named ({{name}}) parameters")
		}
	}
	return nil
}

// ExtParamNames extracts parameter names from template content.
// Supports both positional ({{1}}, {{2}}) and named ({{name}}, {{order_id}}) parameters.
// Returns parameter names in order of first occurrence, without duplicates.
func ExtParamNames(content string) []string {
	matches := ParameterPattern.FindAllStringSubmatch(content, -1)
	if len(matches) == 0 {
		return nil
	}

	seen := make(map[string]bool)
	var names []string
	for _, match := range matches {
		if len(match) > 1 {
			name := strings.TrimSpace(match[1])
			if name != "" && !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return names
}

// ResolveParamsFromMap resolves both positional and named parameters to ordered values
// using a map[string]string parameter source.
func ResolveParamsFromMap(paramNames []string, params map[string]string) []string {
	if len(paramNames) == 0 || len(params) == 0 {
		return nil
	}

	result := make([]string, len(paramNames))
	for i, name := range paramNames {
		// Try named key first
		if val, ok := params[name]; ok {
			result[i] = val
			continue
		}
		// Fall back to positional key (1-indexed)
		key := fmt.Sprintf("%d", i+1)
		if val, ok := params[key]; ok {
			result[i] = val
			continue
		}
		// Default to empty string
		result[i] = ""
	}
	return result
}

// ResolveParams resolves both positional and named parameters to ordered values
// using a map[string]any parameter source (e.g. models.JSONB).
func ResolveParams(bodyContent string, params map[string]any) []string {
	if len(params) == 0 {
		return nil
	}

	paramNames := ExtParamNames(bodyContent)
	if len(paramNames) == 0 {
		return nil
	}

	result := make([]string, len(paramNames))
	for i, name := range paramNames {
		// Try named key first
		if val, ok := params[name]; ok {
			result[i] = fmt.Sprintf("%v", val)
			continue
		}
		// Fall back to positional key (1-indexed)
		key := fmt.Sprintf("%d", i+1)
		if val, ok := params[key]; ok {
			result[i] = fmt.Sprintf("%v", val)
			continue
		}
		// Default to empty string
		result[i] = ""
	}
	return result
}

// ReplaceWithStringParams renders a template body's {{1}} / {{name}}
// placeholders with the values that will be sent for them.
//
// It is the one body renderer (review DUP-06): the send path and the
// campaign preview both use it, so what an agent previews is what the
// customer receives. Each placeholder is looked up by name first and then by
// position (1-indexed), so a template with named placeholders filled from a
// positional list still renders. A placeholder with no value is left as
// written rather than blanked, so a missing parameter is visible.
func ReplaceWithStringParams(content string, params map[string]string) string {
	if content == "" || len(params) == 0 {
		return content
	}

	result := content
	for i, name := range ExtParamNames(content) {
		val, ok := params[name]
		if !ok {
			val, ok = params[fmt.Sprintf("%d", i+1)]
		}
		if !ok {
			continue
		}
		result = ParameterPattern.ReplaceAllStringFunc(result, func(m string) string {
			if strings.TrimSpace(m[2:len(m)-2]) == name {
				return val
			}
			return m
		})
	}
	return result
}

// StringParams converts stored (JSONB) parameter values to the strings
// ReplaceWithStringParams takes.
func StringParams(params map[string]any) map[string]string {
	out := make(map[string]string, len(params))
	for k, v := range params {
		out[k] = fmt.Sprintf("%v", v)
	}
	return out
}
