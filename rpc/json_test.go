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
	raw := json.RawMessage("\"\u003c\u003e\u0026\u2028\u2029\"")
	want, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}

	response := new(jsonrpcMessage).response(raw)
	if response.Error != nil || !bytes.Equal(response.Result, want) {
		t.Fatalf("result %s, want %s (error %v)", response.Result, want, response.Error)
	}
}
