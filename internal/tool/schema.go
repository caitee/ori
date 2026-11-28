package tool

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

// CastParams applies safe schema-driven type casting before execution.
func CastParams(params map[string]any, schema map[string]any) map[string]any {
	if schema == nil {
		return params
	}
	if resolveType(schema["type"], params) != "object" {
		return params
	}
	props, _ := schema["properties"].(map[string]any)
	if props == nil {
		return params
	}
	result := make(map[string]any, len(params))
	for k, v := range params {
		if propSchema, ok := props[k].(map[string]any); ok {
			result[k] = castValue(v, propSchema)
		} else {
			result[k] = v
		}
	}
	return result
}

func castValue(val any, schema map[string]any) any {
	if val == nil {
		return nil
	}
	targetType := resolveType(schema["type"], val)
	switch targetType {
	case "integer":
		if n, ok := val.(json.Number); ok {
			if i, ok := numberAsInt(n); ok {
				return i
			}
		}
		if iv, ok := val.(int); ok {
			return iv
		}
		if fv, ok := val.(float64); ok && float64(int(fv)) == fv {
			return int(fv)
		}
		if sv, ok := val.(string); ok {
			if iv, err := strconv.Atoi(sv); err == nil {
				return iv
			}
		}
	case "number":
		switch n := val.(type) {
		case int:
			if f := float64(n); int(f) == n {
				return f
			}
		case json.Number:
			return castNumber(n.String(), n)
		case string:
			return castNumber(n, n)
		}
	case "string":
		if sv, ok := val.(string); ok {
			return sv
		}
		return fmt.Sprintf("%v", val)
	case "boolean":
		if bv, ok := val.(bool); ok {
			return bv
		}
		if sv, ok := val.(string); ok {
			sl := strings.ToLower(sv)
			if sl == "true" || sl == "1" || sl == "yes" {
				return true
			}
			if sl == "false" || sl == "0" || sl == "no" {
				return false
			}
		}
	case "array":
		if av, ok := val.([]any); ok {
			itemSchema, _ := schema["items"].(map[string]any)
			if itemSchema != nil {
				res := make([]any, len(av))
				for i, item := range av {
					res[i] = castValue(item, itemSchema)
				}
				return res
			}
			return av
		}
	case "object":
		if ov, ok := val.(map[string]any); ok {
			return CastParams(ov, schema)
		}
	}
	return val
}

// Prefer an already matching JSON type before coercing a union member.
// A schema without a type (e.g. a reference) leaves values unchanged.
func resolveType(declared, value any) string {
	if name, ok := declared.(string); ok {
		return name
	}
	types, _ := declared.([]any)
	var actual string
	switch v := value.(type) {
	case nil:
		actual = "null"
	case string:
		actual = "string"
	case bool:
		actual = "boolean"
	case int:
		actual = "integer"
	case json.Number:
		actual = "number"
		if _, ok := numberAsInt(v); ok {
			actual = "integer"
		}
	case float64:
		actual = "number"
		if math.Trunc(v) == v {
			actual = "integer"
		}
	case []any:
		actual = "array"
	case map[string]any:
		actual = "object"
	}
	var fallback string
	for _, item := range types {
		name, _ := item.(string)
		if name == actual || (actual == "integer" && name == "number") {
			return name
		}
		if fallback == "" && name != "null" {
			fallback = name
		}
	}
	return fallback
}

// ValidateParams returns a flat list of validation errors. An empty slice
// means "valid".
func ValidateParams(params map[string]any, schema map[string]any) []string {
	if schema == nil {
		return nil
	}
	if resolveType(schema["type"], params) != "object" {
		return nil
	}
	return validateObject(params, schema, "")
}

func validateObject(params map[string]any, schema map[string]any, path string) []string {
	var errors []string
	props, _ := schema["properties"].(map[string]any)
	required, _ := schema["required"].([]any)

	for _, r := range required {
		if rn, ok := r.(string); ok {
			if _, exists := params[rn]; !exists {
				fp := rn
				if path != "" {
					fp = path + "." + rn
				}
				errors = append(errors, fmt.Sprintf("missing required field: %s", fp))
			}
		}
	}

	for k, v := range params {
		if propSchema, ok := props[k].(map[string]any); ok {
			fp := k
			if path != "" {
				fp = path + "." + k
			}
			errors = append(errors, validateValue(v, propSchema, fp)...)
		}
	}
	return errors
}

func validateValue(val any, schema map[string]any, path string) []string {
	var errors []string
	targetType := resolveType(schema["type"], val)
	nullable := schema["nullable"] == true

	if val == nil {
		if nullable || targetType == "null" || schema["type"] == nil {
			return errors
		}
		return append(errors, fmt.Sprintf("%s cannot be null", path))
	}

	switch targetType {
	case "integer":
		if _, ok := val.(int); !ok {
			if sv, ok := val.(string); ok {
				if _, err := strconv.Atoi(sv); err != nil {
					errors = append(errors, fmt.Sprintf("%s must be an integer", path))
				}
			} else {
				errors = append(errors, fmt.Sprintf("%s must be an integer", path))
			}
		}
	case "number":
		switch val.(type) {
		case int, float64, json.Number:
		default:
			errors = append(errors, fmt.Sprintf("%s must be a number", path))
		}
	case "boolean":
		if _, ok := val.(bool); !ok {
			errors = append(errors, fmt.Sprintf("%s must be a boolean", path))
		}
	case "string":
		if _, ok := val.(string); !ok {
			errors = append(errors, fmt.Sprintf("%s must be a string", path))
		}
	case "array":
		av, ok := val.([]any)
		if !ok {
			return append(errors, fmt.Sprintf("%s must be an array", path))
		}
		if itemsSchema, ok := schema["items"].(map[string]any); ok {
			for i, item := range av {
				ip := fmt.Sprintf("%s[%d]", path, i)
				errors = append(errors, validateValue(item, itemsSchema, ip)...)
			}
		}
	case "object":
		ov, ok := val.(map[string]any)
		if !ok {
			return append(errors, fmt.Sprintf("%s must be an object", path))
		}
		errors = append(errors, validateObject(ov, schema, path)...)
	}

	if enum, ok := schema["enum"].([]any); ok {
		found := false
		for _, e := range enum {
			if fmt.Sprintf("%v", e) == fmt.Sprintf("%v", val) {
				found = true
				break
			}
		}
		if !found {
			errors = append(errors, fmt.Sprintf("%s must be one of %v", path, enum))
		}
	}

	if targetType == "integer" || targetType == "number" {
		if min := schema["minimum"]; min != nil && lessThan(val, min) {
			errors = append(errors, fmt.Sprintf("%s must be >= %v", path, min))
		}
		if max := schema["maximum"]; max != nil && lessThan(max, val) {
			errors = append(errors, fmt.Sprintf("%s must be <= %v", path, max))
		}
	}

	if targetType == "string" {
		if sv, ok := val.(string); ok {
			if minLen, ok := schema["minLength"].(int); ok && len(sv) < minLen {
				errors = append(errors, fmt.Sprintf("%s must be at least %d characters", path, minLen))
			}
			if maxLen, ok := schema["maxLength"].(int); ok && len(sv) > maxLen {
				errors = append(errors, fmt.Sprintf("%s must be at most %d characters", path, maxLen))
			}
			if pattern, ok := schema["pattern"].(string); ok {
				if re, err := regexp.Compile(pattern); err == nil && !re.MatchString(sv) {
					errors = append(errors, fmt.Sprintf("%s does not match pattern %s", path, pattern))
				}
			}
		}
	}

	return errors
}

// Keep the usual float64 for number tools when it round-trips to the same
// decimal value. Forward higher-precision JSON numbers without rounding.
func castNumber(text string, original any) any {
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return original
	}
	short := strconv.FormatFloat(value, 'g', -1, 64)
	if short == text || !json.Valid([]byte(text)) {
		return value
	}
	exact, ok := new(big.Rat).SetString(text)
	rounded, comparable := new(big.Rat).SetString(short)
	if ok && comparable && exact.Cmp(rounded) == 0 {
		return value
	}
	return json.Number(text)
}

// Integer tools consume Go ints. Decimal and exponent forms are admissible
// only if their exact mathematical value fits, without rounding through float64.
func numberAsInt(n json.Number) (int, bool) {
	if i, err := strconv.Atoi(n.String()); err == nil {
		return i, true
	}
	if !strings.ContainsAny(n.String(), ".eE") {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(n.String())
	if !ok || !r.IsInt() || !r.Num().IsInt64() {
		return 0, false
	}
	i := r.Num().Int64()
	return int(i), int64(int(i)) == i
}

// Compare bounds exactly, including adjacent integers outside float64 precision.
func lessThan(a, b any) bool {
	left, ok := new(big.Rat).SetString(fmt.Sprint(a))
	if !ok {
		return false
	}
	right, ok := new(big.Rat).SetString(fmt.Sprint(b))
	return ok && left.Cmp(right) < 0
}
