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
	"net/http"
)

type uploadBodyKey struct{}

// withUploadBody marks ctx so a ClientBuilder HTTP/1.1 router sends the
// request over HTTP/1.1. It is set only on requests that carry blob bytes.
func withUploadBody(ctx context.Context) context.Context {
	return context.WithValue(ctx, uploadBodyKey{}, true)
}

func isUploadBody(ctx context.Context) bool {
	v, _ := ctx.Value(uploadBodyKey{}).(bool)
	return v
}

// uploadHTTPRouter sends blob-upload requests that carry content through http11
// and every other request through other.
type uploadHTTPRouter struct {
	http11 http.RoundTripper
	other  http.RoundTripper
}

func (t *uploadHTTPRouter) RoundTrip(req *http.Request) (*http.Response, error) {
	if isUploadBody(req.Context()) {
		return t.http11.RoundTrip(req)
	}
	return t.other.RoundTrip(req)
}

func routeHTTP11Uploads(version string) bool {
	return version != "2"
}

// http11Transport returns a clone of base that will not negotiate HTTP/2.
// Both Protocols and NextProtos are set: either one alone can still select h2
// or fail to connect, depending on the peer.
func http11Transport(base *http.Transport) *http.Transport {
	cloned := base.Clone()
	cloned.ForceAttemptHTTP2 = false
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	cloned.Protocols = protocols
	tlsCfg := cloned.TLSClientConfig
	if tlsCfg == nil {
		tlsCfg = &tls.Config{}
	} else {
		tlsCfg = tlsCfg.Clone()
	}
	tlsCfg.NextProtos = []string{"http/1.1"}
	cloned.TLSClientConfig = tlsCfg
	return cloned
}
