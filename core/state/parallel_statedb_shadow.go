package state

// ShadowConflictKeys names the reads that currently fail validation, for the
// lab-only conflict stats (blockstm.ShadowConflictKeyer). Slower than
// Validate; called only on the re-execution path when shadow stats are on.
func (s *ParallelStateDB) ShadowConflictKeys() []string {
	diags := s.DiagnoseValidation()
	out := make([]string, 0, len(diags))
	for _, d := range diags {
		if d.Category == "storage" {
			out = append(out, d.Category+" "+d.Addr.Hex()+" "+d.Slot.Hex())
		} else {
			out = append(out, d.Category+" "+d.Addr.Hex())
		}
	}

	return out
}
