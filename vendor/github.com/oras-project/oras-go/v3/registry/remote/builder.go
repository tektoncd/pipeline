/*
Copyright The ORAS Authors.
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

package remote

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/oras-project/oras-go/v3/registry/remote/internal/urlutil"
	"github.com/oras-project/oras-go/v3/registry/remote/policy"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
	"github.com/oras-project/oras-go/v3/registry/remote/retry"
)

// ClientBuilder creates auth.Client instances from registry properties.
// It handles TLS configuration, retry policies, caching, and credential
// resolution for connecting to container registries.
//
// Blob-upload requests that carry content default to HTTP/1.1 so they are not
// limited by HTTP/2 flow-control windows on some registries. Other requests
// still negotiate HTTP/2 when the base transport and server support it. Set
// [properties.Transport.UploadHTTPVersion] to "2" to send those uploads over
// HTTP/2 as well. The default applies only to clients built by ClientBuilder;
// [auth.DefaultClient] and a caller-supplied Client are unchanged.
type ClientBuilder struct {
	// BaseTransport is the underlying HTTP transport.
	// If nil, http.DefaultTransport is used.
	//
	// With no CA, client certificate, or Insecure set, this transport is used
	// as it is, including its TLS configuration. A client certificate on it is
	// then also sent to hosts the registry redirects to. Settings that do
	// change TLS, and the HTTP/1.1 upload transport, are cloned and cached.
	// See [ClientBuilder.Build] for how long those pools and the certificate
	// files they were built from live.
	BaseTransport http.RoundTripper

	// RetryPolicy returns a retry policy for HTTP requests.
	// If nil, retry.DefaultPolicy is used.
	RetryPolicy func() retry.Policy

	// CacheFactory creates a cache for the given registry.
	// If nil, a new cache is created for each registry.
	CacheFactory func(registry string) auth.Cache

	// CredentialStore is used to resolve credentials when not specified
	// in the registry properties.
	// If nil, no credential store fallback is used.
	CredentialStore credentials.Getter

	// UserAgent is the User-Agent header value for HTTP requests.
	// If empty, no User-Agent header is set.
	UserAgent string

	// TokenFetcher is an optional custom token fetcher.
	// If nil, the default token fetching behavior is used.
	TokenFetcher auth.TokenFetcher

	// PolicyEvaluator is an optional policy evaluator for allow/deny decisions.
	// If set, repositories created by NewRepository will
	// automatically enforce policy on read/write operations.
	//
	// One PolicyEvaluator is safe to share across every repository created
	// by ClientBuilder. When configured with a verifier created by
	// signature.NewSignedByVerifierFromConfig, lookaside storage is resolved
	// dynamically per scope, failing closed on unconfigured scopes. Signatures
	// are looked up by the primary repository scope, even when content is
	// served from a mirror.
	PolicyEvaluator *policy.Evaluator

	// Logger enables HTTP request/response debug logging when non-nil.
	// Logging sits inside retry's Base transport so each retry attempt is
	// logged individually. If nil, no logging transport is added. Logger is also
	// used for registry warnings when WarningLogger is nil. Use slog.Default()
	// to log to the default handler.
	Logger *slog.Logger

	// SensitiveHeaders lists additional HTTP header names whose values are
	// scrubbed from the debug log, for example custom authentication headers.
	// Authorization, Cookie, Proxy-Authorization and Set-Cookie are always
	// scrubbed. Names are matched case-insensitively. It only has an effect
	// when Logger is non-nil.
	SensitiveHeaders []string

	// WarningLogger logs registry warnings at slog.LevelWarn, deduplicated per
	// registry. If nil, Logger is used for backward compatibility. If both are
	// nil, warnings are not logged.
	WarningLogger *slog.Logger

	mu                 sync.Mutex
	transportCacheBase transportBaseID
	transportCache     map[transportCacheKey]http.RoundTripper
}

// transportCacheKey identifies a cached connection pool. It is the effective
// TLS settings (insecure, CA paths, client cert and key paths) plus whether
// blob uploads are forced to HTTP/1.1. clearClientCert marks the
// no-certificate fallback, which overlays TLS even when nothing else changes
// so an inherited GetClientCertificate is not sent to redirect hosts.
type transportCacheKey struct {
	insecure        bool
	caCert          string
	caCerts         string
	cert            string
	key             string
	upload          string
	clearClientCert bool
}

// transportBaseID is the identity of a pointer BaseTransport. Replacing that
// pointer drops the cache. Non-pointer transports, such as functions, are not
// cached: their identity cannot be compared without treating different values
// that share a code pointer as the same transport.
type transportBaseID struct {
	typ reflect.Type
	ptr uintptr
}

// NewClientBuilder creates a new ClientBuilder with default settings.
func NewClientBuilder() *ClientBuilder {
	return &ClientBuilder{
		BaseTransport: http.DefaultTransport,
		RetryPolicy:   func() retry.Policy { return retry.DefaultPolicy },
		CacheFactory:  func(registry string) auth.Cache { return auth.NewCache() },
	}
}

// Build creates an auth.Client for the given registry properties.
//
// The client does not enforce PolicyEvaluator. Use [ClientBuilder.NewRepository]
// or [ClientBuilder.NewRegistry] to apply the policy.
//
// Clients built with the same TLS settings and upload HTTP version share a
// connection pool. CA and client-certificate files are read when a pool is
// first created for those paths; later builds reuse that pool and do not read
// the files again. Pools remain until the builder is discarded or a pointer
// [ClientBuilder.BaseTransport] is replaced, and they are not evicted. Changing
// fields on that same pointer is not detected and does not drop the cache.
// Closing idle connections on one client does not drain a pool that other
// clients still use. A BaseTransport that is not a pointer is not cached. Do
// not change BaseTransport concurrently with Build.
func (b *ClientBuilder) Build(props *properties.Registry) (*auth.Client, error) {
	if props == nil {
		return nil, fmt.Errorf("registry properties cannot be nil")
	}

	// Build transport with TLS. Cloned connection pools are reused across builds.
	transport, err := b.cachedTransport(props.Transport, false)
	if err != nil {
		return nil, fmt.Errorf("failed to configure TLS: %w", err)
	}
	transport, err = b.scopeToRegistryOrigin(props, transport)
	if err != nil {
		return nil, fmt.Errorf("failed to configure TLS: %w", err)
	}

	// Build HTTP client with retry
	httpClient := b.buildHTTPClient(transport)

	// Build credential function
	credentialFunc := b.buildCredentialFunc(props)

	// Build headers
	header := b.buildHeader(props.Transport)

	// Build cache
	var cache auth.Cache
	if b.CacheFactory != nil {
		cache = b.CacheFactory(props.Reference.Registry)
	} else {
		cache = auth.NewCache()
	}

	// Create auth client
	client := &auth.Client{
		Client:               httpClient,
		Header:               header,
		CredentialFunc:       credentialFunc,
		Cache:                cache,
		TokenFetcher:         b.tokenFetcher(props, httpClient, header),
		BlockedRealmPrefixes: slices.Clone(props.Attributes.BlockedRealmPrefixes),
	}

	return client, nil
}

// tokenFetcher resolves the token acquisition strategy for a registry.
//
// An explicitly configured ClientBuilder.TokenFetcher wins: it is the caller
// speaking directly, whereas the registry properties come from a config file.
// Otherwise a distribution-spec flow requested via registries.conf is honoured
// by handing the client a composite fetcher in legacy mode, and an OAuth2 flow
// by handing it one that does not fall back to the distribution spec. A nil
// result leaves the client on its own default, which is OAuth2 with a fallback
// to the distribution spec.
func (b *ClientBuilder) tokenFetcher(props *properties.Registry, client *http.Client, header http.Header) auth.TokenFetcher {
	if b.TokenFetcher != nil {
		return b.TokenFetcher
	}
	switch props.Attributes.TokenFlow {
	case properties.TokenFlowDistribution:
		return auth.NewCompositeTokenFetcher(client, header, "", true)
	case properties.TokenFlowOAuth2:
		fetcher := auth.NewCompositeTokenFetcher(client, header, "", false)
		fetcher.StrictOAuth2 = true
		return fetcher
	}
	return nil
}

// buildTLSConfig creates a TLS configuration from transport properties.
// It returns nil when the properties do not change TLS, so the base transport
// and its connection pool can be used as they are.
func (b *ClientBuilder) buildTLSConfig(transport properties.Transport) (*tls.Config, error) {
	if !transportNeedsTLSConfig(transport) {
		return nil, nil
	}

	tlsConfig := &tls.Config{
		InsecureSkipVerify: transport.Insecure,
	}

	// Collect all CA certificate paths.
	var caPaths []string
	if transport.CACert != "" {
		caPaths = append(caPaths, transport.CACert)
	}
	caPaths = append(caPaths, transport.CACerts...)

	if len(caPaths) > 0 {
		// containers-certs.d CAs are trusted in addition to the system roots,
		// as containers/image and Docker do, so a redirect to a publicly
		// trusted host still verifies. An explicit CACert replaces them.
		var caCertPool *x509.CertPool
		if transport.CACert != "" {
			caCertPool = x509.NewCertPool()
		} else {
			systemPool, err := x509.SystemCertPool()
			if err != nil {
				return nil, fmt.Errorf("failed to load system cert pool: %w", err)
			}
			caCertPool = systemPool
		}
		for _, p := range caPaths {
			caCert, err := os.ReadFile(p)
			if err != nil {
				return nil, fmt.Errorf("failed to read CA certificate %s: %w", p, err)
			}
			if !caCertPool.AppendCertsFromPEM(caCert) {
				return nil, fmt.Errorf("failed to parse CA certificate %s", p)
			}
		}
		tlsConfig.RootCAs = caCertPool
	}

	// Load client certificate if specified
	if transport.Cert != "" && transport.Key != "" {
		cert, err := tls.LoadX509KeyPair(transport.Cert, transport.Key)
		if err != nil {
			return nil, fmt.Errorf("failed to load client certificate: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}

	return tlsConfig, nil
}

// buildTransport creates an HTTP transport with TLS config.
// When the base is an *http.Transport and uploadHTTPVersion is not "2",
// blob-upload requests that carry content are routed to an HTTP/1.1-only clone.
// The router sits inside retry's Base so every attempt is routed and logged.
// A nil tlsConfig leaves the base transport unchanged.
// buildTransport does not use the builder's transport cache; Build does.
func (b *ClientBuilder) buildTransport(tlsConfig *tls.Config, uploadHTTPVersion string) http.RoundTripper {
	base := b.baseTransport()
	return b.wrapTransport(pooledTransport(base, tlsConfig, uploadHTTPVersion))
}

// cachedTransport returns a transport for these properties, reusing a cached
// connection pool when one was already built for the same settings.
// clearClientCert forces a TLS overlay that drops an inherited client
// certificate. The no-certificate fallback sets it so redirect hosts do not
// receive BaseTransport's GetClientCertificate.
func (b *ClientBuilder) cachedTransport(transport properties.Transport, clearClientCert bool) (http.RoundTripper, error) {
	key := newTransportCacheKey(transport)
	key.clearClientCert = clearClientCert
	if pooled, ok := b.loadTransport(key); ok {
		return b.wrapTransport(pooled), nil
	}

	tlsConfig, err := b.buildTLSConfig(transport)
	if err != nil {
		return nil, err
	}
	if clearClientCert && tlsConfig == nil {
		// No CA, certificate, or Insecure remains, but the overlay must still
		// run so GetClientCertificate from BaseTransport is cleared.
		tlsConfig = &tls.Config{}
	}

	b.mu.Lock()
	base := b.baseTransport()
	if pooled, ok := b.loadTransportLocked(key); ok {
		b.mu.Unlock()
		return b.wrapTransport(pooled), nil
	}
	b.mu.Unlock()

	pooled := pooledTransport(base, tlsConfig, transport.UploadHTTPVersion)
	pooled = b.storeTransport(key, base, pooled)
	return b.wrapTransport(pooled), nil
}

// pooledTransport applies tlsConfig and the upload HTTP version to base.
// The *http.Transport values it returns own the connection pools.
func pooledTransport(base http.RoundTripper, tlsConfig *tls.Config, uploadHTTPVersion string) http.RoundTripper {
	// If we have TLS config and the base is an *http.Transport, configure it.
	if tlsConfig != nil {
		if httpTransport, ok := base.(*http.Transport); ok {
			// Clone the transport to avoid modifying the original.
			cloned := httpTransport.Clone()
			cloned.TLSClientConfig = overlayTLSConfig(httpTransport, tlsConfig)
			// Clone already copies ForceAttemptHTTP2; do not force it true,
			// which would override a caller who opted out of HTTP/2.
			base = cloned
		}
	}

	if httpTransport, ok := base.(*http.Transport); ok && routeHTTP11Uploads(uploadHTTPVersion) {
		base = &uploadHTTPRouter{
			http11: http11Transport(httpTransport),
			other:  httpTransport,
		}
	}
	return base
}

// wrapTransport adds logging and retry around a pooled transport.
// Logging and retry are per client; the connection pool stays in base.
func (b *ClientBuilder) wrapTransport(base http.RoundTripper) http.RoundTripper {
	// Place logging inside retry's Base so each attempt is logged.
	if b.Logger != nil {
		lt := NewLoggingTransport(base, b.Logger)
		lt.SensitiveHeaders = slices.Clone(b.SensitiveHeaders)
		base = lt
	}

	return &retry.Transport{
		Base:   base,
		Policy: b.RetryPolicy,
	}
}

func transportNeedsTLSConfig(transport properties.Transport) bool {
	return transport.Insecure || transport.CACert != "" || len(transport.CACerts) != 0 || (transport.Cert != "" && transport.Key != "")
}

func newTransportCacheKey(transport properties.Transport) transportCacheKey {
	upload := "1.1"
	if !routeHTTP11Uploads(transport.UploadHTTPVersion) {
		upload = "2"
	}
	cert, key := "", ""
	if transport.Cert != "" && transport.Key != "" {
		cert = transport.Cert
		key = transport.Key
	}
	return transportCacheKey{
		insecure: transport.Insecure,
		caCert:   transport.CACert,
		caCerts:  strings.Join(transport.CACerts, "\x00"),
		cert:     cert,
		key:      key,
		upload:   upload,
	}
}

func (b *ClientBuilder) baseTransport() http.RoundTripper {
	if b.BaseTransport != nil {
		return b.BaseTransport
	}
	return http.DefaultTransport
}

// transportBaseIdentity reports whether rt is a pointer transport and, if so,
// its identity. A false ok means the transport must not be cached.
func transportBaseIdentity(rt http.RoundTripper) (transportBaseID, bool) {
	v := reflect.ValueOf(rt)
	switch v.Kind() {
	case reflect.Pointer, reflect.UnsafePointer, reflect.Chan, reflect.Map:
		return transportBaseID{typ: v.Type(), ptr: v.Pointer()}, true
	default:
		return transportBaseID{}, false
	}
}

func (b *ClientBuilder) loadTransport(key transportCacheKey) (http.RoundTripper, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.loadTransportLocked(key)
}

func (b *ClientBuilder) loadTransportLocked(key transportCacheKey) (http.RoundTripper, bool) {
	if !b.syncTransportCacheLocked() {
		return nil, false
	}
	rt, ok := b.transportCache[key]
	return rt, ok
}

func (b *ClientBuilder) storeTransport(key transportCacheKey, clonedFrom http.RoundTripper, pooled http.RoundTripper) http.RoundTripper {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.syncTransportCacheLocked() {
		return pooled
	}
	id, ok := transportBaseIdentity(clonedFrom)
	if !ok || b.transportCacheBase != id {
		// BaseTransport was replaced, or it cannot be cached.
		return pooled
	}
	if existing, ok := b.transportCache[key]; ok {
		return existing
	}
	b.transportCache[key] = pooled
	return pooled
}

// syncTransportCacheLocked drops the cache when BaseTransport has changed.
// It reports whether the current base is a pointer transport that can be cached.
func (b *ClientBuilder) syncTransportCacheLocked() bool {
	id, trackable := transportBaseIdentity(b.baseTransport())
	if !trackable {
		b.transportCache = nil
		b.transportCacheBase = transportBaseID{}
		return false
	}
	if b.transportCache != nil && b.transportCacheBase == id {
		return true
	}
	b.transportCache = make(map[transportCacheKey]http.RoundTripper)
	b.transportCacheBase = id
	return true
}

// overlayTLSConfig copies tlsConfig onto a clone of the base transport's TLS
// config, so other settings the caller put there are kept.
//
// NextProtos is taken only from tlsConfig, as on main, and is never forced to
// include "h2". net/http adds "h2" itself when the transport has HTTP/2
// enabled (for example http.DefaultTransport, via ForceAttemptHTTP2). The
// base's NextProtos is not inherited because http.Transport.Clone adds "h2"
// to it even when the clone cannot speak HTTP/2, so a plain &http.Transport{}
// would negotiate h2 and then fail every request.
func overlayTLSConfig(base *http.Transport, tlsConfig *tls.Config) *tls.Config {
	var cfg *tls.Config
	if base.TLSClientConfig != nil {
		cfg = base.TLSClientConfig.Clone()
	} else {
		cfg = &tls.Config{}
	}
	cfg.InsecureSkipVerify = tlsConfig.InsecureSkipVerify
	if tlsConfig.RootCAs != nil {
		cfg.RootCAs = tlsConfig.RootCAs
	}
	if len(tlsConfig.Certificates) != 0 {
		cfg.Certificates = tlsConfig.Certificates
	} else {
		cfg.Certificates = nil
		cfg.GetClientCertificate = nil
	}
	cfg.NextProtos = slices.Clone(tlsConfig.NextProtos)
	return cfg
}

// scopeToRegistryOrigin keeps the registry's client certificate and custom
// headers (properties.Transport.HeaderFlags) on the registry's own origin.
// Without it, a redirect to another host, such as a blob storage backend,
// would receive both.
func (b *ClientBuilder) scopeToRegistryOrigin(props *properties.Registry, registryTransport http.RoundTripper) (http.RoundTripper, error) {
	hasCertificate := props.Transport.Cert != "" && props.Transport.Key != ""
	if !hasCertificate && len(props.Transport.HeaderFlags) == 0 {
		return registryTransport, nil
	}
	otherTransport := registryTransport
	if hasCertificate {
		withoutCertificate := props.Transport
		withoutCertificate.Cert = ""
		withoutCertificate.Key = ""
		var err error
		otherTransport, err = b.cachedTransport(withoutCertificate, true)
		if err != nil {
			return nil, err
		}
	}
	sensitiveHeaders := make([]string, 0, len(props.Transport.HeaderFlags))
	for name := range props.Transport.HeaderFlags {
		sensitiveHeaders = append(sensitiveHeaders, name)
	}
	scheme := "https"
	if props.Transport.PlainHTTP {
		scheme = "http"
	}
	return &originScopedTransport{
		origin:           &url.URL{Scheme: scheme, Host: props.Reference.Host()},
		registry:         registryTransport,
		other:            otherTransport,
		sensitiveHeaders: sensitiveHeaders,
	}, nil
}

func (b *ClientBuilder) warningLogger() *slog.Logger {
	if b.WarningLogger != nil {
		return b.WarningLogger
	}
	return b.Logger
}

// buildHTTPClient creates an HTTP client with the given transport.
func (b *ClientBuilder) buildHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{
		Transport: transport,
	}
}

// buildCredentialFunc creates a credential function that resolves credentials
// from properties or falls back to the credential store.
//
// The credential carried in props belongs to one registry, so it is only
// returned for that registry's host. Every other host — a mirror, a redirect
// target, a bearer realm on another origin — resolves through the credential
// store, which is keyed per host. Returning the static credential
// unconditionally would hand it to whichever server the client happened to be
// talking to.
func (b *ClientBuilder) buildCredentialFunc(props *properties.Registry) credentials.CredentialFunc {
	// Match what the transport actually dials: Host() maps the "docker.io"
	// alias onto "registry-1.docker.io", and the credential func is called with
	// the request host, from which requestResource already stripped the
	// default port for the request scheme. Strip it here the same way, so a
	// reference to "example.com:443" still matches.
	scheme := "https"
	if props.Transport.PlainHTTP {
		scheme = "http"
	}
	host := urlutil.StripDefaultPort(props.Reference.Host(), scheme)

	return func(ctx context.Context, resource properties.Resource) (credentials.Credential, error) {
		// Credential specified in properties, for its own registry only.
		if props.Credential != credentials.EmptyCredential && strings.EqualFold(resource.Host(), host) {
			return props.Credential, nil
		}

		// Fall back to credential store if available
		if b.CredentialStore != nil {
			cred, err := NewCredentialFunc(b.CredentialStore)(ctx, resource)
			if err != nil {
				return credentials.EmptyCredential, err
			}
			return cred, nil
		}

		return credentials.EmptyCredential, nil
	}
}

// buildHeader creates HTTP headers from transport properties.
func (b *ClientBuilder) buildHeader(transport properties.Transport) http.Header {
	header := http.Header{}

	// Set User-Agent if specified
	if b.UserAgent != "" {
		header.Set("User-Agent", b.UserAgent)
	}

	// Add custom headers from properties
	for key, value := range transport.HeaderFlags {
		header.Set(key, value)
	}

	return header
}

// NewRegistry creates a Registry from registry properties using the
// configuration of b. Unlike the package-level [NewRegistry], which takes a
// registry name, it applies the TLS, credential, retry and policy settings
// from props and b.
func (b *ClientBuilder) NewRegistry(props *properties.Registry) (*Registry, error) {
	if props == nil {
		return nil, fmt.Errorf("registry properties cannot be nil")
	}

	// Build auth client
	client, err := b.Build(props)
	if err != nil {
		return nil, err
	}

	// Create registry
	reg := &Registry{
		Client:    client,
		Reference: properties.Reference{Registry: props.Reference.Registry},
		PlainHTTP: props.Transport.PlainHTTP,
		Policy:    b.PolicyEvaluator,
	}

	if logger := b.warningLogger(); logger != nil {
		reg.HandleWarning = NewWarningLogger(props.Reference.Registry, logger)
	}

	return reg, nil
}

// NewRepository creates a Repository from registry properties using the
// configuration of b. Unlike the package-level [NewRepository], which takes a
// reference string, it applies the TLS, credential, retry, policy and mirror
// settings from props and b.
func (b *ClientBuilder) NewRepository(props *properties.Registry) (*Repository, error) {
	// Share one construction path with NewRegistry so the two cannot drift in
	// what they configure.
	reg, err := b.NewRegistry(props)
	if err != nil {
		return nil, err
	}

	// Create repository
	repo := &Repository{
		Registry:        reg,
		RepositoryName:  props.Reference.Repository,
		sourceReference: props.Source,
	}

	// Set Referrers API capability if specified
	switch props.Attributes.ReferrersAPI {
	case properties.ReferrersAPISupported:
		repo.SetReferrersCapability(true)
	case properties.ReferrersAPIUnsupported:
		repo.SetReferrersCapability(false)
	}

	// Build mirror repositories
	mirrors, err := buildMirrorRepositories(props, b)
	if err != nil {
		return nil, err
	}
	repo.mirrors = mirrors

	return repo, nil
}

// buildMirrorRepositories creates mirror Repository instances from the
// mirror properties. Each mirror gets its own auth.Client built from the
// mirror's transport settings.
func buildMirrorRepositories(props *properties.Registry, builder *ClientBuilder) ([]mirrorRepository, error) {
	if len(props.Mirrors) == 0 {
		return nil, nil
	}

	mirrors := make([]mirrorRepository, 0, len(props.Mirrors))
	for _, m := range props.Mirrors {
		// Build mirror properties from the mirror's own transport settings.
		//
		// The primary's credential is deliberately not propagated: a mirror is
		// a different host and may be operated by a different party. Mirror
		// credentials are resolved per host through the ClientBuilder's
		// credential store, the same way any other registry's are.
		mirrorProps := &properties.Registry{
			Reference: properties.Reference{
				Registry:   m.Location,
				Repository: props.Reference.Repository,
			},
			Transport: m.Transport,
			// Mirrors inherit the primary's attributes, including a custom
			// BlockedRealmPrefixes, so it applies to mirror challenges as well.
			Attributes: props.Attributes,
		}

		mirrorClient, err := builder.Build(mirrorProps)
		if err != nil {
			return nil, fmt.Errorf("failed to build mirror client for %s: %w", m.Location, err)
		}

		mirrorReg := &Registry{
			Client:    mirrorClient,
			Reference: properties.Reference{Registry: m.Location},
			PlainHTTP: m.Transport.PlainHTTP,
		}
		if logger := builder.warningLogger(); logger != nil {
			mirrorReg.HandleWarning = NewWarningLogger(m.Location, logger)
		}

		pullPolicy := m.PullFromMirror
		if pullPolicy == "" {
			pullPolicy = PullFromMirrorAll
		}

		mirrors = append(mirrors, mirrorRepository{
			Repository: &Repository{
				Registry:       mirrorReg,
				RepositoryName: props.Reference.Repository,
			},
			pullFromMirror: pullPolicy,
		})
	}

	return mirrors, nil
}
