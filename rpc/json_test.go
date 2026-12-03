package rpc

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestResponseUsesMarshalerOutputDirectly(t *testing.T) {
	raw := json.RawMessage(`{"value":"already encoded"}`)
	response := new(jsonrpcMessage).response(raw)

	if &response.Result[0] != &raw[0] {
		t.Fatal("response copied the marshaler output")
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
