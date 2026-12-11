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

package framework

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	pipelinev1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"
	rrcache "github.com/tektoncd/pipeline/pkg/remoteresolution/resolver/framework/cache"
	resolutioncommon "github.com/tektoncd/pipeline/pkg/resolution/common"
)

type timeoutErrorResolver struct {
	FakeResolver
}

func (*timeoutErrorResolver) GetResolutionTimeout(context.Context, time.Duration, map[string]string) (time.Duration, error) {
	return 0, context.DeadlineExceeded
}

func TestPrepareResolution(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resolver Resolver
		cache    string
		want     time.Duration
		wantErr  error
	}{
		{
			name:     "default without timed resolution",
			resolver: struct{ Resolver }{&FakeResolver{}},
			want:     time.Minute,
		},
		{
			name:     "empty cache mode uses default timeout",
			resolver: &FakeResolver{},
			want:     time.Minute,
		},
		{
			name:     "valid cache mode with custom timeout",
			resolver: &FakeResolver{Timeout: 2 * time.Minute},
			cache:    "always",
			want:     2 * time.Minute,
		},
		{
			name:     "invalid cache mode",
			resolver: &FakeResolver{},
			cache:    "invalid",
			wantErr: &resolutioncommon.InvalidRequestError{
				ResolutionRequestKey: "test/request",
				Message:              "invalid cache mode 'invalid', must be one of: [always never auto] (or empty for default)",
			},
		},
		{
			name:     "timeout configuration error",
			resolver: &timeoutErrorResolver{},
			wantErr:  context.DeadlineExceeded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := &v1beta1.ResolutionRequestSpec{Params: []pipelinev1.Param{{
				Name: rrcache.CacheParam, Value: *pipelinev1.NewStructuredValues(tc.cache),
			}}}

			got, err := prepareResolution(context.Background(), tc.resolver, "test/request", spec)

			if tc.cache == "invalid" {
				var invalid *resolutioncommon.InvalidRequestError
				if !errors.As(err, &invalid) || invalid.ResolutionRequestKey != "test/request" || invalid.Error() != tc.wantErr.Error() {
					t.Fatalf("prepareResolution() error = %v, want %v", err, tc.wantErr)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("prepareResolution() error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("prepareResolution() timeout = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExecuteResolutionErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		spec       v1beta1.ResolutionRequestSpec
		resource   *FakeResolvedResource
		wantDetail string
		invalid    bool
	}{
		{
			name:       "invalid request",
			spec:       v1beta1.ResolutionRequestSpec{Params: []pipelinev1.Param{{Name: FakeParamName}}},
			wantDetail: "missing " + FakeParamName,
			invalid:    true,
		},
		{
			name:       "resolver failure",
			resource:   &FakeResolvedResource{ErrorWith: "remote unavailable"},
			wantDetail: "remote unavailable",
		},
		{
			name:       "malformed resolved data",
			resource:   &FakeResolvedResource{Content: "apiVersion: ["},
			wantDetail: "resolved resource validation error: decoding error:",
		},
		{
			name:       "non Tekton resolved data",
			resource:   &FakeResolvedResource{Content: "apiVersion: v1\nkind: Secret"},
			wantDetail: "resolved resource validation error: resolved data is not of a supported type",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.spec
			if tc.resource != nil {
				spec.Params = []pipelinev1.Param{{Name: FakeParamName, Value: *pipelinev1.NewStructuredValues("value")}}
			}
			resolver := &FakeResolver{ForParam: map[string]*FakeResolvedResource{"value": tc.resource}}

			resource, err := executeResolution(context.Background(), resolver, "test/request", &spec, time.Minute)

			if resource != nil {
				t.Fatalf("executeResolution() resource = %v, want nil", resource)
			}
			if tc.invalid {
				var invalid *resolutioncommon.InvalidRequestError
				if !errors.As(err, &invalid) || invalid.ResolutionRequestKey != "test/request" || invalid.Message != tc.wantDetail {
					t.Fatalf("executeResolution() error = %v, want request validation error", err)
				}
			} else {
				var getErr *resolutioncommon.GetResourceError
				if !errors.As(err, &getErr) || getErr.Key != "test/request" || getErr.ResolverName != FakeResolverName || !strings.Contains(getErr.Original.Error(), tc.wantDetail) {
					t.Fatalf("executeResolution() error = %v, want resource error containing %q", err, tc.wantDetail)
				}
			}
		})
	}
}

type contextResolver struct {
	FakeResolver
}

func (*contextResolver) Resolve(ctx context.Context, _ *v1beta1.ResolutionRequestSpec) (ResolvedResource, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestExecuteResolutionContext(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		cancel  bool
		wantErr error
	}{
		{name: "expired deadline", timeout: -time.Second, wantErr: context.DeadlineExceeded},
		{name: "canceled parent", timeout: time.Minute, cancel: true, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				cancel()
			}

			resource, err := executeResolution(ctx, &contextResolver{}, "test/request", &v1beta1.ResolutionRequestSpec{URL: FakeUrl}, tc.timeout)

			if resource != nil || !errors.Is(err, tc.wantErr) {
				t.Fatalf("executeResolution() = (%v, %v), want (nil, %v)", resource, err, tc.wantErr)
			}
		})
	}
}
