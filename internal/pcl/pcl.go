package pcl

import (
	"fmt"
	"math"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
)

var (
	randFloat64    = rand.Float64
	pclBlockRegex  = regexp.MustCompile(`\{[^{}]*(?:\{[^{}]*\}[^{}]*)*\}`)
	pclTokenRegex  = regexp.MustCompile(`\{?(?:(@)([A-Z0-9_]+)(?:\((.*?)\))?(?::(\d+(?:\.\d+)?))?|(\$)([A-Z0-9_]+)(?:\((.*?)\))?)\}?`)
	inlineTokRegex = regexp.MustCompile(`(?:(@)([A-Z0-9_]+)(?:\((.*?)\))?(?::(\d+(?:\.\d+)?))?|(\$)([A-Z0-9_]+)(?:\((.*?)\))?)`)
)

// ParseFactor parses an optional PCL ratio/factor suffix (e.g. "0.9") into [0.0, 1.0].
// An empty string defaults to 1.0.
func ParseFactor(raw string) (float64, error) {
	if raw == "" {
		return 1.0, nil
	}
	factor, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid factor %q: must be a number between 0.0 and 1.0", raw)
	}
	if math.IsNaN(factor) || math.IsInf(factor, 0) || factor < 0.0 || factor > 1.0 {
		return 0, fmt.Errorf("invalid factor %q: must be between 0.0 and 1.0", raw)
	}
	return factor, nil
}

func shouldEmit(factor float64) bool {
	if factor >= 1.0 {
		return true
	}
	if factor <= 0.0 {
		return false
	}
	return randFloat64() < factor
}

func splitArgs(argString string) []string {
	if argString == "" {
		return nil
	}
	args := strings.Split(argString, ",")
	for i := range args {
		args[i] = strings.TrimSpace(args[i])
	}
	return args
}

// evalTokenMatch evaluates a token regex submatch against ctx, enforcing the optional :n.n
// probability factor on @ macros.
func evalTokenMatch(match []string, ctx PCLContext) (interface{}, bool) {
	var prefix, varName, argString, factorString string
	if match[1] != "" {
		prefix = match[1]
		varName = match[2]
		argString = match[3]
		factorString = match[4]
	} else if match[5] != "" {
		prefix = match[5]
		varName = match[6]
		argString = match[7]
	} else {
		return nil, false
	}

	provider, ok := ctx[prefix+varName]
	if !ok {
		return nil, false
	}

	if prefix == "@" {
		factor, err := ParseFactor(factorString)
		if err != nil {
			factor = 1.0
		}
		if !shouldEmit(factor) {
			return "", true
		}
	}

	return provider(splitArgs(argString)...), true
}

// VariableProvider handles both raw data ($) and formatted macros (@).
// args will be populated if the syntax @MACRO(arg1, arg2) is used.
type VariableProvider func(args ...string) interface{}

// PCLContext maps keys (including $ or @ prefix) to provider functions.
type PCLContext map[string]VariableProvider

// ProcessPhrase is the high-level entry point for the PCL engine.
func ProcessPhrase(input string, ctx PCLContext) (string, error) {
	cache := make(map[string]string)

	// 1. First Pass: Process Logic Blocks {WHEN ...} or {SAY ...} on the raw template
	resolved := input

	for {
		match := pclBlockRegex.FindString(resolved)
		if match == "" {
			break
		}
		content := match[1 : len(match)-1]
		replacement := executePCL(content, ctx, cache)
		resolved = strings.Replace(resolved, match, replacement, 1)
	}

	// 2. Second Pass: Now substitute tokens into the final chosen message string
	finalOutput := pclTokenRegex.ReplaceAllStringFunc(resolved, func(fullMatch string) string {
		match := pclTokenRegex.FindStringSubmatch(fullMatch)
		if val, ok := evalTokenMatch(match, ctx); ok {
			return fmt.Sprintf("%v", val)
		}
		return fullMatch
	})

	return strings.Join(strings.Fields(finalOutput), " "), nil
}

// executePCL determines if a block is a conditional or a direct instruction.
func executePCL(statement string, ctx PCLContext, cache map[string]string) string {
	statement = strings.TrimSpace(statement)
	tokens := tokenizePCL(statement)
	if len(tokens) == 0 {
		return ""
	}

	// Case: Explicit {SAY `text` or $VAR}
	if tokens[0] == "SAY" {
		if len(tokens) > 1 {
			return fmt.Sprintf("%v", resolveValue(tokens[1], ctx, cache))
		}
		return ""
	}

	// Case: Implied SAY via raw injection {$VAR} or {@MACRO}
	if strings.HasPrefix(tokens[0], "$") || strings.HasPrefix(tokens[0], "@") {
		return fmt.Sprintf("%v", resolveValue(tokens[0], ctx, cache))
	}

	// Case: Conditional {WHEN ... SAY ... OTHERWISE ...}
	if tokens[0] == "WHEN" {
		sayIdx := -1
		for i, t := range tokens {
			if t == "SAY" {
				sayIdx = i
				break
			}
		}
		if sayIdx == -1 {
			return ""
		}

		conditionMet := evaluateComplexCondition(tokens[1:sayIdx], ctx, cache)

		// Find OTHERWISE if it exists
		otherwiseIdx := -1
		for i := sayIdx; i < len(tokens); i++ {
			if tokens[i] == "OTHERWISE" {
				otherwiseIdx = i
				break
			}
		}

		if conditionMet {
			return strings.Trim(tokens[sayIdx+1], "`")
		} else if otherwiseIdx != -1 {
			nextPart := tokens[otherwiseIdx+1]
			// Handle nested OTHERWISE {WHEN...}
			if strings.HasPrefix(nextPart, "{") {
				return executePCL(nextPart[1:len(nextPart)-1], ctx, cache)
			}
			// Handle OTHERWISE SAY `...`
			if nextPart == "SAY" && len(tokens) > otherwiseIdx+2 {
				return strings.Trim(tokens[otherwiseIdx+2], "`")
			}
		}
	}

	return ""
}

// resolveValue pulls from the cache or invokes a provider for a specific token.
func resolveValue(token string, ctx PCLContext, cache map[string]string) interface{} {
	// Clean backticks
	clean := strings.Trim(token, "`")

	if strings.HasPrefix(clean, "$") || strings.HasPrefix(clean, "@") {
		if val, ok := cache[clean]; ok {
			return val
		}

		// Fallback regex for parameterized tokens inside WHEN blocks
		m := inlineTokRegex.FindStringSubmatch(clean)
		if val, ok := evalTokenMatch(m, ctx); ok {
			return val
		}
	}
	return clean
}

// evaluateComplexCondition handles logical AND/OR comparisons.
func evaluateComplexCondition(tokens []string, ctx PCLContext, cache map[string]string) bool {
	if len(tokens) == 0 {
		return false
	}
	result := false
	currentOp := "OR"

	for i := 0; i < len(tokens); i += 4 {
		if i+2 >= len(tokens) {
			break
		}

		left := resolveValue(tokens[i], ctx, cache)
		op := tokens[i+1]
		right := resolveValue(tokens[i+2], ctx, cache)

		match := evaluateComparison(left, op, right)

		if currentOp == "AND" {
			result = result && match
		} else {
			result = result || match
		}

		if i+3 < len(tokens) {
			currentOp = tokens[i+3]
		}
	}
	return result
}

func evaluateComparison(left interface{}, op string, right interface{}) bool {
	lStr := fmt.Sprintf("%v", left)
	rStr := fmt.Sprintf("%v", right)
	lVal, errL := strconv.ParseFloat(lStr, 64)
	rVal, errR := strconv.ParseFloat(rStr, 64)

	// If both values are clean numbers, use float comparisons
	if errL == nil && errR == nil {
		switch op {
		case "NE":
			return lVal != rVal
		case "EQ":
			return lVal == rVal
		case "LT":
			return lVal < rVal
		case "LE":
			return lVal <= rVal
		case "GT":
			return lVal > rVal
		case "GE":
			return lVal >= rVal
		}
	}

	// Fallback: If one or both are text/booleans, process via string logic
	switch op {
	case "NE":
		return lStr != rStr
	case "EQ":
		return lStr == rStr
	default:
		// For LT, LE, GT, GE string fallbacks, you can use lexicographical order
		// or default to simple equality if the operator is unsupported
		return lStr == rStr
	}
}

// tokenizePCL splits the statement while respecting backticks and nested braces.
func tokenizePCL(s string) []string {
	var tokens []string
	var current strings.Builder
	inQuotes := false
	depth := 0
	for i := 0; i < len(s); i++ {
		char := s[i]

		// Use backticks for quoting to allow apostrophes like don't
		if char == '`' {
			inQuotes = !inQuotes
			current.WriteByte(char)
			continue
		}

		if !inQuotes {
			if char == '{' {
				depth++
			}
			if char == '}' {
				depth--
			}
		}

		if char == ' ' && !inQuotes && depth == 0 {
			if current.Len() > 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}
		} else {
			current.WriteByte(char)
		}
	}
	if current.Len() > 0 {
		tokens = append(tokens, current.String())
	}
	return tokens
}
