/*
Copyright 2022 The Tekton Authors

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
	"strings"

	tektonconfig "github.com/tektoncd/pipeline/pkg/apis/config"
	"github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"
	rrclient "github.com/tektoncd/pipeline/pkg/client/resolution/injection/client"
	rrinformer "github.com/tektoncd/pipeline/pkg/client/resolution/injection/informers/resolution/v1beta1/resolutionrequest"
	rrlister "github.com/tektoncd/pipeline/pkg/client/resolution/listers/resolution/v1beta1"
	rrcache "github.com/tektoncd/pipeline/pkg/remoteresolution/resolver/framework/cache"
	"github.com/tektoncd/pipeline/pkg/resolution/common"
	"github.com/tektoncd/pipeline/pkg/tracing"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"
	kubeclient "knative.dev/pkg/client/injection/kube/client"
	secretinformer "knative.dev/pkg/client/injection/kube/informers/core/v1/secret"
	"knative.dev/pkg/configmap"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/logging"
	"knative.dev/pkg/reconciler"
)

// ReconcilerModifier is a func that can access and modify a reconciler
// in the moments before a resolver is started. It allows for
// things like injecting a test clock.
type ReconcilerModifier = func(reconciler *Reconciler)

// NewController returns a knative controller for a Tekton Resolver.
// This sets up a lot of the boilerplate that individual resolvers
// shouldn't need to be concerned with since it's common to all of them.
func NewController(ctx context.Context, resolver Resolver, modifiers ...ReconcilerModifier) func(context.Context, configmap.Watcher) *controller.Impl {
	if err := ValidateResolver(ctx, resolver.GetSelector(ctx)); err != nil {
		panic(err.Error())
	}
	return func(ctx context.Context, cmw configmap.Watcher) *controller.Impl {
		logger := logging.FromContext(ctx)
		kubeclientset := kubeclient.Get(ctx)
		rrclientset := rrclient.Get(ctx)
		rrInformer := rrinformer.Get(ctx)
		secretInformer := secretinformer.Get(ctx)
		tracerProvider := tracing.New(TracerName, logger.Named("tracing"))
		//nolint:contextcheck // OnStore methods do not support context as a parameter.
		tracingConfigStore := configmap.NewUntypedStore(
			"tracing",
			logger.Named("tracing-config-store"),
			configmap.Constructors{tektonconfig.GetTracingConfigName(): tektonconfig.NewTracingFromConfigMap},
			tracerProvider.OnStore(secretInformer.Lister()),
		)
		watchTracingConfigChanges(cmw, tracingConfigStore)

		if err := resolver.Initialize(ctx); err != nil {
			panic(err.Error())
		}

		// The promote path and the informer's event handler below must filter
		// ResolutionRequests with the same selector, or a resolver reconciles
		// requests that are not addressed to it.
		//
		// This is a second GetSelector call: the one validated above runs with
		// a different context and before Initialize, so re-validate the exact
		// value both paths are about to use rather than trusting that the two
		// calls agree. An empty selector here would otherwise widen the
		// promote path back to every ResolutionRequest in the cluster.
		selector := resolver.GetSelector(ctx)
		if err := ValidateResolver(ctx, selector); err != nil {
			panic(err.Error())
		}

		r := &Reconciler{
			LeaderAwareFuncs:           LeaderAwareFuncsWithSelector(rrInformer.Lister(), selector),
			kubeClientSet:              kubeclientset,
			resolutionRequestLister:    rrInformer.Lister(),
			resolutionRequestClientSet: rrclientset,
			resolver:                   resolver,
			tracerProvider:             tracerProvider,
		}

		watchConfigChanges(ctx, r, cmw)
		watchCacheConfigChanges(ctx, r, cmw)

		// TODO(sbwsg): Do better sanitize.
		resolverName := resolver.GetName(ctx)
		resolverName = strings.ReplaceAll(resolverName, "/", "")
		resolverName = strings.ReplaceAll(resolverName, " ", "")

		applyModifiersAndDefaults(ctx, r, modifiers)

		impl := controller.NewContext(ctx, r, controller.ControllerOptions{
			WorkQueueName: "TektonResolverFramework." + resolverName,
			Logger:        logger,
		})

		if _, err := secretInformer.Informer().AddEventHandler(controller.HandleAll(tracerProvider.Handler)); err != nil {
			logging.FromContext(ctx).Panicf("Couldn't register Secret informer event handler: %w", err)
		}

		_, err := rrInformer.Informer().AddEventHandler(cache.FilteringResourceEventHandler{
			FilterFunc: FilterResolutionRequestsBySelector(selector),
			Handler: cache.ResourceEventHandlerFuncs{
				AddFunc: impl.Enqueue,
				UpdateFunc: func(oldObj, newObj interface{}) {
					impl.Enqueue(newObj)
				},
				// TODO(sbwsg): should we deliver delete events
				// to the resolver?
				// DeleteFunc: impl.Enqueue,
			},
		})
		if err != nil {
			logging.FromContext(ctx).Panicf("Couldn't register ResolutionRequest informer event handler: %v", err)
		}

		return impl
	}
}

// watchConfigChanges binds a framework.Resolver to updates on its
// configmap, using knative's configmap helpers. This is only done if
// the resolver implements the framework.ConfigWatcher interface.
func watchTracingConfigChanges(cmw configmap.Watcher, store *configmap.UntypedStore) {
	if defaultingWatcher, ok := cmw.(configmap.DefaultingWatcher); ok {
		defaultingWatcher.WatchWithDefault(corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: tektonconfig.GetTracingConfigName()},
		}, store.OnConfigChanged)
		return
	}
	store.WatchConfigs(cmw)
}

func watchConfigChanges(ctx context.Context, reconciler *Reconciler, cmw configmap.Watcher) {
	if configWatcher, ok := reconciler.resolver.(ConfigWatcher); ok {
		logger := logging.FromContext(ctx)
		resolverConfigName := configWatcher.GetConfigName(ctx)
		if resolverConfigName == "" {
			panic("resolver returned empty config name")
		}
		reconciler.configStore = NewConfigStore(resolverConfigName, logger)
		reconciler.configStore.WatchConfigs(cmw)
	}
}

func watchCacheConfigChanges(ctx context.Context, reconciler *Reconciler, cmw configmap.Watcher) {
	logger := logging.FromContext(ctx)
	cacheInstance := rrcache.Get(ctx)
	cacheConfigName := cacheInstance.GetConfigName(ctx)
	if cacheConfigName == "" {
		logger.Error("failed to setup cache config watcher, cache returned empty config name")
		return
	}

	cacheConfigStore := rrcache.NewCacheConfigStore(cacheConfigName, logger)
	cacheConfigStore.WatchConfigs(cmw)
}

// applyModifiersAndDefaults applies the given modifiers to
// a reconciler and, after doing so, sets any default values for things
// that weren't set by a modifier.
func applyModifiersAndDefaults(ctx context.Context, r *Reconciler, modifiers []ReconcilerModifier) {
	for _, mod := range modifiers {
		mod(r)
	}

	if r.Clock == nil {
		r.Clock = clock.RealClock{}
	}
}

func FilterResolutionRequestsBySelector(selector map[string]string) func(obj interface{}) bool {
	return func(obj interface{}) bool {
		rr, ok := obj.(*v1beta1.ResolutionRequest)
		if !ok {
			return false
		}
		if len(rr.ObjectMeta.Labels) == 0 {
			return false
		}
		for key, val := range selector {
			lookup, has := rr.ObjectMeta.Labels[key]
			if !has {
				return false
			}
			if lookup != val {
				return false
			}
		}
		return true
	}
}

// LeaderAwareFuncs returns the LeaderAwareFuncs for a resolver's reconciler,
// re-enqueueing every ResolutionRequest in the cluster on promotion.
//
// Deprecated: use LeaderAwareFuncsWithSelector. Listing without a selector
// hands every resolver every ResolutionRequest, and since the reconciler has
// no label guard of its own the wrong resolver then fails requests never
// addressed to it. This signature is kept so that callers outside this
// repository keep compiling, and its behaviour is unchanged.
func LeaderAwareFuncs(lister rrlister.ResolutionRequestLister) reconciler.LeaderAwareFuncs {
	return leaderAwareFuncs(lister, labels.Everything())
}

// LeaderAwareFuncsWithSelector returns the LeaderAwareFuncs for a resolver's
// reconciler. On promotion it re-enqueues only the ResolutionRequests this
// resolver is responsible for, matching the labels that
// FilterResolutionRequestsBySelector applies to the informer's event handler,
// so the two paths cannot drift.
//
// An empty selector fails closed and enqueues nothing. labels.SelectorFromSet
// treats an empty set as labels.Everything(), which is the very bug this
// function exists to fix, so it must not be reachable by way of a resolver
// that returns no selector. Callers validate the selector with
// ValidateResolver, which rejects one without a resolution.tekton.dev/type
// label; failing closed here is the second line of defence.
func LeaderAwareFuncsWithSelector(lister rrlister.ResolutionRequestLister, selector map[string]string) reconciler.LeaderAwareFuncs {
	return leaderAwareFuncs(lister, promotionSelector(selector))
}

// promotionSelector converts a resolver's label set into the selector the
// promote path lists with, mapping the empty set to labels.Nothing() rather
// than to labels.Everything().
func promotionSelector(selector map[string]string) labels.Selector {
	if len(selector) == 0 {
		return labels.Nothing()
	}
	return labels.SelectorFromSet(selector)
}

func leaderAwareFuncs(lister rrlister.ResolutionRequestLister, selector labels.Selector) reconciler.LeaderAwareFuncs {
	return reconciler.LeaderAwareFuncs{
		PromoteFunc: func(bkt reconciler.Bucket, enq func(reconciler.Bucket, types.NamespacedName)) error {
			all, err := lister.List(selector)
			if err != nil {
				return err
			}
			for _, elt := range all {
				enq(bkt, types.NamespacedName{
					Namespace: elt.GetNamespace(),
					Name:      elt.GetName(),
				})
			}
			return nil
		},
	}
}

// ErrMissingTypeSelector is returned when a resolver does not return
// a selector with a type label from its GetSelector method.
var ErrMissingTypeSelector = fmt.Errorf("invalid resolver: minimum selector must include %q", common.LabelKeyResolverType)

func ValidateResolver(ctx context.Context, sel map[string]string) error {
	if sel == nil {
		return ErrMissingTypeSelector
	}
	if sel[common.LabelKeyResolverType] == "" {
		return ErrMissingTypeSelector
	}
	return nil
}
