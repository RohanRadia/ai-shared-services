package store

import "testing"

func TestSetMergeDocMoveLimit(t *testing.T) {
	if DefaultMergeDocMoveLimit != 0 {
		t.Fatalf("DefaultMergeDocMoveLimit=%d, want 0", DefaultMergeDocMoveLimit)
	}
	prev := MergeDocMoveLimit
	t.Cleanup(func() { MergeDocMoveLimit = prev })

	if MergeDocMoveLimit != 0 {
		t.Fatalf("initial MergeDocMoveLimit=%d, want 0", MergeDocMoveLimit)
	}

	for _, valid := range []int{0, 1, 200, MaxMergeDocMoveLimit} {
		if err := SetMergeDocMoveLimit(valid); err != nil {
			t.Fatalf("SetMergeDocMoveLimit(%d) unexpected err: %v", valid, err)
		}
		if MergeDocMoveLimit != valid {
			t.Fatalf("MergeDocMoveLimit=%d, want %d", MergeDocMoveLimit, valid)
		}
	}

	if err := SetMergeDocMoveLimit(200); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []int{-1, -100, MaxMergeDocMoveLimit + 1, 1_000_000} {
		if err := SetMergeDocMoveLimit(invalid); err == nil {
			t.Errorf("SetMergeDocMoveLimit(%d) succeeded, want error", invalid)
		}
		if MergeDocMoveLimit != 200 {
			t.Fatalf("MergeDocMoveLimit mutated on invalid %d: got %d, want 200", invalid, MergeDocMoveLimit)
		}
	}

	if err := SetMergeDocMoveLimit(0); err != nil {
		t.Fatalf("SetMergeDocMoveLimit(0) must be accepted: %v", err)
	}
	if MergeDocMoveLimit != 0 {
		t.Fatalf("MergeDocMoveLimit=%d, want 0", MergeDocMoveLimit)
	}
}
