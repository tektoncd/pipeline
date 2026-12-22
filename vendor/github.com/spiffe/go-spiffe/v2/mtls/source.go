package mtls

import (
	"github.com/spiffe/go-spiffe/v2/bundle/x509bundle"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
)

// Source is a source of both X509-SVIDs and X.509 bundles.
// A struct satisfying this interface can be used to establish
// mTLS connections.
type Source interface {
	x509svid.Source
	x509bundle.Source
}
