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
	"fmt"
	"os"
	"strconv"
	"strings"
)

// InlineBudgetTracker tracks the pod-wide inline artifact budget using a
// shared file. Steps in a Pod run sequentially, so no locking is needed.
type InlineBudgetTracker struct {
	budgetFile string
	limit      int
	consumed   int
}

// NewInlineBudgetTracker creates a tracker that reads existing consumption
// from budgetFile and enforces a pod-wide limit on inline artifact bytes.
// An absent file is treated as 0 usage. Any other read error (e.g.
// permission denied when steps run as different UIDs) is returned so the
// caller can fail rather than silently resetting the budget.
func NewInlineBudgetTracker(budgetFile string, limit int) (*InlineBudgetTracker, error) {
	t := &InlineBudgetTracker{
		budgetFile: budgetFile,
		limit:      limit,
	}
	data, err := os.ReadFile(budgetFile)
	if err != nil {
		if os.IsNotExist(err) {
			return t, nil
		}
		return nil, fmt.Errorf("reading inline budget file %s: %w", budgetFile, err)
	}
	n, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
	if parseErr != nil || n < 0 {
		return nil, fmt.Errorf("corrupt inline budget file %s: %w", budgetFile, parseErr)
	}
	t.consumed = n
	return t, nil
}

// TryConsume attempts to reserve size bytes from the pod budget.
// Returns true if the reservation succeeded, false if it would exceed the limit.
// On success the consumed total is persisted to the budget file so subsequent
// steps see the updated value.
func (t *InlineBudgetTracker) TryConsume(size int) (bool, error) {
	if t.consumed+size > t.limit {
		return false, nil
	}
	t.consumed += size
	if err := t.persist(); err != nil {
		t.consumed -= size
		return false, err
	}
	return true, nil
}

// Refund releases size bytes previously reserved by TryConsume.
// Used when an artifact was accepted into the budget but later falls back
// to OCI because the encoded termination message would overflow.
func (t *InlineBudgetTracker) Refund(size int) error {
	if size <= 0 {
		return nil
	}
	t.consumed -= size
	if t.consumed < 0 {
		t.consumed = 0
	}
	return t.persist()
}

func (t *InlineBudgetTracker) persist() error {
	content := []byte(strconv.Itoa(t.consumed))

	// If the file already has world-readable/writable permissions, write
	// directly. This avoids calling Chmod on a file we don't own — a
	// non-owner can write to a 0666 file but cannot chmod it.
	if info, err := os.Stat(t.budgetFile); err == nil && info.Mode().Perm() == 0o666 {
		return os.WriteFile(t.budgetFile, content, 0o666) // #nosec G306 -- must be world-writable for cross-UID steps in a pod
	}

	// New file (or one with wrong permissions that we own): write first,
	// then Chmod to ensure 0666 despite the process umask.
	if err := os.WriteFile(t.budgetFile, content, 0o666); err != nil { // #nosec G306 -- must be world-writable for cross-UID steps in a pod
		return fmt.Errorf("writing inline budget file %s: %w", t.budgetFile, err)
	}
	if err := os.Chmod(t.budgetFile, 0o666); err != nil {
		return fmt.Errorf("setting permissions on inline budget file %s: %w", t.budgetFile, err)
	}
	return nil
}

// Remaining returns the number of bytes still available for inlining.
func (t *InlineBudgetTracker) Remaining() int {
	r := t.limit - t.consumed
	if r < 0 {
		return 0
	}
	return r
}

// Consumed returns the total bytes consumed so far.
func (t *InlineBudgetTracker) Consumed() int {
	return t.consumed
}

// InlineBudgetExceededError is returned when an artifact exceeds both the
// inline budget and has no backend to fall back to.
type InlineBudgetExceededError struct {
	ArtifactName string
	ArtifactSize int64
	Remaining    int
}

func (e *InlineBudgetExceededError) Error() string {
	return fmt.Sprintf("artifact %q (%d bytes) exceeds remaining pod inline budget (%d bytes) and no storage backend is configured",
		e.ArtifactName, e.ArtifactSize, e.Remaining)
}
