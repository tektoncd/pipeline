/*
Copyright 2023 The Tekton Authors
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

package v1beta1

import (
	"context"
	"fmt"

	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"

	"knative.dev/pkg/apis"
)

var _ apis.Convertible = (*StepAction)(nil)

// ConvertTo implements apis.Convertible
func (s *StepAction) ConvertTo(ctx context.Context, to apis.Convertible) error {
	if apis.IsInDelete(ctx) {
		return nil
	}
	switch sink := to.(type) {
	case *v1.StepAction:
		sink.ObjectMeta = s.ObjectMeta
		sink.Spec = s.Spec.toV1()
		return nil
	default:
		return fmt.Errorf("unknown version, got: %T", sink)
	}
}

// ConvertTo is retained for compatibility; no conversion is needed between two v1beta1 specs.
func (ss *StepActionSpec) ConvertTo(ctx context.Context, sink *StepActionSpec) error {
	return nil
}

// ConvertFrom implements apis.Convertible
func (s *StepAction) ConvertFrom(ctx context.Context, from apis.Convertible) error {
	if apis.IsInDelete(ctx) {
		return nil
	}
	switch source := from.(type) {
	case *v1.StepAction:
		s.ObjectMeta = source.ObjectMeta
		spec := &source.Spec
		s.Spec = StepActionSpec{
			Description:     spec.Description,
			Image:           spec.Image,
			Command:         spec.Command,
			Args:            spec.Args,
			Env:             spec.Env,
			Script:          spec.Script,
			WorkingDir:      spec.WorkingDir,
			Params:          spec.Params,
			Results:         spec.Results,
			Artifacts:       spec.Artifacts,
			SecurityContext: spec.SecurityContext,
			VolumeMounts:    spec.VolumeMounts,
		}
		return nil
	default:
		return fmt.Errorf("unknown version, got: %T", source)
	}
}

// ConvertFrom is retained for compatibility; no conversion is needed between two v1beta1 specs.
func (ss *StepActionSpec) ConvertFrom(ctx context.Context, source *StepActionSpec) error {
	return nil
}

func (ss *StepActionSpec) toV1() v1.StepActionSpec {
	return v1.StepActionSpec{
		Description:     ss.Description,
		Image:           ss.Image,
		Command:         ss.Command,
		Args:            ss.Args,
		Env:             ss.Env,
		Script:          ss.Script,
		WorkingDir:      ss.WorkingDir,
		Params:          ss.Params,
		Results:         ss.Results,
		Artifacts:       ss.Artifacts,
		SecurityContext: ss.SecurityContext,
		VolumeMounts:    ss.VolumeMounts,
	}
}
