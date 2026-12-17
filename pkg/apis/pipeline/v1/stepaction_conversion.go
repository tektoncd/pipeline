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

package v1

import (
	"context"
	"fmt"

	"knative.dev/pkg/apis"
)

var _ apis.Convertible = (*StepAction)(nil)

// ConvertTo implements apis.Convertible
func (*StepAction) ConvertTo(ctx context.Context, sink apis.Convertible) error {
	if apis.IsInDelete(ctx) {
		return nil
	}
	return fmt.Errorf("StepAction conversion is handled by the v1alpha1 hub, got: %T", sink)
}

// ConvertFrom implements apis.Convertible
func (*StepAction) ConvertFrom(ctx context.Context, source apis.Convertible) error {
	if apis.IsInDelete(ctx) {
		return nil
	}
	return fmt.Errorf("StepAction conversion is handled by the v1alpha1 hub, got: %T", source)
}
