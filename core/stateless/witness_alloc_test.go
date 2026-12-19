package stateless

import "testing"

func TestWitnessDuplicateAddsDoNotAllocate(t *testing.T) {
	code := make([]byte, 8*1024)
	stateNode := make([]byte, 512)
	witness := &Witness{
		Codes: map[string]struct{}{string(code): {}},
		State: map[string]struct{}{string(stateNode): {}},
	}

	t.Run("code", func(t *testing.T) {
		if got := testing.AllocsPerRun(100, func() { witness.AddCode(code) }); got != 0 {
			t.Fatalf("duplicate AddCode allocated %v times, want 0", got)
		}
	})
	t.Run("state", func(t *testing.T) {
		nodes := map[string][]byte{"node": stateNode}
		if got := testing.AllocsPerRun(100, func() { witness.AddState(nodes) }); got != 0 {
			t.Fatalf("duplicate AddState allocated %v times, want 0", got)
		}
	})
}

func BenchmarkWitnessDuplicateAdds(b *testing.B) {
	b.Run("code/8KiB", func(b *testing.B) {
		code := make([]byte, 8*1024)
		witness := &Witness{Codes: map[string]struct{}{string(code): {}}}
		b.ReportAllocs()
		b.SetBytes(int64(len(code)))
		for b.Loop() {
			witness.AddCode(code)
		}
	})

	b.Run("state/512B", func(b *testing.B) {
		stateNode := make([]byte, 512)
		nodes := map[string][]byte{"node": stateNode}
		witness := &Witness{State: map[string]struct{}{string(stateNode): {}}}
		b.ReportAllocs()
		b.SetBytes(int64(len(stateNode)))
		for b.Loop() {
			witness.AddState(nodes)
		}
	})
}
