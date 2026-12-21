package chat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// bashTool is the tool whose input's description field is commentary, not
// part of what runs.
const bashTool = "Bash"

// CanonicalToolInput renders a tool call's input as the one string a denied
// action is matched by: the JSON object with keys sorted, no insignificant
// whitespace, HTML characters unescaped, and integer-valued numbers written
// as integers. Every other field is part of the key, so a retry that differs
// in any argument (a sandbox flag, a timeout, one space in a command) is a
// different action. A Bash call's description is the one field dropped: it
// describes the command and changes nothing it does.
//
// The card and the grant match both use this string, computed once from the
// same input, so what the user approves is what is later allowed.
func CanonicalToolInput(tool string, raw json.RawMessage) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", fmt.Errorf("decoding tool input: %w", err)
	}
	if dec.More() {
		return "", errors.New("decoding tool input: trailing data")
	}
	fields, ok := v.(map[string]any)
	if !ok {
		return "", errors.New("tool input is not a JSON object")
	}
	if tool == bashTool {
		delete(fields, "description")
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(normalizeNumbers(fields)); err != nil {
		return "", fmt.Errorf("encoding tool input: %w", err)
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// normalizeNumbers rewrites integer-valued numbers (5, 5.0, 5e0) as the same
// integer, throughout v. Any other number keeps its literal text, so two
// numbers are only ever merged when they are exactly equal.
func normalizeNumbers(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = normalizeNumbers(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = normalizeNumbers(e)
		}
		return out
	case json.Number:
		if r, ok := new(big.Rat).SetString(x.String()); ok && r.IsInt() {
			return json.Number(r.Num().String())
		}
		return x
	}
	return v
}
