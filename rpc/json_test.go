package rpc

import (
	"bytes"
	"encoding/json"
	"testing"
)

type responseMarshaler string

func (m responseMarshaler) MarshalJSON() ([]byte, error) { return []byte(m), nil }

func TestResponseUsesMarshalerOutputDirectly(t *testing.T) {
	raw := json.RawMessage(`{"value":"already encoded"}`)
	response := new(jsonrpcMessage).response(raw)

	if &response.Result[0] != &raw[0] {
		t.Fatal("response copied the marshaler output")
	}
}

func TestResponseHandlesNilMarshalerPointer(t *testing.T) {
	var result *responseMarshaler
	response := new(jsonrpcMessage).response(result)

	if response.Error != nil || string(response.Result) != "null" {
		t.Fatalf("unexpected response: result %s, error %v", response.Result, response.Error)
	}
}

func TestResponseRejectsInvalidMarshalerOutput(t *testing.T) {
	response := new(jsonrpcMessage).response(responseMarshaler("{"))

	if response.Error == nil || response.Error.Code != errcodeMarshalError {
		t.Fatalf("expected internal error, got %#v", response.Error)
	}
}

func BenchmarkResponseRawMessage(b *testing.B) {
	raw := json.RawMessage(`{"value":"` + string(bytes.Repeat([]byte{'a'}, 1<<20)) + `"}`)
	msg := new(jsonrpcMessage)
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()

	for b.Loop() {
		_ = msg.response(raw)
	}
}

func TestResponseEscapesMarshalerOutputLikeMarshal(t *testing.T) {
	for _, raw := range []json.RawMessage{
		json.RawMessage("\"\u003c\u003e\u0026\u2028\u2029\""),
		json.RawMessage("\"\u2028\u2029\""),
	} {
		want, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}

		response := new(jsonrpcMessage).response(raw)
		if response.Error != nil || !bytes.Equal(response.Result, want) {
			t.Fatalf("result %s, want %s (error %v)", response.Result, want, response.Error)
		}
	}
}

func TestResponseCompactsMarshalerOutputLikeMarshal(t *testing.T) {
	result := responseMarshaler("{\n  \"value\": \"encoded\"\n}")
	want, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}

	response := new(jsonrpcMessage).response(result)
	if response.Error != nil || !bytes.Equal(response.Result, want) {
		t.Fatalf("result %s, want %s (error %v)", response.Result, want, response.Error)
	}
}

func TestNormalizeMarshalerJSON(t *testing.T) {
	for _, input := range []string{
		" {\"value\":1}",
		"{\n  \"value\": \"<\"\n}",
		"\"\u2028\u2029\"",
		"{\"value\":\"escaped \\\" quote and \\\\ slash\"}",
	} {
		want, err := json.Marshal(responseMarshaler(input))
		if err != nil {
			t.Fatal(err)
		}
		got, err := normalizeMarshalerJSON([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("normalize %q: got %s, want %s", input, got, want)
		}
	}
	if _, err := normalizeMarshalerJSON([]byte("{ ")); err == nil {
		t.Fatal("invalid JSON must fail compaction")
	}
}

func TestHasInsignificantJSONWhitespace(t *testing.T) {
	for _, input := range []string{
		"{\"value\":1} ",
		"{\"value\":1}\t",
		"{\"value\":1}\r",
		"{\"value\":1}\n",
		"{\"value\":\"escaped \\\" quote\"} ",
	} {
		if !hasInsignificantJSONWhitespace([]byte(input)) {
			t.Fatalf("whitespace not detected in %q", input)
		}
	}
	for _, input := range []string{
		"{\"value\":\"a b\\t\\r\\n\"}",
		"{\"value\":\"escaped \\\" quote and \\\\ slash\"}",
	} {
		if hasInsignificantJSONWhitespace([]byte(input)) {
			t.Fatalf("string whitespace treated as insignificant in %q", input)
		}
	}
}

func TestNeedsHTMLEscape(t *testing.T) {
	for _, input := range []string{"<", "\"<\"", "\">\"", "\"&\"", "\"\u2028\"", "\"\u2029\""} {
		if !needsHTMLEscape([]byte(input)) {
			t.Fatalf("escape not detected in %q", input)
		}
	}
	if needsHTMLEscape([]byte(`{"value":"plain ASCII"}`)) {
		t.Fatal("plain ASCII does not need HTML escaping")
	}
}
