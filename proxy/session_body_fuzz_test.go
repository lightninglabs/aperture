package proxy

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// referenceUnpricedInput reports whether a decoded JSON value holds an input
// unpricedInput must refuse, walking the decoded value rather than the
// tokens. It is only right for bodies without repeated keys.
func referenceUnpricedInput(v any, key string, topLevel bool) bool {
	_, isMap := v.(map[string]any)
	_, isSlice := v.([]any)
	scalar := v != nil && !isMap && !isSlice
	if scalar && strings.EqualFold(key, "file_id") {
		return true
	}
	if v != nil && topLevel &&
		(strings.EqualFold(key, "previous_response_id") ||
			strings.EqualFold(key, "conversation") ||
			strings.EqualFold(key, "context_management") ||
			strings.EqualFold(key, "prediction")) {

		return true
	}
	if s, ok := v.(string); ok && strings.EqualFold(key, "type") &&
		strings.EqualFold(s, "compaction_trigger") {

		return true
	}

	lower := strings.ToLower(key)

	switch v := v.(type) {
	case map[string]any:
		for name, value := range v {
			if referenceUnpricedInput(value, name, false) {
				return true
			}
		}

	case []any:
		for _, value := range v {
			if referenceUnpricedInput(value, key, false) {
				return true
			}
		}

	case string:
		return (lower == "url" || strings.HasSuffix(lower, "_url")) &&
			!strings.HasPrefix(strings.ToLower(v), "data:")
	}

	return false
}

// FuzzUnpricedInput checks that unpricedInput never panics and agrees with a
// walk of the decoded body, wherever in the body a checked field sits.
func FuzzUnpricedInput(f *testing.F) {
	seeds := []string{
		`{"input":[{"content":"hi"}],"previous_response_id":"r"}`,
		`{"a":{"b":true},"c":["https://e/x",["d",{"e":1,"f":null}]]}`,
		`{"m":[{"c":[{"image_url":{"d":{"a":1},"url":"https://x"}}]}]}`,
		`{"m":[{"image_url":{"url":"data:a"}},{"image_url":{"url":"data:b"}}]}`,
		`{"t":[{"headers":{"a":"b"},"server_url":"https://m"}]}`,
		`{"x":{"file_id":null},"y":[{"file_id":"f"}]}`,
		`{"metadata":{"conversation":"c"},"url":["data:x",{"u":1}]}`,
		`{"previou\u017f_response_id":"r"}`,
		`{"properties":{"file_id":{"type":"string"}},"file_id":[1]}`,
		`{"input":[{"type":"message"},{"type":"compaction_trigger"}]}`,
		`{"input":[{"TYPE":"Compaction_Trigger"}]}`,
		`{"context_management":[{"type":"compaction"}],"prediction":null}`,
		`{"metadata":{"prediction":"x","type":"Compaction_Trigger"}}`,
	}
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, body string) {
		if _, ok := topLevelFields([]byte(body)); !ok {
			return
		}

		var decoded map[string]any
		dec := json.NewDecoder(bytes.NewReader([]byte(body)))
		dec.UseNumber()
		if err := dec.Decode(&decoded); err != nil {
			return
		}
		if hasRepeatedKey(t, body) {
			return
		}

		want := false
		for name, value := range decoded {
			if referenceUnpricedInput(value, name, true) {
				want = true
			}
		}

		_, got := unpricedInput([]byte(body))
		if got != want {
			t.Fatalf("unpricedInput(%s) = %v, want %v", body, got,
				want)
		}
	})
}

// hasRepeatedKey reports whether any object in a valid JSON body names a key
// twice.
func hasRepeatedKey(t *testing.T, body string) bool {
	t.Helper()

	dec := json.NewDecoder(strings.NewReader(body))
	type frame struct {
		object bool
		keys   map[string]bool
	}
	var (
		stack     []frame
		expectKey bool
	)
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if len(stack) > 0 && stack[len(stack)-1].object && expectKey {
			if delim, ok := tok.(json.Delim); ok && delim == '}' {
				stack = stack[:len(stack)-1]
				expectKey = len(stack) > 0 &&
					stack[len(stack)-1].object

				continue
			}
			key, _ := tok.(string)
			if stack[len(stack)-1].keys[key] {
				return true
			}
			stack[len(stack)-1].keys[key] = true
			expectKey = false

			continue
		}

		switch tok {
		case json.Delim('{'):
			stack = append(stack, frame{
				object: true, keys: map[string]bool{},
			})
			expectKey = true

			continue

		case json.Delim('['):
			stack = append(stack, frame{})
			expectKey = false

			continue

		case json.Delim(']'):
			stack = stack[:len(stack)-1]
		}
		expectKey = len(stack) > 0 && stack[len(stack)-1].object
	}
}

// TestUnpricedInputUnreadableBody checks that a body unpricedInput cannot walk
// is reported as holding an unpriced input, and that the walk ends.
func TestUnpricedInputUnreadableBody(t *testing.T) {
	bodies := []string{
		`{"a":[1,}`,
		`{"a":[x]}`,
		`{"a":{"b":1`,
		`{"a":1,}`,
		`{"a":1`,
		`["a"]`,
	}
	for _, body := range bodies {
		_, found := unpricedInput([]byte(body))
		if !found {
			t.Fatalf("unpricedInput(%s) found nothing", body)
		}
	}
}
