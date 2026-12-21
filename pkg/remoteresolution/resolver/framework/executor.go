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
	"fmt"
	"time"

	"github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"
	rrcache "github.com/tektoncd/pipeline/pkg/remoteresolution/resolver/framework/cache"
	resolutioncommon "github.com/tektoncd/pipeline/pkg/resolution/common"
)

// defaultMaximumResolutionDuration is the maximum time that a call to
// Resolve may take. A resolver implementing TimedResolution can
// override it.
const defaultMaximumResolutionDuration = time.Minute

// prepareResolution validates framework-wide parameters and determines how long
// the resolver invocation may run.
func prepareResolution(ctx context.Context, resolver Resolver, key string, spec *v1beta1.ResolutionRequestSpec) (time.Duration, error) {
	params := make(map[string]string)
	for _, p := range spec.Params {
		params[p.Name] = p.Value.StringVal
	}

	if cacheMode, exists := params[rrcache.CacheParam]; exists && cacheMode != "" {
		if err := rrcache.Validate(cacheMode); err != nil {
			return 0, &resolutioncommon.InvalidRequestError{
				ResolutionRequestKey: key,
				Message:              err.Error(),
			}
		}
	}

	if timed, ok := resolver.(TimedResolution); ok {
		return timed.GetResolutionTimeout(ctx, defaultMaximumResolutionDuration, params)
	}
	return defaultMaximumResolutionDuration, nil
}

// resolveResult carries the single terminal outcome of a resolver worker
// goroutine: either err is set or resource is set, never both.
type resolveResult struct {
	resource ResolvedResource
	err      error
}

// executeResolution invokes and validates a resolver without persisting its
// result. The caller is responsible for adding request-scoped values to ctx.
func executeResolution(ctx context.Context, resolver Resolver, key string, spec *v1beta1.ResolutionRequestSpec, timeout time.Duration) (ResolvedResource, error) {
	resolutionCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resultChan := make(chan resolveResult, 1)
	go func() {
		resultChan <- asyncResolve(resolutionCtx, resolver, key, spec)
	}()

	select {
	case res := <-resultChan:
		return res.resource, res.err
	case <-resolutionCtx.Done():
		return nil, resolutionCtx.Err()
	}
}

// asyncResolve validates and resolves off the reconcile path and returns
// exactly one result so the worker goroutine cannot send twice.
func asyncResolve(ctx context.Context, resolver Resolver, key string, spec *v1beta1.ResolutionRequestSpec) resolveResult {
	validationError := resolver.Validate(ctx, spec)
	if validationError != nil {
		return resolveResult{err: &resolutioncommon.InvalidRequestError{
			ResolutionRequestKey: key,
			Message:              validationError.Error(),
		}}
	}
	resource, resolveErr := resolver.Resolve(ctx, spec)
	if resolveErr != nil {
		return resolveResult{err: &resolutioncommon.GetResourceError{
			ResolverName: resolver.GetName(ctx),
			Key:          key,
			Original:     resolveErr,
		}}
	}
	if err := ValidateResolvedResource(resource); err != nil {
		return resolveResult{err: &resolutioncommon.GetResourceError{
			ResolverName: resolver.GetName(ctx),
			Key:          key,
			Original:     fmt.Errorf("resolved resource validation error: %w", err),
		}}
	}
	return resolveResult{resource: resource}
}
