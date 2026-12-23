/*
Copyright 2026 The Tekton Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package entrypoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustNewTracker(t *testing.T, file string, limit int) *InlineBudgetTracker {
	t.Helper()
	bt, err := NewInlineBudgetTracker(file, limit)
	if err != nil {
		t.Fatalf("NewInlineBudgetTracker(%s, %d) failed: %v", file, limit, err)
	}
	return bt
}

func mustConsume(t *testing.T, bt *InlineBudgetTracker, size int) {
	t.Helper()
	ok, err := bt.TryConsume(size)
	if err != nil {
		t.Fatalf("TryConsume(%d) error: %v", size, err)
	}
	if !ok {
		t.Fatalf("TryConsume(%d) should succeed", size)
	}
}

func TestInlineBudgetTracker_BasicConsumption(t *testing.T) {
	f := filepath.Join(t.TempDir(), "budget")
	bt := mustNewTracker(t, f, 2048)

	if bt.Remaining() != 2048 {
		t.Errorf("Remaining() = %d, want 2048", bt.Remaining())
	}
	if bt.Consumed() != 0 {
		t.Errorf("Consumed() = %d, want 0", bt.Consumed())
	}

	mustConsume(t, bt, 1000)
	if bt.Remaining() != 1048 {
		t.Errorf("Remaining() = %d, want 1048", bt.Remaining())
	}
	if bt.Consumed() != 1000 {
		t.Errorf("Consumed() = %d, want 1000", bt.Consumed())
	}
}

func TestInlineBudgetTracker_ExceedsLimit(t *testing.T) {
	f := filepath.Join(t.TempDir(), "budget")
	bt := mustNewTracker(t, f, 100)

	ok, err := bt.TryConsume(101)
	if err != nil {
		t.Fatalf("TryConsume(101) error: %v", err)
	}
	if ok {
		t.Fatal("TryConsume(101) should fail with limit 100")
	}
	if bt.Consumed() != 0 {
		t.Errorf("Consumed() should be 0 after failed consume, got %d", bt.Consumed())
	}
}

func TestInlineBudgetTracker_ExactLimit(t *testing.T) {
	f := filepath.Join(t.TempDir(), "budget")
	bt := mustNewTracker(t, f, 100)

	mustConsume(t, bt, 100)

	ok, err := bt.TryConsume(1)
	if err != nil {
		t.Fatalf("TryConsume(1) error: %v", err)
	}
	if ok {
		t.Fatal("TryConsume(1) should fail after budget exhausted")
	}
	if bt.Remaining() != 0 {
		t.Errorf("Remaining() = %d, want 0", bt.Remaining())
	}
}

func TestInlineBudgetTracker_PersistsAcrossInstances(t *testing.T) {
	f := filepath.Join(t.TempDir(), "budget")

	bt1 := mustNewTracker(t, f, 2048)
	mustConsume(t, bt1, 1000)

	bt2 := mustNewTracker(t, f, 2048)
	if bt2.Consumed() != 1000 {
		t.Errorf("step 2: Consumed() = %d, want 1000", bt2.Consumed())
	}
	if bt2.Remaining() != 1048 {
		t.Errorf("step 2: Remaining() = %d, want 1048", bt2.Remaining())
	}

	mustConsume(t, bt2, 1000)

	ok, err := bt2.TryConsume(100)
	if err != nil {
		t.Fatalf("TryConsume(100) error: %v", err)
	}
	if ok {
		t.Fatal("step 2: TryConsume(100) should fail with only 48 remaining")
	}

	bt3 := mustNewTracker(t, f, 2048)
	if bt3.Consumed() != 2000 {
		t.Errorf("step 3: Consumed() = %d, want 2000", bt3.Consumed())
	}
}

func TestInlineBudgetTracker_NoFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "nonexistent", "budget")
	bt := mustNewTracker(t, f, 2048)

	if bt.Consumed() != 0 {
		t.Errorf("Consumed() = %d, want 0 when file doesn't exist", bt.Consumed())
	}
	if bt.Remaining() != 2048 {
		t.Errorf("Remaining() = %d, want 2048", bt.Remaining())
	}
}

func TestInlineBudgetTracker_CorruptFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "budget")
	if err := os.WriteFile(f, []byte("not-a-number"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := NewInlineBudgetTracker(f, 2048)
	if err == nil {
		t.Fatal("expected error for corrupt budget file")
	}
	if !strings.Contains(err.Error(), "corrupt") {
		t.Errorf("expected 'corrupt' in error, got: %v", err)
	}
}

func TestInlineBudgetTracker_NegativeValueInFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "budget")
	if err := os.WriteFile(f, []byte("-100"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := NewInlineBudgetTracker(f, 2048)
	if err == nil {
		t.Fatal("expected error for negative value in budget file")
	}
}

func TestInlineBudgetTracker_UnreadableFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "budget")
	if err := os.WriteFile(f, []byte("2048"), 0o000); err != nil {
		t.Fatal(err)
	}

	_, err := NewInlineBudgetTracker(f, 2048)
	if err == nil {
		t.Fatal("expected error for unreadable budget file")
	}
	if !strings.Contains(err.Error(), "reading inline budget") {
		t.Errorf("expected 'reading inline budget' in error, got: %v", err)
	}
}

func TestInlineBudgetTracker_Refund(t *testing.T) {
	f := filepath.Join(t.TempDir(), "budget")
	bt := mustNewTracker(t, f, 2048)

	mustConsume(t, bt, 1500)
	if err := bt.Refund(1500); err != nil {
		t.Fatalf("Refund(1500) error: %v", err)
	}
	if bt.Consumed() != 0 {
		t.Errorf("Consumed() = %d, want 0 after full refund", bt.Consumed())
	}
	if bt.Remaining() != 2048 {
		t.Errorf("Remaining() = %d, want 2048 after full refund", bt.Remaining())
	}

	// Refund should persist for the next step
	bt2 := mustNewTracker(t, f, 2048)
	if bt2.Consumed() != 0 {
		t.Errorf("step 2: Consumed() = %d, want 0 after persisted refund", bt2.Consumed())
	}

	// Over-refund clamps to zero
	mustConsume(t, bt2, 100)
	if err := bt2.Refund(500); err != nil {
		t.Fatalf("Refund(500) error: %v", err)
	}
	if bt2.Consumed() != 0 {
		t.Errorf("Consumed() = %d, want 0 after over-refund", bt2.Consumed())
	}
}

func TestInlineBudgetTracker_MultiUIDSteps(t *testing.T) {
	f := filepath.Join(t.TempDir(), "budget")

	// --- Step 1 (UID 1000): inlines a 500-byte artifact ---
	step1 := mustNewTracker(t, f, 2048)
	mustConsume(t, step1, 500)

	if step1.Consumed() != 500 {
		t.Fatalf("step1: Consumed() = %d, want 500", step1.Consumed())
	}

	// Verify the budget file is world-readable/writable (0666) so a
	// subsequent step running as a different UID can read and update it.
	info, err := os.Stat(f)
	if err != nil {
		t.Fatalf("stat budget file after step 1: %v", err)
	}
	perm := info.Mode().Perm()
	if perm != 0o666 {
		t.Errorf("budget file permissions = %o, want 0666 (world-readable/writable for multi-UID steps)", perm)
	}

	// --- Step 2 (UID 2000): reads step 1's budget, inlines another artifact ---
	// A different UID must be able to: (1) read the file, (2) parse consumed
	// bytes, and (3) write an updated value back.
	step2, err := NewInlineBudgetTracker(f, 2048)
	if err != nil {
		t.Fatalf("step2: NewInlineBudgetTracker should succeed reading file written by step 1: %v", err)
	}
	if step2.Consumed() != 500 {
		t.Errorf("step2: Consumed() = %d, want 500 (carried over from step 1)", step2.Consumed())
	}
	if step2.Remaining() != 1548 {
		t.Errorf("step2: Remaining() = %d, want 1548", step2.Remaining())
	}

	mustConsume(t, step2, 1000)

	// Verify file permissions are preserved after step 2 writes.
	info, err = os.Stat(f)
	if err != nil {
		t.Fatalf("stat budget file after step 2: %v", err)
	}
	perm = info.Mode().Perm()
	if perm != 0o666 {
		t.Errorf("budget file permissions after step 2 = %o, want 0666", perm)
	}

	// --- Step 3 (UID 3000): reads cumulative budget from both prior steps ---
	step3, err := NewInlineBudgetTracker(f, 2048)
	if err != nil {
		t.Fatalf("step3: NewInlineBudgetTracker should succeed: %v", err)
	}
	if step3.Consumed() != 1500 {
		t.Errorf("step3: Consumed() = %d, want 1500 (500 from step 1 + 1000 from step 2)", step3.Consumed())
	}
	if step3.Remaining() != 548 {
		t.Errorf("step3: Remaining() = %d, want 548", step3.Remaining())
	}

	// Step 3 trying to exceed the remaining budget should fail gracefully.
	ok, err := step3.TryConsume(600)
	if err != nil {
		t.Fatalf("step3: TryConsume(600) error: %v", err)
	}
	if ok {
		t.Error("step3: TryConsume(600) should fail with only 548 remaining")
	}
}

func TestInlineBudgetExceededError_Error(t *testing.T) {
	err := &InlineBudgetExceededError{
		ArtifactName: "sbom",
		ArtifactSize: 2048,
		Remaining:    500,
	}
	msg := err.Error()
	if msg == "" {
		t.Fatal("expected non-empty error message")
	}
}
